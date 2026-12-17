package receiver

import (
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"FluteGo/pkg/decoder"
)

// CsvEnabled 控制是否写入 CSV 统计文件（默认 false，由 --csv 标志启用）
var CsvEnabled = false

// CSVHeader is the header row written once when the CSV file is first created.
var CSVHeader = []string{
	"timestamp",
	"fdt_id",
	"fec_type",
	"file_name",
	"file_size_bytes",
	"symbol_size",           // 固定1024B
	"source_block_size",     // ChunkSize — symbols per source block (RaptorQ核心参数)
	"repair_symbols",        // 修复符号数 = 总发送符号 - source_block_size
	"redundancy_ratio_pct",  // 冗余比例(%) = (repair_symbols / source_block_size) * 100
	"total_sent_symbols",    // 总发送符号数 = packets_received (去掉LCT头部后每个包就是一个符号)
	"chunks_completed",
	"expected_chunks",
	"chunks_recovered",
	"chunks_missing",
	"duration_sec",
	"bytes_received",
	"throughput_mbps",
	"packets_received",
	"expected_packets",
	"packet_ratio_pct",
	"source_block_symbols",
	"repair_symbols",
	"redundancy_ratio",
	"total_symbols_sent",
	"total_alloc_mem_bytes",
	"peak_heap_mem_bytes",
	"sys_mem_mb",
	"heap_idle_mem_mb",
	"gc_count",
	"pause_total_ns",
	"pause_p99_ns",
	"pause_max_ns",
	"pause_stddev_ns",
	"gc_cpu_fraction",
	"malloc_count",
	"free_count",
	"heap_objects",
	"start_goroutines",
	"peak_goroutines",
	"end_goroutines",
	"peak_heap_bytes",
	"heap_inuse_bytes",
	"pkt_p50_ns",
	"pkt_p95_ns",
	"pkt_p99_ns",
	"pkt_max_ns",
	"chunk_p99_ns",
	"status",
}

type TransferStats struct {
	Timestamp          time.Time
	FdtID              uint8
	FECType            string
	FileName           string
	FileSize           uint64
	SymbolSize         uint16
	ChunkSize          uint32
	MaxPacketSize      uint16
	ChunksFinished     uint32
	ExpectedChunks     uint32
	ChunksRecovered    uint32
	ChunksMissing      uint32
	Duration           time.Duration
	BytesReceived      int64
	ThroughputMbps     float64
	PacketsRecv        int64
	ExpectedPkts       int64
	PacketRatio        float64
	SourceBlockSym     int64   // RaptorQ: 源块符号数（总基符号数）
	RepairSymbols      int64   // RaptorQ: 修复符号数（预期总符号 - 源符号）
	RedundancyRatio    float64 // RaptorQ: 冗余比例
	TotalSymbols       int64   // RaptorQ: 总发送符号数（预期）
	MemTotalAlloc      uint64
	MemPeakHeap        uint64
	MemPeakSampledHeap uint64
	MemHeapInuse       uint64
	MemSys             uint64
	MemHeapIdle        uint64
	GCCount            uint32
	PauseTotalNs       uint64
	PauseP50Ns         uint64
	PauseP95Ns         uint64
	PauseP99Ns         uint64
	MaxPauseNs         uint64
	PauseStdDevNs      float64
	GCCPUFraction      float64
	MallocCount        uint64
	FreeCount          uint64
	HeapObjects        uint64
	StartGoroutines    int
	PeakGoroutines     int
	EndGoroutines      int
	PktP50LatencyNs    int64
	PktP95LatencyNs    int64
	PktP99LatencyNs    int64
	PktMaxLatencyNs    int64
	ChunkP99LatencyNs  int64
	Status             string
}

