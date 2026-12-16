package ringbuf

import (
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestByteRingPoolBasic(t *testing.T) {
	p := NewByteRingPool(3, 64) // rounds up to 4
	st := p.Stats()
	if st.Capacity != 4 || st.BufSize != 64 || st.InUse != 0 {
		t.Fatalf("unexpected initial stats: %+v", st)
	}

	// Extra Put when full should drop without blocking.
	p.Put(make([]byte, 64))
	if st := p.Stats(); st.Drops != 1 || st.Puts != 0 {
		t.Fatalf("expected 1 drop and 0 puts when full, got %+v", st)
	}

	// Undersized slice Put should drop cleanly.
	p.Put(make([]byte, 16))
	if st := p.Stats(); st.Drops != 2 {
		t.Fatalf("expected 2 drops for undersized slice, got %+v", st)
	}

	// Drain all 4 pre-allocated buffers.
	bufs := make([][]byte, 4)
	for i := 0; i < 4; i++ {
		b := p.Get()
		if len(b) != 64 || cap(b) != 64 {
			t.Fatalf("unexpected slice shape len=%d cap=%d", len(b), cap(b))
		}
		// Fill each buffer with a distinct pattern to verify 3-index slab isolation.
		for j := range b {
			b[j] = byte(i + 1)
		}
		bufs[i] = b
	}
	for i, b := range bufs {
		for j, v := range b {
			if v != byte(i+1) {
				t.Fatalf("buffer %d corrupted at byte %d: got %d want %d", i, j, v, i+1)
			}
		}
	}

	if st := p.Stats(); st.Hits != 4 || st.Misses != 0 || st.InUse != 4 {
		t.Fatalf("unexpected stats after 4 hits: %+v", st)
	}

	// Next Get should miss and allocate fallback.
	fallback := p.Get()
	if len(fallback) != 64 || cap(fallback) != 64 {
		t.Fatalf("unexpected fallback shape len=%d cap=%d", len(fallback), cap(fallback))
	}
	if st := p.Stats(); st.Hits != 4 || st.Misses != 1 || st.InUse != 4 {
		t.Fatalf("unexpected stats after miss: %+v", st)
	}

	// Return truncated slices (simulating buf[:n] from socket read); Put must restore len to bufSize.
	for _, b := range bufs {
		p.Put(b[:10])
	}
	if st := p.Stats(); st.Puts != 4 || st.InUse != 0 {
		t.Fatalf("unexpected stats after returning 4 buffers: %+v", st)
	}

	// Returning the extra fallback buffer now that the ring is full should drop.
	p.Put(fallback)
	if st := p.Stats(); st.Drops != 3 || st.Puts != 4 {
		t.Fatalf("unexpected stats after overflow put: %+v", st)
	}

	// Re-getting must return full-length slices.
	for i := 0; i < 4; i++ {
		b := p.Get()
		if len(b) != 64 || cap(b) != 64 {
			t.Fatalf("returned buffer len not restored: len=%d cap=%d", len(b), cap(b))
		}
		p.Put(b)
	}
}

type testPacketReq struct {
	id      uint64
	payload []byte
	dirty   bool
}

func TestRingPoolGeneric(t *testing.T) {
	var created atomic.Int64
	p := NewRingPool[*testPacketReq](
		5, // rounds up to 8
		func() *testPacketReq {
			id := created.Add(1)
			return &testPacketReq{
				id:      uint64(id),
				payload: make([]byte, 0, 128),
			}
		},
		func(r *testPacketReq) {
			r.payload = r.payload[:0]
			r.dirty = false
		},
	)

	st := p.Stats()
	if st.Capacity != 8 || st.InUse != 0 || created.Load() != 8 {
		t.Fatalf("unexpected initial generic pool state: stats=%+v created=%d", st, created.Load())
	}

	items := make([]*testPacketReq, 9)
	for i := range items {
		items[i] = p.Get()
		items[i].payload = append(items[i].payload, byte(i))
		items[i].dirty = true
	}

	if st := p.Stats(); st.Hits != 8 || st.Misses != 1 || st.InUse != 8 {
		t.Fatalf("unexpected stats after 9 gets: %+v", st)
	}

	for _, it := range items {
		p.Put(it)
	}
	if st := p.Stats(); st.Puts != 8 || st.Drops != 1 || st.InUse != 0 {
		t.Fatalf("unexpected stats after 9 puts: %+v", st)
	}

	// Verify Reset ran on returned objects.
	for i := 0; i < 8; i++ {
		it := p.Get()
		if it.dirty || len(it.payload) != 0 || cap(it.payload) != 128 {
			t.Fatalf("item %d was not reset properly: %+v", i, it)
		}
		p.Put(it)
	}
}

func TestByteRingPoolConcurrency(t *testing.T) {
	const (
		poolCap    = 512
		bufSize    = 1048
		producers  = 8
		consumers  = 8
		perProdMsg = 5000
	)

	pool := NewByteRingPool(poolCap, bufSize)
	ch := make(chan []byte, 256)

	var prodWg sync.WaitGroup
	var consWg sync.WaitGroup
	var corrupted atomic.Int64
	var consumed atomic.Int64

	for c := 0; c < consumers; c++ {
		consWg.Add(1)
		go func() {
			defer consWg.Done()
			for b := range ch {
				if len(b) != 16 {
					corrupted.Add(1)
				} else {
					seq := binary.LittleEndian.Uint64(b[:8])
					inv := binary.LittleEndian.Uint64(b[8:16])
					if seq != ^inv {
						corrupted.Add(1)
					}
				}
				pool.Put(b)
				consumed.Add(1)
			}
		}()
	}

	var seqGen atomic.Uint64
	for p := 0; p < producers; p++ {
		prodWg.Add(1)
		go func() {
			defer prodWg.Done()
			for i := 0; i < perProdMsg; i++ {
				b := pool.Get()
				seq := seqGen.Add(1)
				binary.LittleEndian.PutUint64(b[:8], seq)
				binary.LittleEndian.PutUint64(b[8:16], ^seq)
				ch <- b[:16]
			}
		}()
	}

	prodWg.Wait()
	close(ch)
	consWg.Wait()

	if corrupted.Load() != 0 {
		t.Fatalf("detected %d corrupted packets across concurrent ring pool", corrupted.Load())
	}
	wantTotal := int64(producers * perProdMsg)
	if consumed.Load() != wantTotal {
		t.Fatalf("consumed=%d want=%d", consumed.Load(), wantTotal)
	}
	st := pool.Stats()
	if st.InUse != 0 {
		t.Fatalf("expected InUse==0 after all buffers returned, got %d (stats=%+v)", st.InUse, st)
	}
	if int64(st.Hits+st.Misses) != wantTotal || int64(st.Puts+st.Drops) != wantTotal {
		t.Fatalf("accounting mismatch: stats=%+v wantTotal=%d", st, wantTotal)
	}
}

func TestRingPoolConcurrency(t *testing.T) {
	const (
		poolCap   = 256
		workers   = 12
		iters     = 4000
	)
	pool := NewRingPool[*testPacketReq](
		poolCap,
		func() *testPacketReq {
			return &testPacketReq{payload: make([]byte, 0, 64)}
		},
		func(r *testPacketReq) {
			r.id = 0
			r.payload = r.payload[:0]
			r.dirty = false
		},
	)

	var wg sync.WaitGroup
	var bad atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid uint64) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				req := pool.Get()
				if req.dirty || len(req.payload) != 0 {
					bad.Add(1)
				}
				req.id = wid
				req.dirty = true
				req.payload = append(req.payload, byte(i))
				pool.Put(req)
			}
		}(uint64(w))
	}
	wg.Wait()

	if bad.Load() != 0 {
		t.Fatalf("observed %d unreset items in concurrent RingPool", bad.Load())
	}
	st := pool.Stats()
	if st.InUse != 0 {
		t.Fatalf("expected InUse==0 after drain, got %d", st.InUse)
	}
}

