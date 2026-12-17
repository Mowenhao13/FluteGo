package metrics

import (
	"runtime"
	"testing"
	"time"
)

func TestLatencyHistQuantilesAndZeroAlloc(t *testing.T) {
	h := NewLatencyHist()
	for i := 1; i <= 1000; i++ {
		// 1us .. 1000us
		h.Record(int64(i) * 1000)
	}
	s := h.Snapshot()
	if s.Count != 1000 {
		t.Fatalf("expected count 1000, got %d", s.Count)
	}
	if s.MinNs != 1000 {
		t.Fatalf("expected min 1000ns, got %d", s.MinNs)
	}
	if s.MaxNs != 1000000 {
		t.Fatalf("expected max 1000000ns, got %d", s.MaxNs)
	}
	// Within bucket precision (~12.5%), P50~500us, P95~950us, P99~990us.
	if s.P50Ns < 420_000 || s.P50Ns > 580_000 {
		t.Fatalf("P50 out of expected range: %d", s.P50Ns)
	}
	if s.P95Ns < 850_000 || s.P95Ns > 1_000_000 {
		t.Fatalf("P95 out of expected range: %d", s.P95Ns)
	}
	if s.P99Ns < 900_000 || s.P99Ns > 1_000_000 {
		t.Fatalf("P99 out of expected range: %d", s.P99Ns)
	}

	allocs := testing.AllocsPerRun(1000, func() {
		h.Record(123_456)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op in Record, got %v", allocs)
	}
}

func TestRuntimeSamplerCapturesAllocGCAndGoroutines(t *testing.T) {
	rs := NewRuntimeSampler(10 * time.Millisecond)

	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			<-done
		}()
	}

	// Trigger heap allocations + GC cycles.
	for i := 0; i < 200; i++ {
		_ = make([]byte, 64*1024)
	}
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	close(done)

	rep := rs.Stop()
	if rep.AllocObjects == 0 || rep.TotalAllocBytes == 0 {
		t.Fatalf("expected non-zero object/byte allocations, got objs=%d bytes=%d", rep.AllocObjects, rep.TotalAllocBytes)
	}
	if rep.PeakGoroutines < rep.StartGoroutines+8 {
		t.Fatalf("expected PeakGoroutines >= start+8 (%d), got %d", rep.StartGoroutines+8, rep.PeakGoroutines)
	}
	if rep.NumGC == 0 {
		t.Fatalf("expected NumGC > 0 after runtime.GC()")
	}
}
