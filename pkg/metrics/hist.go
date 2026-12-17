package metrics

import (
	"math/bits"
	"sync/atomic"
	"time"
)

const (
	histSubBits    = 3
	histSubBuckets = 1 << histSubBits // 8 sub-buckets per power-of-two octave
	histMinShift   = 6                // 2^6 = 64 ns minimum bucket width
	histOctaves    = 31               // covers 64ns up to ~137s
	histBuckets    = 1 + histOctaves*histSubBuckets + 1 // 250 buckets
)

// LatencySummary captures quantile and summary statistics from a LatencyHist snapshot.
type LatencySummary struct {
	Count  uint64  `json:"count"`
	MinNs  int64   `json:"minNs"`
	MeanNs float64 `json:"meanNs"`
	P50Ns  int64   `json:"p50Ns"`
	P95Ns  int64   `json:"p95Ns"`
	P99Ns  int64   `json:"p99Ns"`
	P999Ns int64   `json:"p999Ns"`
	MaxNs  int64   `json:"maxNs"`
}

// LatencyHist is a lock-free, zero-allocation fixed-bucket log-linear histogram
// safe for concurrent hot-path recording at >100k events/sec.
type LatencyHist struct {
	buckets [histBuckets]atomic.Uint64
	count   atomic.Uint64
	sumNs   atomic.Int64
	minNs   atomic.Int64
	maxNs   atomic.Int64
}

// NewLatencyHist creates an initialized LatencyHist.
func NewLatencyHist() *LatencyHist {
	return &LatencyHist{}
}

func bucketIndex(ns int64) int {
	if ns < (1 << histMinShift) {
		return 0
	}
	v := uint64(ns)
	msb := bits.Len64(v) - 1
	octave := msb - histMinShift
	if octave >= histOctaves {
		return histBuckets - 1
	}
	sub := int((v >> (msb - histSubBits)) & (histSubBuckets - 1))
	return 1 + octave*histSubBuckets + sub
}

func bucketBounds(idx int) (lo, hi int64) {
	if idx <= 0 {
		return 0, 1 << histMinShift
	}
	if idx >= histBuckets-1 {
		lo = int64(1) << (histMinShift + histOctaves)
		return lo, lo * 2
	}
	octave := (idx - 1) / histSubBuckets
	sub := (idx - 1) % histSubBuckets
	msb := octave + histMinShift
	step := int64(1) << (msb - histSubBits)
	lo = (int64(1) << msb) + int64(sub)*step
	return lo, lo + step
}

// Record records a non-negative latency in nanoseconds with 0 heap allocations.
func (h *LatencyHist) Record(ns int64) {
	if h == nil {
		return
	}
	if ns < 0 {
		ns = 0
	}
	idx := bucketIndex(ns)
	h.buckets[idx].Add(1)
	h.count.Add(1)
	h.sumNs.Add(ns)

	// Track exact min/max atomically (only updates on new extrema).
	for {
		cur := h.minNs.Load()
		if cur != 0 && cur <= ns {
			break
		}
		if ns == 0 {
			// Distinguish unset(0) from 0ns only if needed; 0ns stays <= any positive.
			break
		}
		if h.minNs.CompareAndSwap(cur, ns) {
			break
		}
	}
	for {
		cur := h.maxNs.Load()
		if cur >= ns {
			break
		}
		if h.maxNs.CompareAndSwap(cur, ns) {
			break
		}
	}
}

// RecordDuration records a time.Duration with 0 heap allocations.
func (h *LatencyHist) RecordDuration(d time.Duration) {
	h.Record(d.Nanoseconds())
}

// Snapshot computes P50/P95/P99/P999/Min/Mean/Max from the current bucket counts.
func (h *LatencyHist) Snapshot() LatencySummary {
	if h == nil {
		return LatencySummary{}
	}
	var counts [histBuckets]uint64
	var total uint64
	for i := 0; i < histBuckets; i++ {
		c := h.buckets[i].Load()
		counts[i] = c
		total += c
	}
	if total == 0 {
		return LatencySummary{}
	}
	sum := h.sumNs.Load()
	minVal := h.minNs.Load()
	maxVal := h.maxNs.Load()

	quantile := func(q float64) int64 {
		target := uint64(float64(total)*q + 0.999999)
		if target < 1 {
			target = 1
		}
		if target > total {
			target = total
		}
		var cum uint64
		for i := 0; i < histBuckets; i++ {
			c := counts[i]
			if c == 0 {
				continue
			}
			prev := cum
			cum += c
			if cum >= target {
				lo, hi := bucketBounds(i)
				if maxVal > 0 && hi > maxVal {
					hi = maxVal
				}
				if minVal > 0 && lo < minVal {
					lo = minVal
				}
				if hi <= lo {
					return lo
				}
				frac := float64(target-prev) / float64(c)
				est := lo + int64(float64(hi-lo)*frac)
				if est < minVal && minVal > 0 {
					est = minVal
				}
				if est > maxVal {
					est = maxVal
				}
				return est
			}
		}
		return maxVal
	}

	return LatencySummary{
		Count:  total,
		MinNs:  minVal,
		MeanNs: float64(sum) / float64(total),
		P50Ns:  quantile(0.50),
		P95Ns:  quantile(0.95),
		P99Ns:  quantile(0.99),
		P999Ns: quantile(0.999),
		MaxNs:  maxVal,
	}
}
