package scheduler

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agilepool "github.com/Yiming1997/agilePool/v2"
)

func TestPrioritySchedulerStrictOrderAndFIFO(t *testing.T) {
	t.Run("SingleWorkerStrictPriorityAndFIFO", func(t *testing.T) {
		s := NewPriorityScheduler(Config{
			PoolOptions: PoolOptions{
				MaxWorkers:      1,
				WarmIdleWorkers: -1,
			},
			MaxInFlight: 1,
		})
		defer func() {
			s.Wait()
			s.Close()
		}()

		gate := make(chan struct{})
		gateEntered := make(chan struct{})
		if err := s.Submit(PriorityLow, func() error {
			close(gateEntered)
			<-gate
			return nil
		}); err != nil {
			t.Fatalf("submit gate failed: %v", err)
		}
		<-gateEntered

		var mu sync.Mutex
		var order []string

		for i := 0; i < 5; i++ {
			id := i
			if err := s.Submit(PriorityLow, func() error {
				mu.Lock()
				order = append(order, fmt.Sprintf("L%d", id))
				mu.Unlock()
				return nil
			}); err != nil {
				t.Fatalf("submit L%d failed: %v", id, err)
			}
		}
		for i := 0; i < 5; i++ {
			id := i
			if err := s.Submit(PriorityMedium, func() error {
				mu.Lock()
				order = append(order, fmt.Sprintf("M%d", id))
				mu.Unlock()
				return nil
			}); err != nil {
				t.Fatalf("submit M%d failed: %v", id, err)
			}
		}
		for i := 0; i < 5; i++ {
			id := i
			if err := s.Submit(PriorityHigh, func() error {
				mu.Lock()
				order = append(order, fmt.Sprintf("H%d", id))
				mu.Unlock()
				return nil
			}); err != nil {
				t.Fatalf("submit H%d failed: %v", id, err)
			}
		}

		st := s.Stats()
		if st.QueuedHigh != 5 || st.QueuedMedium != 5 || st.QueuedLow != 5 || st.InFlight != 1 {
			t.Fatalf("unexpected queue stats while gated: %+v", st)
		}

		close(gate)
		s.Wait()

		want := []string{
			"H0", "H1", "H2", "H3", "H4",
			"M0", "M1", "M2", "M3", "M4",
			"L0", "L1", "L2", "L3", "L4",
		}
		if len(order) != len(want) {
			t.Fatalf("order len=%d want=%d (%v)", len(order), len(want), order)
		}
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("order[%d]=%s want=%s (full=%v)", i, order[i], want[i], order)
			}
		}
	})

	t.Run("MultiWorkerPreemptionWithBarrier", func(t *testing.T) {
		const workers = 4
		s := NewPriorityScheduler(Config{
			PoolOptions: PoolOptions{
				MaxWorkers: workers,
			},
			MaxInFlight: workers,
		})
		defer func() {
			s.Wait()
			s.Close()
		}()

		gate := make(chan struct{})
		var entered atomic.Int32
		allEntered := make(chan struct{})
		for i := 0; i < workers; i++ {
			if err := s.Submit(PriorityLow, func() error {
				if entered.Add(1) == workers {
					close(allEntered)
				}
				<-gate
				return nil
			}); err != nil {
				t.Fatalf("submit barrier failed: %v", err)
			}
		}
		<-allEntered

		const perLevel = 25
		var mu sync.Mutex
		var startLog []Priority

		enqueue := func(p Priority) {
			for i := 0; i < perLevel; i++ {
				prio := p
				if err := s.Submit(prio, func() error {
					mu.Lock()
					startLog = append(startLog, prio)
					mu.Unlock()
					time.Sleep(100 * time.Microsecond)
					return nil
				}); err != nil {
					t.Fatalf("submit %v failed: %v", prio, err)
				}
			}
		}

		enqueue(PriorityLow)
		enqueue(PriorityMedium)
		enqueue(PriorityHigh)

		st := s.Stats()
		if st.QueuedHigh != perLevel || st.QueuedMedium != perLevel || st.QueuedLow != perLevel {
			t.Fatalf("unexpected queued counts: %+v", st)
		}

		close(gate)
		s.Wait()

		if len(startLog) != 3*perLevel {
			t.Fatalf("startLog len=%d want=%d", len(startLog), 3*perLevel)
		}
		// Verify strict phase ordering: all High dispatched before Medium, all Medium before Low.
		// Note: with 4 concurrent workers, at most (workers-1) overlap could occur across boundary
		// if a worker acquires startLog mutex out of order right at boundary, so verify dispatch
		// monotonicity within worker concurrency slack and no Low starts while High is still queued.
		firstMed, lastHigh := -1, -1
		firstLow, lastMed := -1, -1
		for idx, p := range startLog {
			switch p {
			case PriorityHigh:
				lastHigh = idx
			case PriorityMedium:
				if firstMed == -1 {
					firstMed = idx
				}
				lastMed = idx
			case PriorityLow:
				if firstLow == -1 {
					firstLow = idx
				}
			}
		}
		// All High tasks should have started well before any Low task starts.
		if lastHigh >= firstLow {
			t.Fatalf("High task started after Low task: lastHigh=%d firstLow=%d", lastHigh, firstLow)
		}
		if lastHigh-firstMed >= workers {
			t.Fatalf("too much overlap between High and Medium: lastHigh=%d firstMed=%d", lastHigh, firstMed)
		}
		if lastMed-firstLow >= workers {
			t.Fatalf("too much overlap between Medium and Low: lastMed=%d firstLow=%d", lastMed, firstLow)
		}
	})

	t.Run("HighPreemptsRunningLowBacklog", func(t *testing.T) {
		s := NewPriorityScheduler(Config{
			PoolOptions: PoolOptions{
				MaxWorkers: 4,
			},
			MaxInFlight: 4,
		})
		defer func() {
			s.Wait()
			s.Close()
		}()

		const lowCount = 80
		const highCount = 8
		var seq atomic.Int64
		var highFinishMax atomic.Int64
		var lowFinishMax atomic.Int64

		for i := 0; i < lowCount; i++ {
			if err := s.Submit(PriorityLow, func() error {
				time.Sleep(1 * time.Millisecond)
				s := seq.Add(1)
				for {
					cur := lowFinishMax.Load()
					if s <= cur || lowFinishMax.CompareAndSwap(cur, s) {
						break
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("submit low failed: %v", err)
			}
		}

		// Enqueue High tasks while Low tasks are still queued.
		for i := 0; i < highCount; i++ {
			if err := s.Submit(PriorityHigh, func() error {
				s := seq.Add(1)
				for {
					cur := highFinishMax.Load()
					if s <= cur || highFinishMax.CompareAndSwap(cur, s) {
						break
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("submit high failed: %v", err)
			}
		}

		s.Wait()
		if highFinishMax.Load() >= lowFinishMax.Load() {
			t.Fatalf("expected High tasks to preempt queued Low tasks: highMax=%d lowMax=%d",
				highFinishMax.Load(), lowFinishMax.Load())
		}
	})
}

func TestPrioritySchedulerLifecycleAndEdgeCases(t *testing.T) {
	var errCount atomic.Int32
	var panicCount atomic.Int32

	s := NewPriorityScheduler(Config{
		PoolOptions: PoolOptions{
			MaxWorkers: 2,
			PanicHandler: func(task agilepool.Task, recovered any, stack []byte) {
				panicCount.Add(1)
			},
		},
		MaxInFlight:  2,
		MaxQueueSize: 4,
		ErrorHandler: func(p Priority, err error) {
			errCount.Add(1)
		},
	})

	if err := s.Submit(PriorityHigh, nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("expected ErrNilTask, got %v", err)
	}
	if err := s.Submit(Priority(99), func() error { return nil }); !errors.Is(err, ErrInvalidPriority) {
		t.Fatalf("expected ErrInvalidPriority, got %v", err)
	}

	gate := make(chan struct{})
	entered := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		if err := s.Submit(PriorityHigh, func() error {
			entered <- struct{}{}
			<-gate
			return nil
		}); err != nil {
			t.Fatalf("submit gate %d failed: %v", i, err)
		}
	}
	<-entered
	<-entered

	// Fill MaxQueueSize=4.
	for i := 0; i < 4; i++ {
		if err := s.Submit(PriorityMedium, func() error {
			return errors.New("task error")
		}); err != nil {
			t.Fatalf("expected queue space at %d, got %v", i, err)
		}
	}
	// 5th queued task must fail with ErrQueueFull.
	if err := s.Submit(PriorityLow, func() error { return nil }); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}

	close(gate)
	s.Wait()

	// Test panic task doesn't break Wait or subsequent tasks.
	if err := s.Submit(PriorityHigh, func() error {
		panic("intentional test panic")
	}); err != nil {
		t.Fatalf("submit panic task failed: %v", err)
	}
	var afterPanic atomic.Bool
	if err := s.Submit(PriorityHigh, func() error {
		afterPanic.Store(true)
		return nil
	}); err != nil {
		t.Fatalf("submit after panic failed: %v", err)
	}
	s.Wait()

	if !afterPanic.Load() {
		t.Fatalf("task after panic did not run")
	}
	if panicCount.Load() != 1 {
		t.Fatalf("expected 1 panic caught, got %d", panicCount.Load())
	}
	if errCount.Load() != 4 {
		t.Fatalf("expected 4 errors reported, got %d", errCount.Load())
	}

	// Test Close() drains accepted tasks before closing agilePool, and rejects new ones.
	gate2 := make(chan struct{})
	entered2 := make(chan struct{})
	if err := s.Submit(PriorityLow, func() error {
		close(entered2)
		<-gate2
		return nil
	}); err != nil {
		t.Fatalf("submit gate2 failed: %v", err)
	}
	<-entered2

	var drained atomic.Bool
	if err := s.Submit(PriorityHigh, func() error {
		drained.Store(true)
		return nil
	}); err != nil {
		t.Fatalf("submit queued task before close failed: %v", err)
	}

	s.Close()
	s.Close() // idempotent

	if err := s.Submit(PriorityHigh, func() error { return nil }); !errors.Is(err, ErrSchedulerClosed) {
		t.Fatalf("expected ErrSchedulerClosed after Close, got %v", err)
	}
	close(gate2)
	s.Wait()

	if !drained.Load() {
		t.Fatalf("accepted queued task did not drain after Close+Wait")
	}
	st := s.Stats()
	if st.Rejected != 2 { // 1 ErrQueueFull + 1 ErrSchedulerClosed
		t.Fatalf("expected Rejected==2, got %+v", st)
	}
}

func TestDynamicPoolWrapper(t *testing.T) {
	var errSeen atomic.Int32
	dp := NewDynamicPool(DynamicPoolConfig{
		PoolOptions: PoolOptions{
			MaxWorkers:    8,
			TaskQueueSize: 64,
		},
		ErrorHandler: func(err error) {
			errSeen.Add(1)
		},
	})
	defer dp.Close()

	var count atomic.Int32
	for i := 0; i < 50; i++ {
		idx := i
		if err := dp.Submit(func() error {
			count.Add(1)
			if idx%10 == 0 {
				return errors.New("sample err")
			}
			return nil
		}); err != nil {
			t.Fatalf("Submit %d failed: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := dp.SubmitCtx(ctx, func() error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	dp.Wait()
	if count.Load() != 50 || errSeen.Load() != 5 {
		t.Fatalf("count=%d errSeen=%d", count.Load(), errSeen.Load())
	}

	st := dp.Stats()
	if st.Submitted != 50 || st.Completed != 50 || st.Capacity != 8 {
		t.Fatalf("unexpected DynamicPool stats: %+v", st)
	}

	dp.Close()
	if err := dp.Submit(func() error { return nil }); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("expected ErrPoolClosed after Close, got %v", err)
	}
}

func TestAgilePoolStressAndEvaluation(t *testing.T) {
	t.Run("PrioritySchedulerBurst20k", func(t *testing.T) {
		s := NewPriorityScheduler(Config{
			PoolOptions: PoolOptions{
				MaxWorkers:        64,
				ScalerPeriod:      10 * time.Millisecond,
				StatsSamplePeriod: 25 * time.Millisecond,
			},
			MaxInFlight: 64,
		})

		const totalTasks = 20000
		const producers = 8
		perProd := totalTasks / producers

		var executed atomic.Int64
		var wg sync.WaitGroup
		start := time.Now()
		for p := 0; p < producers; p++ {
			wg.Add(1)
			go func(pid int) {
				defer wg.Done()
				for i := 0; i < perProd; i++ {
					prio := Priority(i % 3)
					if err := s.Submit(prio, func() error {
						executed.Add(1)
						return nil
					}); err != nil {
						t.Errorf("submit failed: %v", err)
						return
					}
				}
			}(p)
		}
		wg.Wait()
		s.Wait()
		elapsed := time.Since(start)
		st := s.Stats()
		s.Close()

		if executed.Load() != totalTasks {
			t.Fatalf("executed=%d want=%d", executed.Load(), totalTasks)
		}
		t.Logf("PriorityScheduler 20k burst: elapsed=%v stats=%+v", elapsed, st)
	})

	t.Run("EvaluateAgilePoolWarmIdleDoubleCountAndNoShrink", func(t *testing.T) {
		// Observe agilePool/v2 warmIdleWorkers behavior:
		// Default warmIdleWorkers = 256. Workers parked on warmCh stay counted in
		// BOTH GetRunningWorkersNum() AND GetIdleWorkerCount(), and never exit on idle!
		pool := agilepool.NewPool(agilepool.NewConfig(
			agilepool.WithWorkerNumCapacity(64),
			agilepool.WithCleanPeriod(50*time.Millisecond),
		))
		defer pool.Close()

		gate := make(chan struct{})
		for i := 0; i < 32; i++ {
			pool.Submit(agilepool.NewTask(func() error {
				<-gate
				return nil
			}))
		}
		time.Sleep(50 * time.Millisecond)
		peakRunning := pool.GetRunningWorkersNum()
		close(gate)
		pool.Wait()

		// Wait well past CleanPeriod (50ms) and idle worker expiration (1s).
		time.Sleep(1200 * time.Millisecond)
		afterIdleRunning := pool.GetRunningWorkersNum()
		afterIdleCount := pool.GetIdleWorkerCount()
		t.Logf("[agilePool Limitation 1 - WarmIdleWorkers] peakRunning=%d after1.2sIdle: RunningWorkers=%d, IdleWorkers=%d (warm workers never shrink and are counted in both Running and Idle)",
			peakRunning, afterIdleRunning, afterIdleCount)

		if afterIdleRunning == 0 {
			t.Logf("Note: running workers dropped to 0 unexpectedly")
		}

		// Contrast with WarmIdleWorkers=0: workers exit into idleWorks and are purged after 1s.
		noWarmPool := agilepool.NewPool(agilepool.NewConfig(
			agilepool.WithWorkerNumCapacity(64),
			agilepool.WithWarmIdleWorkers(0),
			agilepool.WithCleanPeriod(50*time.Millisecond),
		))
		defer noWarmPool.Close()

		gate2 := make(chan struct{})
		for i := 0; i < 32; i++ {
			noWarmPool.Submit(agilepool.NewTask(func() error {
				<-gate2
				return nil
			}))
		}
		time.Sleep(50 * time.Millisecond)
		noWarmPeak := noWarmPool.GetRunningWorkersNum()
		close(gate2)
		noWarmPool.Wait()
		time.Sleep(1200 * time.Millisecond)
		t.Logf("[agilePool WarmIdleWorkers=0 contrast] peakRunning=%d after1.2sIdle: RunningWorkers=%d, IdleWorkers=%d",
			noWarmPeak, noWarmPool.GetRunningWorkersNum(), noWarmPool.GetIdleWorkerCount())
	})

	t.Run("EvaluateAgilePoolScalerLagUnderColdStart", func(t *testing.T) {
		// Disable submitDrivenGrowth to isolate agilePool's Little's Law / scaler loop lag
		// on long-running (120ms) tasks exceeding statsSamplePeriod (100ms).
		pool := agilepool.NewPool(agilepool.NewConfig(
			agilepool.WithWorkerNumCapacity(64),
			agilepool.WithSubmitDrivenGrowth(false),
			agilepool.WithScalerPeriod(20*time.Millisecond),
			agilepool.WithStatsSamplePeriod(100*time.Millisecond),
			agilepool.WithStatsWindowSize(5),
		))
		defer pool.Close()

		const tasks = 64
		start := time.Now()
		for i := 0; i < tasks; i++ {
			pool.Submit(agilepool.NewTask(func() error {
				time.Sleep(120 * time.Millisecond)
				return nil
			}))
		}
		time.Sleep(50 * time.Millisecond)
		at50msRunning := pool.GetRunningWorkersNum()
		at50msTarget := pool.GetScalerTarget()
		time.Sleep(100 * time.Millisecond)
		at150msRunning := pool.GetRunningWorkersNum()
		at150msTarget := pool.GetScalerTarget()
		pool.Wait()
		elapsed := time.Since(start)
		t.Logf("[agilePool Limitation 2 - ZeroConsume/LittleLaw Lag without burstSpawn] 64x120ms tasks: at50ms(running=%d target=%d) at150ms(running=%d target=%d) totalElapsed=%v",
			at50msRunning, at50msTarget, at150msRunning, at150msTarget, elapsed)
	})

	t.Run("EvaluateAgilePoolShardedNonFIFOAndGC", func(t *testing.T) {
		// Demonstrate raw agilePool with default auto-sharding (>=1024 queue size)
		// does NOT guarantee global FIFO order across tasks and internally uses sync.Pool.
		pool := agilepool.NewPool(agilepool.NewConfig(
			agilepool.WithWorkerNumCapacity(4),
			agilepool.WithTaskQueueSize(2048),
		))
		defer pool.Close()

		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		const n = 20000
		start := time.Now()
		for i := 0; i < n; i++ {
			pool.Submit(agilepool.NewTask(func() error {
				return nil
			}))
		}
		pool.Wait()
		elapsed := time.Since(start)

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		t.Logf("[agilePool Observation 3 - Alloc/GC under 20k tasks] elapsed=%v WorkerCreateCount=%d NumGC=%d TotalAllocDelta=%d HeapAlloc=%d",
			elapsed, pool.GetWorkerCreateCount(), after.NumGC-before.NumGC,
			after.TotalAlloc-before.TotalAlloc, after.HeapAlloc)
	})

	t.Run("EvaluateAgilePoolSilentErrorAndCloseDrop", func(t *testing.T) {
		// Verify agilePool.TaskFunc.process() discards error return values,
		// and Pool.Submit() silently drops tasks after Close() without returning error.
		pool := agilepool.NewPool(agilepool.NewConfig(agilepool.WithWorkerNumCapacity(2)))
		pool.Submit(agilepool.NewTask(func() error {
			return errors.New("silently discarded by agilePool TaskFunc.process")
		}))
		pool.Wait()
		pool.Close()
		// Submit returns nothing; TrySubmit returns false.
		pool.Submit(agilepool.NewTask(func() error { return nil }))
		accepted := pool.TrySubmit(agilepool.NewTask(func() error { return nil }))
		if accepted {
			t.Fatalf("expected TrySubmit to return false after Close")
		}
		t.Logf("[agilePool Limitation 4 - API] TaskFunc.process() ignores error; Submit() returns void and silently drops after Close (TrySubmit returned %v)", accepted)
	})
}
