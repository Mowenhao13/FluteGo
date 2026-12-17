package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	agilepool "github.com/Yiming1997/agilePool/v2"
)

// Priority defines the 3-level scheduling priority. Lower numeric values
// correspond to higher scheduling priority.
type Priority uint8

const (
	PriorityHigh   Priority = 0
	PriorityMedium Priority = 1
	PriorityLow    Priority = 2
)

var (
	ErrSchedulerClosed = errors.New("scheduler: closed")
	ErrPoolClosed      = errors.New("scheduler: dynamic pool closed")
	ErrQueueFull       = errors.New("scheduler: queue full")
	ErrNilTask         = errors.New("scheduler: task function is nil")
	ErrInvalidPriority = errors.New("scheduler: invalid priority")
)

// fifoQueue is an O(1) amortized circular-slice FIFO queue that zeroes popped
// slots so references can be collected promptly by GC.
type fifoQueue[T any] struct {
	buf   []T
	head  int
	tail  int
	count int
}

func (q *fifoQueue[T]) Len() int {
	return q.count
}

func (q *fifoQueue[T]) Push(v T) {
	if q.count == len(q.buf) {
		q.grow()
	}
	q.buf[q.tail] = v
	q.tail = (q.tail + 1) % len(q.buf)
	q.count++
}

func (q *fifoQueue[T]) Pop() (T, bool) {
	var zero T
	if q.count == 0 {
		return zero, false
	}
	v := q.buf[q.head]
	q.buf[q.head] = zero
	q.head = (q.head + 1) % len(q.buf)
	q.count--
	return v, true
}

func (q *fifoQueue[T]) grow() {
	newCap := len(q.buf) * 2
	if newCap < 16 {
		newCap = 16
	}
	newBuf := make([]T, newCap)
	if q.count > 0 {
		if q.head < q.tail {
			copy(newBuf, q.buf[q.head:q.tail])
		} else {
			n := copy(newBuf, q.buf[q.head:])
			copy(newBuf[n:], q.buf[:q.tail])
		}
	}
	q.buf = newBuf
	q.head = 0
	q.tail = q.count
}

// PoolOptions configures the underlying agilePool/v2 dynamic worker pool.
type PoolOptions struct {
	MaxWorkers        int64
	TaskQueueSize     int64
	TaskQueueShards   int
	WarmIdleWorkers   int // 0 = default, <0 = disable warm parking, >0 = explicit warm count
	CleanPeriod       time.Duration
	ScalerPeriod      time.Duration
	StatsSamplePeriod time.Duration
	StatsWindowSize   int
	DrainHorizon      time.Duration
	TargetUtilization float64
	UseBacklogScaling bool
	WorkMode          agilepool.WorkMode
	IdleContainerType agilepool.IdleContainerType
	LockType          agilepool.LockType
	BurstSpawnLimit   int
	OverflowBuffer    bool
	PanicHandler      agilepool.PanicHandler
}

func buildAgilePoolConfig(opts PoolOptions) *agilepool.Config {
	var cfgOpts []agilepool.ConfigOption
	if opts.MaxWorkers > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithWorkerNumCapacity(opts.MaxWorkers))
	}
	if opts.TaskQueueSize > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithTaskQueueSize(opts.TaskQueueSize))
	}
	if opts.TaskQueueShards > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithTaskQueueShards(opts.TaskQueueShards))
	}
	if opts.WarmIdleWorkers < 0 {
		cfgOpts = append(cfgOpts, agilepool.WithWarmIdleWorkers(0))
	} else if opts.WarmIdleWorkers > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithWarmIdleWorkers(opts.WarmIdleWorkers))
	}
	if opts.CleanPeriod > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithCleanPeriod(opts.CleanPeriod))
	}
	if opts.ScalerPeriod > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithScalerPeriod(opts.ScalerPeriod))
	}
	if opts.StatsSamplePeriod > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithStatsSamplePeriod(opts.StatsSamplePeriod))
	}
	if opts.StatsWindowSize > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithStatsWindowSize(opts.StatsWindowSize))
	}
	if opts.DrainHorizon > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithDrainHorizon(opts.DrainHorizon))
	}
	if opts.TargetUtilization > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithTargetUtilization(opts.TargetUtilization))
	}
	if opts.UseBacklogScaling {
		cfgOpts = append(cfgOpts, agilepool.WithBacklogScaling())
	} else {
		cfgOpts = append(cfgOpts, agilepool.WithLittleLawScaling())
	}
	if opts.WorkMode != 0 {
		cfgOpts = append(cfgOpts, agilepool.WithBlockMode(opts.WorkMode))
	}
	if opts.IdleContainerType != 0 {
		cfgOpts = append(cfgOpts, agilepool.WithIdleContainerType(opts.IdleContainerType))
	}
	if opts.LockType != 0 {
		cfgOpts = append(cfgOpts, agilepool.WithLockType(opts.LockType))
	}
	if opts.BurstSpawnLimit > 0 {
		cfgOpts = append(cfgOpts, agilepool.WithBurstSpawnLimit(opts.BurstSpawnLimit))
	}
	if opts.OverflowBuffer {
		cfgOpts = append(cfgOpts, agilepool.WithOverflowBuffer())
	}
	if opts.PanicHandler != nil {
		cfgOpts = append(cfgOpts, agilepool.WithPanicHandler(opts.PanicHandler))
	}
	return agilepool.NewConfig(cfgOpts...)
}

