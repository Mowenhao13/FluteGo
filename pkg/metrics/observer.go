package metrics

import "time"

// ProfileReport bundles P99 tail latencies with runtime GC/jitter, goroutine,
// heap memory, and object allocation statistics for a single transfer session.
type ProfileReport struct {
	PacketLatency LatencySummary `json:"packetLatency"`
	ChunkLatency  LatencySummary `json:"chunkLatency"`
	QueueLatency  LatencySummary `json:"queueLatency"`
	Runtime       RuntimeReport  `json:"runtime"`
}

// TransferProfiler provides nil-safe, zero-allocation hot-path latency recording
// alongside runtime GC/goroutine/heap/object profiling.
type TransferProfiler struct {
	PacketHist *LatencyHist
	ChunkHist  *LatencyHist
	QueueHist  *LatencyHist
	sampler    *RuntimeSampler
}

// NewTransferProfiler initializes a TransferProfiler and starts runtime baseline/peak sampling.
func NewTransferProfiler(sampleInterval time.Duration) *TransferProfiler {
	return &TransferProfiler{
		PacketHist: NewLatencyHist(),
		ChunkHist:  NewLatencyHist(),
		QueueHist:  NewLatencyHist(),
		sampler:    NewRuntimeSampler(sampleInterval),
	}
}

// RecordPacketNs records a single packet processing/send latency in nanoseconds (nil-safe, 0 allocs).
func (p *TransferProfiler) RecordPacketNs(ns int64) {
	if p == nil {
		return
	}
	p.PacketHist.Record(ns)
}

// RecordChunkNs records a chunk completion/decode latency in nanoseconds (nil-safe, 0 allocs).
func (p *TransferProfiler) RecordChunkNs(ns int64) {
	if p == nil {
		return
	}
	p.ChunkHist.Record(ns)
}

// RecordQueueWaitNs records scheduler queue-wait latency in nanoseconds (nil-safe, 0 allocs).
func (p *TransferProfiler) RecordQueueWaitNs(ns int64) {
	if p == nil {
		return
	}
	p.QueueHist.Record(ns)
}

// Finish stops runtime sampling and returns the complete ProfileReport.
func (p *TransferProfiler) Finish() ProfileReport {
	if p == nil {
		return ProfileReport{}
	}
	return ProfileReport{
		PacketLatency: p.PacketHist.Snapshot(),
		ChunkLatency:  p.ChunkHist.Snapshot(),
		QueueLatency:  p.QueueHist.Snapshot(),
		Runtime:       p.sampler.Stop(),
	}
}