func captureMemStats() runtime.MemStats {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

func maxPauseSince(before, after *runtime.MemStats) uint64 {
	var maxP uint64
	diff := after.NumGC - before.NumGC
	if diff > 256 {
		diff = 256
	}
	for i := uint32(0); i < diff; i++ {
		idx := (before.NumGC + i) % 256
		if after.PauseNs[idx] > maxP {
			maxP = after.PauseNs[idx]
		}
	}
	return maxP
}

func reportGCMetrics(b *testing.B, name string, before, after *runtime.MemStats) {
	numGC := after.NumGC - before.NumGC
	pauseTotal := after.PauseTotalNs - before.PauseTotalNs
	maxPause := maxPauseSince(before, after)
	totalAllocDelta := after.TotalAlloc - before.TotalAlloc

	b.ReportMetric(float64(numGC), "NumGC")
	b.ReportMetric(float64(pauseTotal), "PauseTotalNs")
	b.ReportMetric(float64(maxPause), "MaxPauseNs")
	b.ReportMetric(float64(after.HeapAlloc), "HeapAllocB")
	b.ReportMetric(float64(totalAllocDelta), "TotalAllocB")

	b.Logf("[%s N=%d] NumGC=%d PauseTotalNs=%d MaxPauseNs=%d HeapAlloc=%d TotalAllocDelta=%d",
		name, b.N, numGC, pauseTotal, maxPause, after.HeapAlloc, totalAllocDelta)
}

func BenchmarkByteRingPoolPacketSim(b *testing.B) {
	const (
		poolCap = 32768
		bufSize = 1048
	)
	pool := NewByteRingPool(poolCap, bufSize)

	before := captureMemStats()
	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			buf := pool.Get()
			buf[0] = 1
			buf[bufSize-1] = 2
			pool.Put(buf[:512])
		}
	})

	b.StopTimer()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	reportGCMetrics(b, "ByteRingPool", &before, &after)
}