// Config configures PriorityScheduler.
type Config struct {
	PoolOptions

	// MaxInFlight bounds how many tasks may be concurrently dispatched into
	// agilePool at once. Keeping this bounded (default = MaxWorkers, or 256
	// when MaxWorkers <= 0) prevents Low/Medium tasks from filling agilePool's
	// internal channels and blocking High-priority preemption.
	MaxInFlight int64

	// MaxQueueSize bounds total queued tasks across High/Medium/Low queues.
	// Zero or negative means unbounded.
	MaxQueueSize int

	// ErrorHandler is invoked if a scheduled task returns a non-nil error.
	ErrorHandler func(priority Priority, err error)

	// OnTaskTiming is an optional zero-intrusion observer invoked with queue-wait
	// and execution durations when a task finishes.
	OnTaskTiming func(priority Priority, queueWait, execDur time.Duration)
}

// Stats holds point-in-time metrics for PriorityScheduler and its underlying agilePool.
type Stats struct {
	Submitted         uint64
	Completed         uint64
	Rejected          uint64
	ActiveWorkers     int64
	InFlight          int64
	IdleWorkers       int64
	WorkerCreateCount int64
	ScalerTarget      int64
	ScalerDemand      int64
	QueuedHigh        int
	QueuedMedium      int
	QueuedLow         int
	AgilePoolQueueLen int
}

type scheduledTask struct {
	fn          func() error
	priority    Priority
	submittedAt time.Time
}

// PriorityScheduler implements a 3-level strict priority scheduler
// (PriorityHigh > PriorityMedium > PriorityLow) with strict FIFO ordering
// within each level, backed by agilePool/v2 for dynamic worker scaling.
type PriorityScheduler struct {
	cfg         Config
	pool        *agilepool.Pool
	maxInFlight int64

	mu         sync.Mutex
	highQ      fifoQueue[scheduledTask]
	medQ       fifoQueue[scheduledTask]
	lowQ       fifoQueue[scheduledTask]
	inFlight   int64
	pending    int64
	closed     bool
	poolClosed bool
	drainCh    chan struct{}

	submitted atomic.Uint64
	completed atomic.Uint64
	rejected  atomic.Uint64
}

// NewPriorityScheduler creates a PriorityScheduler backed by agilePool/v2.
func NewPriorityScheduler(cfg Config) *PriorityScheduler {
	maxInFlight := cfg.MaxInFlight
	if maxInFlight <= 0 {
		if cfg.MaxWorkers > 0 {
			maxInFlight = cfg.MaxWorkers
		} else {
			maxInFlight = 256
		}
	}
	if cfg.MaxWorkers > 0 && maxInFlight > cfg.MaxWorkers {
		maxInFlight = cfg.MaxWorkers
	}
	if cfg.TaskQueueSize <= 0 {
		qsz := maxInFlight * 2
		if qsz < 1024 {
			qsz = 1024
		}
		cfg.TaskQueueSize = qsz
	}

	return &PriorityScheduler{
		cfg:         cfg,
		pool:        agilepool.NewPool(buildAgilePoolConfig(cfg.PoolOptions)),
		maxInFlight: maxInFlight,
	}
}

// Submit enqueues fn at the given priority level. Tasks within the same
// priority level are dispatched in strict FIFO order, and queued High tasks
// preempt Medium and Low tasks whenever an execution slot opens.
func (s *PriorityScheduler) Submit(priority Priority, fn func() error) error {
	if fn == nil {
		return ErrNilTask
	}
	if priority > PriorityLow {
		return ErrInvalidPriority
	}

	var toDispatch scheduledTask
	var dispatch bool

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.rejected.Add(1)
		return ErrSchedulerClosed
	}
	if s.cfg.MaxQueueSize > 0 && s.queuedLenLocked() >= s.cfg.MaxQueueSize {
		s.mu.Unlock()
		s.rejected.Add(1)
		return ErrQueueFull
	}

	s.submitted.Add(1)
	s.pending++
	var subAt time.Time
	if s.cfg.OnTaskTiming != nil {
		subAt = time.Now()
	}
	task := scheduledTask{fn: fn, priority: priority, submittedAt: subAt}
	switch priority {
	case PriorityHigh:
		s.highQ.Push(task)
	case PriorityMedium:
		s.medQ.Push(task)
	case PriorityLow:
		s.lowQ.Push(task)
	}

	if s.inFlight < s.maxInFlight {
		if next, ok := s.popNextLocked(); ok {
			toDispatch = next
			dispatch = true
			s.inFlight++
		}
	}
	s.mu.Unlock()

	if dispatch {
		s.dispatchToPool(toDispatch)
	}
	return nil
}