func (r *Receiver) CollectStats(status string) TransferStats {
	finished := atomic.LoadUint32(&r.finishedChunks)
	bytesWritten := atomic.LoadInt64(&r.currWritten)
	receivedPkts := atomic.LoadInt64(&r.totalPackets)

	var dur time.Duration
	var mbps float64
	if atomic.LoadInt32(&r.receiveStarted) == 1 {
		if !r.receiveEnd.IsZero() {
			dur = r.receiveEnd.Sub(r.receiveStart)
		} else {
			dur = time.Since(r.receiveStart)
		}
		seconds := dur.Seconds()
		if seconds > 0 {
			mbps = (float64(bytesWritten) * 8.0 / seconds) / 1e6
		}
	}

	var fecType string
	switch r.config.Type {
	case 0:
		fecType = "NoCode"
	case 1:
		fecType = "RaptorQ"
	default:
		fecType = "Unknown"
	}

	var pktRatio float64
	if r.expectedPackets > 0 {
		pktRatio = float64(receivedPkts) / float64(r.expectedPackets) * 100
	}

	var recovered uint32
	if rq, ok := r.decoder.(*decoder.RqDecoder); ok {
		recovered = rq.GetRecoveredCount()
	}

	// 收集内存、GC 抖动、goroutine 与 P99 尾延迟统计
	prof := r.GetLiveProfile()
	if status != "receiving" && r.profileReady.Load() {
		prof = r.profileRep
	}
	var memStatsEnd runtime.MemStats
	runtime.ReadMemStats(&memStatsEnd)
	numGC := memStatsEnd.NumGC - r.memStatsStart.NumGC
	var maxPauseNs uint64
	if numGC > 0 {
		n := int(numGC)
		if n > 256 {
			n = 256
		}
		for i := 0; i < n; i++ {
			idx := (memStatsEnd.NumGC - 1 - uint32(i)) % 256
			if memStatsEnd.PauseNs[idx] > maxPauseNs {
				maxPauseNs = memStatsEnd.PauseNs[idx]
			}
		}
	}
	pauseTotal := memStatsEnd.PauseTotalNs - r.memStatsStart.PauseTotalNs
	totalAlloc := memStatsEnd.TotalAlloc - r.memStatsStart.TotalAlloc
	mallocs := memStatsEnd.Mallocs - r.memStatsStart.Mallocs
	frees := memStatsEnd.Frees - r.memStatsStart.Frees
	heapAlloc := memStatsEnd.HeapAlloc
	peakSampledHeap := memStatsEnd.HeapAlloc
	heapInuse := memStatsEnd.HeapInuse
	sysMem := memStatsEnd.Sys
	heapIdle := memStatsEnd.HeapIdle
	heapObjects := memStatsEnd.HeapObjects
	startG := runtime.NumGoroutine()
	peakG := startG
	endG := startG
	var pauseP50, pauseP95, pauseP99 uint64
	var pauseStdDev, gcCPUFrac float64
	if prof.Runtime.DurationNs > 0 {
		numGC = prof.Runtime.NumGC
		pauseTotal = prof.Runtime.PauseTotalNs
		pauseP50 = prof.Runtime.PauseP50Ns
		pauseP95 = prof.Runtime.PauseP95Ns
		pauseP99 = prof.Runtime.PauseP99Ns
		if prof.Runtime.PauseMaxNs > maxPauseNs {
			maxPauseNs = prof.Runtime.PauseMaxNs
		}
		pauseStdDev = prof.Runtime.PauseStdDevNs
		gcCPUFrac = prof.Runtime.GCCPUFraction
		totalAlloc = prof.Runtime.TotalAllocBytes
		mallocs = prof.Runtime.AllocObjects
		frees = prof.Runtime.FreeObjects
		heapAlloc = prof.Runtime.HeapAllocBytes
		peakSampledHeap = prof.Runtime.PeakHeapAllocBytes
		heapInuse = prof.Runtime.HeapInuseBytes
		sysMem = prof.Runtime.SysBytes
		heapIdle = prof.Runtime.HeapIdleBytes
		heapObjects = prof.Runtime.LiveObjects
		startG = prof.Runtime.StartGoroutines
		peakG = prof.Runtime.PeakGoroutines
		endG = prof.Runtime.EndGoroutines
	}

	// 计算 RaptorQ 相关参数
	// SourceBlockSymbols: 文件总基符号数 = ceil(fileSize / symbolSize)
	// TotalSymbols: 预期总发送符号数 = expectedPackets（与发送端 RqEncoder.Encode 一致）
	// RepairSymbols: 修复符号数 = TotalSymbols - SourceBlockSymbols
	var sourceBlockSym, repairSymbols, totalSymbols int64
	var redundancyRatio float64
	if r.config.Type == decoder.DecoderRaptorQ {
		redundancyRatio = r.config.RedundancyRatio
		symSize := int64(r.config.SymbolSize)
		if symSize > 0 {
			sourceBlockSym = (int64(r.config.FileSize) + symSize - 1) / symSize
		}
		totalSymbols = r.expectedPackets
		repairSymbols = totalSymbols - sourceBlockSym
		if repairSymbols < 0 {
			repairSymbols = 0
		}
	}

	return TransferStats{
		Timestamp:       time.Now(),
		FdtID:           r.fdtID,
		FECType:         fecType,
		FileName:        filepath.Base(r.outputPath),
		FileSize:        r.config.FileSize,
		SymbolSize:      r.config.SymbolSize,
		ChunkSize:       r.config.ChunkSize,
		MaxPacketSize:   r.config.MaxPacketSize,
		ChunksFinished:  finished,
		ExpectedChunks:  r.expectedChunks,
		ChunksRecovered: recovered,
		ChunksMissing:   r.expectedChunks - finished,
		Duration:        dur,
		BytesReceived:   bytesWritten,
		ThroughputMbps:  mbps,
		PacketsRecv:     receivedPkts,
		ExpectedPkts:    r.expectedPackets,
		PacketRatio:     pktRatio,
		SourceBlockSym:  sourceBlockSym,
		RepairSymbols:   repairSymbols,
		RedundancyRatio: redundancyRatio,
		TotalSymbols:    totalSymbols,
		MemTotalAlloc:      totalAlloc,
		MemPeakHeap:        heapAlloc,
		MemPeakSampledHeap: peakSampledHeap,
		MemHeapInuse:       heapInuse,
		MemSys:             sysMem,
		MemHeapIdle:        heapIdle,
		GCCount:            numGC,
		PauseTotalNs:       pauseTotal,
		PauseP50Ns:         pauseP50,
		PauseP95Ns:         pauseP95,
		PauseP99Ns:         pauseP99,
		MaxPauseNs:         maxPauseNs,
		PauseStdDevNs:      pauseStdDev,
		GCCPUFraction:      gcCPUFrac,
		MallocCount:        mallocs,
		FreeCount:          frees,
		HeapObjects:        heapObjects,
		StartGoroutines:    startG,
		PeakGoroutines:     peakG,
		EndGoroutines:      endG,
		PktP50LatencyNs:    prof.PacketLatency.P50Ns,
		PktP95LatencyNs:    prof.PacketLatency.P95Ns,
		PktP99LatencyNs:    prof.PacketLatency.P99Ns,
		PktMaxLatencyNs:    prof.PacketLatency.MaxNs,
		ChunkP99LatencyNs:  prof.ChunkLatency.P99Ns,
		Status:             status,
	}
}

