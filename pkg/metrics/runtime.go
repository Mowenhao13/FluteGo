package metrics

import (
	"math"
	"runtime"
	"runtime/metrics"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// RuntimeReport summarizes GC, GC jitter, goroutines, heap memory, and object allocations
// observed over a measurement window.
type RuntimeReport struct {
	DurationNs int64 `json:"durationNs"`

	// Goroutine stats
	StartGoroutines int `json:"startGoroutines"`
	EndGoroutines   int `json:"endGoroutines"`
	PeakGoroutines  int `json:"peakGoroutines"`
	GoroutineDelta  int `json:"goroutineDelta"`

	// Heap memory & object allocation stats
	HeapAllocBytes     uint64  `json:"heapAllocBytes"`
	PeakHeapAllocBytes uint64  `json:"peakHeapAllocBytes"`
	HeapInuseBytes     uint64  `json:"heapInuseBytes"`
	HeapIdleBytes      uint64  `json:"heapIdleBytes"`
	SysBytes           uint64  `json:"sysBytes"`
	TotalAllocBytes    uint64  `json:"totalAllocBytes"`
	AllocObjects       uint64  `json:"allocObjects"`
	FreeObjects        uint64  `json:"freeObjects"`
	LiveObjects        uint64  `json:"liveObjects"`
	AllocBytesPerSec   float64 `json:"allocBytesPerSec"`
	AllocObjectsPerSec float64 `json:"allocObjectsPerSec"`

	// GC & GC jitter stats
	NumGC         uint32  `json:"numGC"`
	PauseTotalNs  uint64  `json:"pauseTotalNs"`
	PauseMeanNs   float64 `json:"pauseMeanNs"`
	PauseStdDevNs float64 `json:"pauseStdDevNs"`
	PauseP50Ns    uint64  `json:"pauseP50Ns"`
	PauseP95Ns    uint64  `json:"pauseP95Ns"`
	PauseP99Ns    uint64  `json:"pauseP99Ns"`
	PauseMaxNs    uint64  `json:"pauseMaxNs"`
	GCCPUFraction float64 `json:"gcCPUFraction"`
}

type runtimeSnapshot struct {
	ts         time.Time
	goroutines int
	mem        runtime.MemStats
	gcCycles   uint64
	gcCPUSec   float64
	gcPauses   *metrics.Float64Histogram
}

func captureRuntimeSnapshot() runtimeSnapshot {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	samples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/gc/pauses:seconds"},
	}
	metrics.Read(samples)

	var gcCycles uint64
	if samples[0].Value.Kind() == metrics.KindUint64 {
		gcCycles = samples[0].Value.Uint64()
	}
	var gcCPUSec float64
	if samples[1].Value.Kind() == metrics.KindFloat64 {
		gcCPUSec = samples[1].Value.Float64()
	}
	var gcHist *metrics.Float64Histogram
	if samples[2].Value.Kind() == metrics.KindFloat64Histogram {
		src := samples[2].Value.Float64Histogram()
		if src != nil {
			counts := make([]uint64, len(src.Counts))
			copy(counts, src.Counts)
			buckets := make([]float64, len(src.Buckets))
			copy(buckets, src.Buckets)
			gcHist = &metrics.Float64Histogram{Counts: counts, Buckets: buckets}
		}
	}

	return runtimeSnapshot{
		ts:         time.Now(),
		goroutines: runtime.NumGoroutine(),
		mem:        mem,
		gcCycles:   gcCycles,
		gcCPUSec:   gcCPUSec,
		gcPauses:   gcHist,
	}
}

// RuntimeSampler tracks runtime GC, GC jitter, goroutines, heap memory, and object allocations
// over a window with optional lightweight periodic peak sampling.
type RuntimeSampler struct {
	start          runtimeSnapshot
	peakGoroutines atomic.Int64
	peakHeapAlloc  atomic.Uint64

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

// NewRuntimeSampler captures a baseline runtime snapshot. If sampleInterval > 0,
// a lightweight background goroutine tracks peak goroutine count and peak heap allocation.
func NewRuntimeSampler(sampleInterval time.Duration) *RuntimeSampler {
	s := &RuntimeSampler{
		start:  captureRuntimeSnapshot(),
		stopCh: make(chan struct{}),
	}
	s.peakGoroutines.Store(int64(s.start.goroutines))
	s.peakHeapAlloc.Store(s.start.mem.HeapAlloc)

	if sampleInterval > 0 {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			ticker := time.NewTicker(sampleInterval)
			defer ticker.Stop()
			var ms runtime.MemStats
			for {
				select {
				case <-s.stopCh:
					return
				case <-ticker.C:
					s.SamplePoint(&ms)
				}
			}
		}()
	}
	return s
}