func (s *PriorityScheduler) queuedLenLocked() int {
	return s.highQ.Len() + s.medQ.Len() + s.lowQ.Len()
}

func (s *PriorityScheduler) popNextLocked() (scheduledTask, bool) {
	if t, ok := s.highQ.Pop(); ok {
		return t, true
	}
	if t, ok := s.medQ.Pop(); ok {
		return t, true
	}
	return s.lowQ.Pop()
}

func (s *PriorityScheduler) dispatchToPool(t scheduledTask) {
	s.pool.Submit(agilepool.NewTask(func() error {
		defer s.onTaskComplete()
		var startedAt time.Time
		var queueWait time.Duration
		if s.cfg.OnTaskTiming != nil && !t.submittedAt.IsZero() {
			startedAt = time.Now()
			queueWait = startedAt.Sub(t.submittedAt)
		}
		err := t.fn()
		if s.cfg.OnTaskTiming != nil && !startedAt.IsZero() {
			s.cfg.OnTaskTiming(t.priority, queueWait, time.Since(startedAt))
		}
		if err != nil && s.cfg.ErrorHandler != nil {
			s.cfg.ErrorHandler(t.priority, err)
		}
		return err
	}))
}

func (s *PriorityScheduler) onTaskComplete() {
	var next scheduledTask
	var hasNext bool
	var closePool bool

	s.mu.Lock()
	s.inFlight--
	s.pending--
	s.completed.Add(1)

	if s.inFlight < s.maxInFlight {
		if t, ok := s.popNextLocked(); ok {
			next = t
			hasNext = true
			s.inFlight++
		}
	}

	if s.pending == 0 {
		if s.drainCh != nil {
			close(s.drainCh)
			s.drainCh = nil
		}
		if s.closed && !s.poolClosed {
			s.poolClosed = true
			closePool = true
		}
	}
	s.mu.Unlock()

	if hasNext {
		s.dispatchToPool(next)
	} else if closePool {
		s.pool.Close()
	}
}

// Wait blocks until all accepted tasks have finished executing.
func (s *PriorityScheduler) Wait() {
	s.mu.Lock()
	if s.pending == 0 {
		s.mu.Unlock()
		s.pool.Wait()
		return
	}
	if s.drainCh == nil {
		s.drainCh = make(chan struct{})
	}
	ch := s.drainCh
	s.mu.Unlock()

	<-ch
	s.pool.Wait()
}

// Close marks the scheduler as closed so new submissions return ErrSchedulerClosed,
// while allowing already-accepted tasks to drain and closing the underlying agilePool
// once drained. Close is idempotent.
func (s *PriorityScheduler) Close() {
	var closePool bool
	s.mu.Lock()
	if !s.closed {
		s.closed = true
	}
	if s.pending == 0 && !s.poolClosed {
		s.poolClosed = true
		closePool = true
	}
	s.mu.Unlock()

	if closePool {
		s.pool.Close()
	}
}

// Stats returns a snapshot of scheduler and underlying agilePool metrics.
func (s *PriorityScheduler) Stats() Stats {
	s.mu.Lock()
	qh := s.highQ.Len()
	qm := s.medQ.Len()
	ql := s.lowQ.Len()
	inFlight := s.inFlight
	s.mu.Unlock()

	return Stats{
		Submitted:         s.submitted.Load(),
		Completed:         s.completed.Load(),
		Rejected:          s.rejected.Load(),
		ActiveWorkers:     s.pool.GetRunningWorkersNum(),
		InFlight:          inFlight,
		IdleWorkers:       s.pool.GetIdleWorkerCount(),
		WorkerCreateCount: s.pool.GetWorkerCreateCount(),
		ScalerTarget:      s.pool.GetScalerTarget(),
		ScalerDemand:      s.pool.GetScalerDemand(),
		QueuedHigh:        qh,
		QueuedMedium:      qm,
		QueuedLow:         ql,
		AgilePoolQueueLen: s.pool.GetTaskQueueLen(),
	}
}

// RawPool exposes the underlying agilePool/v2 instance for diagnostics.
func (s *PriorityScheduler) RawPool() *agilepool.Pool {
	return s.pool
}