func BenchmarkSyncPoolPacketSim(b *testing.B) {
	const bufSize = 1048
	pool := &sync.Pool{
		New: func() any {
			return make([]byte, bufSize)
		},
	}

	before := captureMemStats()
	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			buf := pool.Get().([]byte)
			buf[0] = 1
			buf[bufSize-1] = 2
			pool.Put(buf[:cap(buf)])
		}
	})

	b.StopTimer()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	reportGCMetrics(b, "sync.Pool", &before, &after)
}

// BenchmarkPacketPipelineByteRingPoolVsSyncPool simulates a decoupled
// multi-producer -> bounded channel -> multi-consumer pipeline with periodic GC
// pressure (as in real UDP receiver IO), contrasting ByteRingPool and sync.Pool.
func BenchmarkPacketPipelineByteRingPoolVsSyncPool(b *testing.B) {
	const (
		bufSize  = 1048
		queueCap = 4096
		poolCap  = 8192
		workers  = 4
	)

	b.Run("ByteRingPool", func(b *testing.B) {
		pool := NewByteRingPool(poolCap, bufSize)
		before := captureMemStats()
		b.ResetTimer()
		b.ReportAllocs()

		ch := make(chan []byte, queueCap)
		var consWg sync.WaitGroup
		for w := 0; w < workers; w++ {
			consWg.Add(1)
			go func() {
				defer consWg.Done()
				for pkt := range ch {
					_ = pkt[0]
					pool.Put(pkt)
				}
			}()
		}

		for i := 0; i < b.N; i++ {
			buf := pool.Get()
			buf[0] = byte(i)
			ch <- buf[:1024]
		}
		close(ch)
		consWg.Wait()

		b.StopTimer()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		reportGCMetrics(b, "Pipeline-ByteRingPool", &before, &after)
	})

	b.Run("sync.Pool", func(b *testing.B) {
		pool := &sync.Pool{
			New: func() any {
				return make([]byte, bufSize)
			},
		}
		// Warm up once; note sync.Pool clears on GC.
		before := captureMemStats()
		b.ResetTimer()
		b.ReportAllocs()

		ch := make(chan []byte, queueCap)
		var consWg sync.WaitGroup
		for w := 0; w < workers; w++ {
			consWg.Add(1)
			go func() {
				defer consWg.Done()
				for pkt := range ch {
					_ = pkt[0]
					pool.Put(pkt[:cap(pkt)])
				}
			}()
		}

		for i := 0; i < b.N; i++ {
			buf := pool.Get().([]byte)
			buf[0] = byte(i)
			ch <- buf[:1024]
		}
		close(ch)
		consWg.Wait()

		b.StopTimer()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		reportGCMetrics(b, "Pipeline-sync.Pool", &before, &after)
	})
}

// TestGCBehaviorByteRingPoolVsSyncPool runs a fixed-volume high-concurrency
// packet simulation with periodic background GC ticks (mimicking live Go runtime
// GC cycles) and logs exact MemStats comparison.
func TestGCBehaviorByteRingPoolVsSyncPool(t *testing.T) {
	const (
		totalPackets = 500_000
		producers    = 4
		consumers    = 4
		bufSize      = 1048
		poolCap      = 8192
	)

	runSim := func(name string, get func() []byte, put func([]byte)) {
		before := captureMemStats()
		start := time.Now()

		ch := make(chan []byte, 2048)
		var consWg sync.WaitGroup
		for c := 0; c < consumers; c++ {
			consWg.Add(1)
			go func() {
				defer consWg.Done()
				for pkt := range ch {
					_ = pkt[0]
					put(pkt)
				}
			}()
		}

		var prodWg sync.WaitGroup
		perProd := totalPackets / producers
		for p := 0; p < producers; p++ {
			prodWg.Add(1)
			go func() {
				defer prodWg.Done()
				for i := 0; i < perProd; i++ {
					b := get()
					b[0] = byte(i)
					ch <- b[:1024]
				}
			}()
		}
		prodWg.Wait()
		close(ch)
		consWg.Wait()
		elapsed := time.Since(start)

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		t.Logf("%s: elapsed=%v NumGC=%d PauseTotalNs=%d MaxPauseNs=%d HeapAlloc=%d TotalAllocDelta=%d",
			name,
			elapsed,
			after.NumGC-before.NumGC,
			after.PauseTotalNs-before.PauseTotalNs,
			maxPauseSince(&before, &after),
			after.HeapAlloc,
			after.TotalAlloc-before.TotalAlloc,
		)
	}

	ring := NewByteRingPool(poolCap, bufSize)
	runSim("ByteRingPool", ring.Get, ring.Put)

	sp := &sync.Pool{
		New: func() any {
			return make([]byte, bufSize)
		},
	}
	runSim("sync.Pool",
		func() []byte { return sp.Get().([]byte) },
		func(b []byte) { sp.Put(b[:cap(b)]) },
	)
}