// SamplePoint records an instantaneous goroutine/heap check for peak tracking.
func (s *RuntimeSampler) SamplePoint(scratch *runtime.MemStats) {
	if s == nil {
		return
	}
	g := int64(runtime.NumGoroutine())
	for {
		cur := s.peakGoroutines.Load()
		if g <= cur || s.peakGoroutines.CompareAndSwap(cur, g) {
			break
		}
	}
	if scratch == nil {
		var local runtime.MemStats
		scratch = &local
	}
	// Read lightweight /memory/classes/heap/objects:bytes via runtime/metrics
	// to avoid MemStats STW in periodic sampling.
	samp := [1]metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samp[:])
	if samp[0].Value.Kind() == metrics.KindUint64 {
		h := samp[0].Value.Uint64()
		for {
			cur := s.peakHeapAlloc.Load()
			if h <= cur || s.peakHeapAlloc.CompareAndSwap(cur, h) {
				break
			}
		}
	}
}

// Stop stops background peak sampling (if active) and computes the final RuntimeReport.
func (s *RuntimeSampler) Stop() RuntimeReport {
	if s == nil {
		return RuntimeReport{}
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.wg.Wait()

	end := captureRuntimeSnapshot()
	if int64(end.goroutines) > s.peakGoroutines.Load() {
		s.peakGoroutines.Store(int64(end.goroutines))
	}
	if end.mem.HeapAlloc > s.peakHeapAlloc.Load() {
		s.peakHeapAlloc.Store(end.mem.HeapAlloc)
	}

	elapsed := end.ts.Sub(s.start.ts)
	elapsedSec := elapsed.Seconds()
	if elapsedSec <= 0 {
		elapsedSec = 1e-9
	}

	numGC := end.mem.NumGC - s.start.mem.NumGC
	if end.gcCycles >= s.start.gcCycles && uint32(end.gcCycles-s.start.gcCycles) > numGC {
		numGC = uint32(end.gcCycles - s.start.gcCycles)
	}

	pauseTotalNs := end.mem.PauseTotalNs - s.start.mem.PauseTotalNs
	p50, p95, p99, pMax, pMean, pStdDev := computeGCJitter(s.start, end, numGC)

	totalAlloc := end.mem.TotalAlloc - s.start.mem.TotalAlloc
	mallocs := end.mem.Mallocs - s.start.mem.Mallocs
	frees := end.mem.Frees - s.start.mem.Frees

	gcCPUFrac := end.mem.GCCPUFraction
	if end.gcCPUSec >= s.start.gcCPUSec {
		cores := float64(runtime.GOMAXPROCS(0))
		if cores <= 0 {
			cores = 1
		}
		gcCPUFrac = (end.gcCPUSec - s.start.gcCPUSec) / (elapsedSec * cores)
		if gcCPUFrac < 0 {
			gcCPUFrac = 0
		}
	}

	return RuntimeReport{
		DurationNs:         elapsed.Nanoseconds(),
		StartGoroutines:    s.start.goroutines,
		EndGoroutines:      end.goroutines,
		PeakGoroutines:     int(s.peakGoroutines.Load()),
		GoroutineDelta:     end.goroutines - s.start.goroutines,
		HeapAllocBytes:     end.mem.HeapAlloc,
		PeakHeapAllocBytes: s.peakHeapAlloc.Load(),
		HeapInuseBytes:     end.mem.HeapInuse,
		HeapIdleBytes:      end.mem.HeapIdle,
		SysBytes:           end.mem.Sys,
		TotalAllocBytes:    totalAlloc,
		AllocObjects:       mallocs,
		FreeObjects:        frees,
		LiveObjects:        end.mem.HeapObjects,
		AllocBytesPerSec:   float64(totalAlloc) / elapsedSec,
		AllocObjectsPerSec: float64(mallocs) / elapsedSec,
		NumGC:              numGC,
		PauseTotalNs:       pauseTotalNs,
		PauseMeanNs:        pMean,
		PauseStdDevNs:      pStdDev,
		PauseP50Ns:         p50,
		PauseP95Ns:         p95,
		PauseP99Ns:         p99,
		PauseMaxNs:         pMax,
		GCCPUFraction:      gcCPUFrac,
	}
}

func computeGCJitter(start, end runtimeSnapshot, numGC uint32) (p50, p95, p99, pMax uint64, mean, stdDev float64) {
	if numGC == 0 {
		return 0, 0, 0, 0, 0, 0
	}

	// Exact sample path when NumGC <= 256 (all pauses preserved in PauseNs ring).
	if numGC <= 256 {
		pauses := make([]uint64, 0, numGC)
		var sum float64
		for i := uint32(0); i < numGC; i++ {
			idx := (end.mem.NumGC - 1 - i) % 256
			p := end.mem.PauseNs[idx]
			pauses = append(pauses, p)
			sum += float64(p)
			if p > pMax {
				pMax = p
			}
		}
		sort.Slice(pauses, func(i, j int) bool { return pauses[i] < pauses[j] })
		n := len(pauses)
		mean = sum / float64(n)
		var varSum float64
		for _, p := range pauses {
			d := float64(p) - mean
			varSum += d * d
		}
		stdDev = math.Sqrt(varSum / float64(n))

		pick := func(q float64) uint64 {
			idx := int(math.Ceil(float64(n)*q)) - 1
			if idx < 0 {
				idx = 0
			}
			if idx >= n {
				idx = n - 1
			}
			return pauses[idx]
		}
		return pick(0.50), pick(0.95), pick(0.99), pMax, mean, stdDev
	}

	// Histogram diff path via runtime/metrics /gc/pauses:seconds when NumGC > 256.
	if start.gcPauses != nil && end.gcPauses != nil && len(start.gcPauses.Counts) == len(end.gcPauses.Counts) {
		nBuckets := len(end.gcPauses.Counts)
		deltas := make([]uint64, nBuckets)
		var total uint64
		var sum float64
		for i := 0; i < nBuckets; i++ {
			var d uint64
			if end.gcPauses.Counts[i] >= start.gcPauses.Counts[i] {
				d = end.gcPauses.Counts[i] - start.gcPauses.Counts[i]
			}
			deltas[i] = d
			if d > 0 {
				total += d
				lo := end.gcPauses.Buckets[i]
				hi := end.gcPauses.Buckets[i+1]
				if math.IsInf(hi, 1) {
					hi = lo * 2
				}
				if lo < 0 {
					lo = 0
				}
				midNs := ((lo + hi) * 0.5) * 1e9
				sum += midNs * float64(d)
				hiNs := uint64(hi * 1e9)
				if hiNs > pMax {
					pMax = hiNs
				}
			}
		}
		if total > 0 {
			mean = sum / float64(total)
			var varSum float64
			for i, d := range deltas {
				if d == 0 {
					continue
				}
				lo := end.gcPauses.Buckets[i]
				hi := end.gcPauses.Buckets[i+1]
				if math.IsInf(hi, 1) {
					hi = lo * 2
				}
				if lo < 0 {
					lo = 0
				}
				midNs := ((lo + hi) * 0.5) * 1e9
				diff := midNs - mean
				varSum += diff * diff * float64(d)
			}
			stdDev = math.Sqrt(varSum / float64(total))

			pickHist := func(q float64) uint64 {
				target := uint64(math.Ceil(float64(total) * q))
				if target < 1 {
					target = 1
				}
				var cum uint64
				for i, d := range deltas {
					if d == 0 {
						continue
					}
					cum += d
					if cum >= target {
						lo := end.gcPauses.Buckets[i]
						hi := end.gcPauses.Buckets[i+1]
						if math.IsInf(hi, 1) {
							hi = lo * 2
						}
						if lo < 0 {
							lo = 0
						}
						return uint64(((lo + hi) * 0.5) * 1e9)
					}
				}
				return pMax
			}
			return pickHist(0.50), pickHist(0.95), pickHist(0.99), pMax, mean, stdDev
		}
	}

	// Fallback if histogram wasn't available
	mean = float64(end.mem.PauseTotalNs-start.mem.PauseTotalNs) / float64(numGC)
	return uint64(mean), uint64(mean), uint64(mean), uint64(mean), mean, 0
}