// DynamicPoolConfig configures DynamicPool.
type DynamicPoolConfig struct {
	PoolOptions
	ErrorHandler func(err error)
	OnTaskTiming func(queueWait, execDur time.Duration)
}

// DynamicPoolStats holds metrics for DynamicPool.
type DynamicPoolStats struct {
	Submitted         uint64
	Completed         uint64
	Rejected          uint64
	RunningWorkers    int64
	IdleWorkers       int64
	WorkerCreateCount int64
	PendingTasks      int64
	QueuedTasks       int64
	ScalerTarget      int64
	ScalerDemand      int64
	Capacity          int64
}

// DynamicPool is a lightweight wrapper around agilePool/v2 suitable for
// packet/encode worker execution with explicit error propagation and lifecycle tracking.
type DynamicPool struct {
	cfg       DynamicPoolConfig
	pool      *agilepool.Pool
	closed    atomic.Bool
	submitted atomic.Uint64
	completed atomic.Uint64
	rejected  atomic.Uint64
}

// NewDynamicPool creates a DynamicPool backed by agilePool/v2.
func NewDynamicPool(cfg DynamicPoolConfig) *DynamicPool {
	return &DynamicPool{
		cfg:  cfg,
		pool: agilepool.NewPool(buildAgilePoolConfig(cfg.PoolOptions)),
	}
}

func (d *DynamicPool) wrapTask(fn func() error) agilepool.Task {
	var subAt time.Time
	if d.cfg.OnTaskTiming != nil {
		subAt = time.Now()
	}
	return agilepool.NewTask(func() error {
		defer d.completed.Add(1)
		var startedAt time.Time
		var queueWait time.Duration
		if d.cfg.OnTaskTiming != nil && !subAt.IsZero() {
			startedAt = time.Now()
			queueWait = startedAt.Sub(subAt)
		}
		err := fn()
		if d.cfg.OnTaskTiming != nil && !startedAt.IsZero() {
			d.cfg.OnTaskTiming(queueWait, time.Since(startedAt))
		}
		if err != nil && d.cfg.ErrorHandler != nil {
			d.cfg.ErrorHandler(err)
		}
		return err
	})
}

// Submit submits fn to the underlying dynamic worker pool.
func (d *DynamicPool) Submit(fn func() error) error {
	if fn == nil {
		return ErrNilTask
	}
	if d.closed.Load() {
		d.rejected.Add(1)
		return ErrPoolClosed
	}
	d.submitted.Add(1)
	d.pool.Submit(d.wrapTask(fn))
	return nil
}

// TrySubmit attempts non-blocking submission to the underlying pool.
func (d *DynamicPool) TrySubmit(fn func() error) bool {
	if fn == nil || d.closed.Load() {
		d.rejected.Add(1)
		return false
	}
	d.submitted.Add(1)
	ok := d.pool.TrySubmit(d.wrapTask(fn))
	if !ok {
		d.submitted.Add(^uint64(0))
		d.rejected.Add(1)
	}
	return ok
}

// SubmitCtx submits fn with cancellation context.
func (d *DynamicPool) SubmitCtx(ctx context.Context, fn func() error) error {
	if fn == nil {
		return ErrNilTask
	}
	if d.closed.Load() {
		d.rejected.Add(1)
		return ErrPoolClosed
	}
	if ctx != nil && ctx.Err() != nil {
		d.rejected.Add(1)
		return ctx.Err()
	}
	d.submitted.Add(1)
	d.pool.SubmitCtx(ctx, d.wrapTask(fn))
	return nil
}

// Wait blocks until all accepted tasks finish.
func (d *DynamicPool) Wait() {
	d.pool.Wait()
}

// Close closes the underlying agilePool.
func (d *DynamicPool) Close() {
	if d.closed.CompareAndSwap(false, true) {
		d.pool.Close()
	}
}

// Stats returns a snapshot of DynamicPool metrics.
func (d *DynamicPool) Stats() DynamicPoolStats {
	return DynamicPoolStats{
		Submitted:         d.submitted.Load(),
		Completed:         d.completed.Load(),
		Rejected:          d.rejected.Load(),
		RunningWorkers:    d.pool.GetRunningWorkersNum(),
		IdleWorkers:       d.pool.GetIdleWorkerCount(),
		WorkerCreateCount: d.pool.GetWorkerCreateCount(),
		PendingTasks:      d.pool.GetPendingTaskCount(),
		QueuedTasks:       d.pool.GetQueuedTaskCount(),
		ScalerTarget:      d.pool.GetScalerTarget(),
		ScalerDemand:      d.pool.GetScalerDemand(),
		Capacity:          d.pool.GetCapacity(),
	}
}

// RawPool exposes the underlying agilePool/v2 instance.
func (d *DynamicPool) RawPool() *agilepool.Pool {
	return d.pool
}
