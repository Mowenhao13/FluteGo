package ringbuf

import (
	"runtime"
	"sync/atomic"
)

// Stats captures point-in-time pool capacity, hit/miss, and put/drop metrics.
type Stats struct {
	Capacity int
	BufSize  int
	Hits     uint64
	Misses   uint64
	Puts     uint64
	Drops    uint64
	InUse    int64
}

func nextPowerOfTwo(n int) int {
	if n <= 2 {
		return 2
	}
	v := uint64(n - 1)
	v |= v >> 1
	v |= v >> 2
	v |= v >> 4
	v |= v >> 8
	v |= v >> 16
	v |= v >> 32
	v++
	maxInt := int(^uint(0) >> 1)
	if v > uint64(maxInt) {
		// Largest power of two that fits in int.
		p := 1
		for p <= maxInt/2 {
			p <<= 1
		}
		return p
	}
	return int(v)
}

type byteSlot struct {
	seq atomic.Uint64
	buf []byte
	_   [32]byte // pad to 64 bytes to mitigate false sharing
}

// ByteRingPool is a fixed-capacity, lock-free MPMC ring buffer pool of
// fixed-size byte slices backed by a single contiguous noscan slab.
type ByteRingPool struct {
	_        [64]byte
	head     atomic.Uint64
	_        [120]byte // 128-byte isolation for arm64 / x86_64 cache lines
	tail     atomic.Uint64
	_        [120]byte
	slots    []byteSlot
	slab     []byte
	mask     uint64
	capacity int
	bufSize  int
	_        [64]byte
	hits     atomic.Uint64
	misses   atomic.Uint64
	puts     atomic.Uint64
	drops    atomic.Uint64
	count    atomic.Int64
}

// NewByteRingPool creates a ByteRingPool pre-allocating capacity buffers of
// bufSize bytes from a single contiguous slab. Capacity is rounded up to a
// power of two (minimum 2).
func NewByteRingPool(capacity, bufSize int) *ByteRingPool {
	if bufSize <= 0 {
		panic("ringbuf: bufSize must be > 0")
	}
	capPow2 := nextPowerOfTwo(capacity)
	slab := make([]byte, capPow2*bufSize)
	slots := make([]byteSlot, capPow2)
	for i := 0; i < capPow2; i++ {
		off := i * bufSize
		slots[i].buf = slab[off : off+bufSize : off+bufSize]
		slots[i].seq.Store(uint64(i + 1))
	}

	p := &ByteRingPool{
		slots:    slots,
		slab:     slab,
		mask:     uint64(capPow2 - 1),
		capacity: capPow2,
		bufSize:  bufSize,
	}
	p.tail.Store(uint64(capPow2))
	p.count.Store(int64(capPow2))
	return p
}

// Get retrieves a []byte of length and capacity bufSize from the ring buffer.
// When the ring is empty, it falls back to make([]byte, bufSize) and increments Misses.
func (p *ByteRingPool) Get() []byte {
	var spins int
	for {
		pos := p.head.Load()
		slot := &p.slots[pos&p.mask]
		seq := slot.seq.Load()
		diff := int64(seq) - int64(pos+1)
		if diff == 0 {
			if p.head.CompareAndSwap(pos, pos+1) {
				buf := slot.buf
				slot.buf = nil
				slot.seq.Store(pos + p.mask + 1)
				p.hits.Add(1)
				p.count.Add(-1)
				return buf
			}
			continue
		}
		if diff < 0 {
			if p.head.Load() != pos {
				continue
			}
			// If a producer already claimed pos (tail > pos) and hasn't yet
			// published slot.seq = pos+1, spin briefly instead of spuriously missing.
			if int64(p.tail.Load()-pos) > 0 {
				spins++
				if spins&7 == 0 {
					runtime.Gosched()
				}
				continue
			}
			p.misses.Add(1)
			return make([]byte, p.bufSize)
		}
		spins++
		if spins&7 == 0 {
			runtime.Gosched()
		}
	}
}

// Put returns a []byte to the ring buffer, reslicing it to bufSize.
// If the slice has insufficient capacity or the ring is full, it is dropped
// cleanly without blocking and Drops is incremented.
func (p *ByteRingPool) Put(b []byte) {
	if cap(b) < p.bufSize {
		p.drops.Add(1)
		return
	}
	b = b[:p.bufSize:p.bufSize]

	var spins int
	for {
		pos := p.tail.Load()
		slot := &p.slots[pos&p.mask]
		seq := slot.seq.Load()
		diff := int64(seq) - int64(pos)
		if diff == 0 {
			if p.tail.CompareAndSwap(pos, pos+1) {
				slot.buf = b
				slot.seq.Store(pos + 1)
				p.puts.Add(1)
				p.count.Add(1)
				return
			}
			continue
		}
		if diff < 0 {
			if p.tail.Load() != pos {
				continue
			}
			// If a consumer already claimed pos-capacity (head > pos-capacity)
			// and hasn't yet published slot.seq = pos, wait briefly instead of dropping.
			if int64(pos-p.head.Load()) < int64(p.capacity) {
				spins++
				if spins&7 == 0 {
					runtime.Gosched()
				}
				continue
			}
			p.drops.Add(1)
			return
		}
		spins++
		if spins&7 == 0 {
			runtime.Gosched()
		}
	}
}