func (s TransferStats) toCSVRow() []string {
	return []string{
		s.Timestamp.Format("2006-01-02 15:04:05.000000"),
		fmt.Sprintf("%d", s.FdtID),
		s.FECType,
		s.FileName,
		fmt.Sprintf("%d", s.FileSize),
		fmt.Sprintf("%d", s.SymbolSize),
		fmt.Sprintf("%d", s.ChunkSize),
		fmt.Sprintf("%d", s.RepairSymbols),
		fmt.Sprintf("%.4f", s.RedundancyRatio),
		fmt.Sprintf("%d", s.TotalSymbols),
		fmt.Sprintf("%d", s.ChunksFinished),
		fmt.Sprintf("%d", s.ExpectedChunks),
		fmt.Sprintf("%d", s.ChunksRecovered),
		fmt.Sprintf("%d", s.ChunksMissing),
		fmt.Sprintf("%.6f", s.Duration.Seconds()),
		fmt.Sprintf("%d", s.BytesReceived),
		fmt.Sprintf("%.4f", s.ThroughputMbps),
		fmt.Sprintf("%d", s.PacketsRecv),
		fmt.Sprintf("%d", s.ExpectedPkts),
		fmt.Sprintf("%.2f", s.PacketRatio),
		fmt.Sprintf("%d", s.SourceBlockSym),
		fmt.Sprintf("%d", s.RepairSymbols),
		fmt.Sprintf("%.4f", s.RedundancyRatio),
		fmt.Sprintf("%d", s.TotalSymbols),
		fmt.Sprintf("%d", s.MemTotalAlloc),
		fmt.Sprintf("%d", s.MemPeakHeap),
		fmt.Sprintf("%d", s.MemSys/(1024*1024)),
		fmt.Sprintf("%d", s.MemHeapIdle/(1024*1024)),
		fmt.Sprintf("%d", s.GCCount),
		fmt.Sprintf("%d", s.PauseTotalNs),
		fmt.Sprintf("%d", s.PauseP99Ns),
		fmt.Sprintf("%d", s.MaxPauseNs),
		fmt.Sprintf("%.2f", s.PauseStdDevNs),
		fmt.Sprintf("%.6f", s.GCCPUFraction),
		fmt.Sprintf("%d", s.MallocCount),
		fmt.Sprintf("%d", s.FreeCount),
		fmt.Sprintf("%d", s.HeapObjects),
		fmt.Sprintf("%d", s.StartGoroutines),
		fmt.Sprintf("%d", s.PeakGoroutines),
		fmt.Sprintf("%d", s.EndGoroutines),
		fmt.Sprintf("%d", s.MemPeakSampledHeap),
		fmt.Sprintf("%d", s.MemHeapInuse),
		fmt.Sprintf("%d", s.PktP50LatencyNs),
		fmt.Sprintf("%d", s.PktP95LatencyNs),
		fmt.Sprintf("%d", s.PktP99LatencyNs),
		fmt.Sprintf("%d", s.PktMaxLatencyNs),
		fmt.Sprintf("%d", s.ChunkP99LatencyNs),
		s.Status,
	}
}

func WriteTransferCSV(saveDir string, stats TransferStats) {
	if !CsvEnabled {
		return
	}
	csvDir := "results"
	if err := os.MkdirAll(csvDir, 0755); err != nil {
		log.Printf("[stats] Failed to create results directory: %v", err)
		return
	}
	csvPath := filepath.Join(csvDir, "transfer_stats.csv")

	writeHeader := false
	if _, err := os.Stat(csvPath); os.IsNotExist(err) {
		writeHeader = true
	}

	f, err := os.OpenFile(csvPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("[stats] Failed to open CSV file %s: %v", csvPath, err)
		return
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	if writeHeader {
		if err := w.Write(CSVHeader); err != nil {
			log.Printf("[stats] Failed to write CSV header: %v", err)
			return
		}
	}

	if err := w.Write(stats.toCSVRow()); err != nil {
		log.Printf("[stats] Failed to write CSV row: %v", err)
		return
	}

	log.Printf("[stats] Transfer stats written to %s", csvPath)
}