// Stats returns a snapshot of pool statistics.
func (p *ByteRingPool) Stats() Stats {
	cnt := p.count.Load()
	inUse := int64(p.capacity) - cnt
	if inUse < 0 {
		inUse = 0
	} else if inUse > int64(p.capacity) {
		inUse = int64(p.capacity)
	}
	return Stats{
		Capacity: p.capacity,
		BufSize:  p.bufSize,
		Hits:     p.hits.Load(),
		Misses:   p.misses.Load(),
		Puts:     p.puts.Load(),
		Drops:    p.drops.Load(),
		InUse:    inUse,
	}
}

type genericSlot[T any] struct {
	seq atomic.Uint64
	val T
	_   [56]byte // cache-line isolation
}

// RingPool is a generic fixed-capacity, lock-free MPMC ring buffer object pool.
type RingPool[T any] struct {
	_        [64]byte
	head     atomic.Uint64
	_        [120]byte
	tail     atomic.Uint64
	_        [120]byte
	slots    []genericSlot[T]
	mask     uint64
	capacity int
	newFn    func() T
	resetFn  func(T)
	_        [64]byte
	hits     atomic.Uint64
	misses   atomic.Uint64
	puts     atomic.Uint64
	drops    atomic.Uint64
	count    atomic.Int64
}

// NewRingPool creates a RingPool pre-populated with capacity elements created
// via newFn. Capacity is rounded up to a power of two (minimum 2).
// If resetFn is non-nil, it is invoked on items returned via Put before storage.
func NewRingPool[T any](capacity int, newFn func() T, resetFn func(T)) *RingPool[T] {
	capPow2 := nextPowerOfTwo(capacity)
	slots := make([]genericSlot[T], capPow2)
	for i := 0; i < capPow2; i++ {
		if newFn != nil {
			slots[i].val = newFn()
		}
		slots[i].seq.Store(uint64(i + 1))
	}

	p := &RingPool[T]{
		slots:    slots,
		mask:     uint64(capPow2 - 1),
		capacity: capPow2,
		newFn:    newFn,
		resetFn:  resetFn,
	}
	p.tail.Store(uint64(capPow2))
	p.count.Store(int64(capPow2))
	return p
}

// Get retrieves an item from the pool or allocates one via newFn if empty.
func (p *RingPool[T]) Get() T {
	var zero T
	var spins int
	for {
		pos := p.head.Load()
		slot := &p.slots[pos&p.mask]
		seq := slot.seq.Load()
		diff := int64(seq) - int64(pos+1)
		if diff == 0 {
			if p.head.CompareAndSwap(pos, pos+1) {
				v := slot.val
				slot.val = zero
				slot.seq.Store(pos + p.mask + 1)
				p.hits.Add(1)
				p.count.Add(-1)
				return v
			}
			continue
		}
		if diff < 0 {
			if p.head.Load() != pos {
				continue
			}
			if int64(p.tail.Load()-pos) > 0 {
				spins++
				if spins&7 == 0 {
					runtime.Gosched()
				}
				continue
			}
			p.misses.Add(1)
			if p.newFn != nil {
				return p.newFn()
			}
			return zero
		}
		spins++
		if spins&7 == 0 {
			runtime.Gosched()
		}
	}
}

// Put resets item (if resetFn is configured) and returns it to the pool.
// If the pool is full, item is dropped cleanly without blocking and Drops is incremented.
func (p *RingPool[T]) Put(item T) {
	if p.resetFn != nil {
		p.resetFn(item)
	}

	var spins int
	for {
		pos := p.tail.Load()
		slot := &p.slots[pos&p.mask]
		seq := slot.seq.Load()
		diff := int64(seq) - int64(pos)
		if diff == 0 {
			if p.tail.CompareAndSwap(pos, pos+1) {
				slot.val = item
				slot.seq.Store(pos + 1)
				p.puts.Add(1)
				p.count.Add(1)
				return
			}
			continue
		}
		if diff < 0 {
			if p.tail.Load() != pos {
				continue
			}
			// If a consumer already claimed pos-capacity (head > pos-capacity)
			// and hasn't yet published slot.seq = pos, wait briefly instead of dropping.
			if int64(pos-p.head.Load()) < int64(p.capacity) {
				spins++
				if spins&7 == 0 {
					runtime.Gosched()
				}
				continue
			}
			p.drops.Add(1)
			return
		}
		spins++
		if spins&7 == 0 {
			runtime.Gosched()
		}
	}
}

// Stats returns a snapshot of pool statistics.
func (p *RingPool[T]) Stats() Stats {
	cnt := p.count.Load()
	inUse := int64(p.capacity) - cnt
	if inUse < 0 {
		inUse = 0
	} else if inUse > int64(p.capacity) {
		inUse = int64(p.capacity)
	}
	return Stats{
		Capacity: p.capacity,
		Hits:     p.hits.Load(),
		Misses:   p.misses.Load(),
		Puts:     p.puts.Load(),
		Drops:    p.drops.Load(),
		InUse:    inUse,
	}
}
