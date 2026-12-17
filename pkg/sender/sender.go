/*
 * 软件著作权声明：
 * 本文件包含的代码是 FluteGo 软件的组成部分
 * 版权所有 (C) 2025
 * 保留所有权利。
 */

package sender

import (
	"FluteGo/constant"
	flutecrypto "FluteGo/pkg/crypto"
	"FluteGo/pkg/encoder"
	"FluteGo/pkg/meta"
	"FluteGo/pkg/metrics"
	pool "FluteGo/pkg/pool"
	"FluteGo/pkg/ringbuf"
	"FluteGo/pkg/scheduler"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"

	"time"

	"FluteGo/pkg/sock"

	"golang.org/x/time/rate"
)

// Sender 发送端核心结构
// 功能说明：
//
//	负责文件数据的读取、编码、分片和网络发送
//
// 核心特性：
//   - 支持多种前向纠错编码算法
//   - 内存映射文件读取，提高大文件处理性能
//   - 速率限制控制，避免网络拥塞
//   - 符号级交织发送，抵抗突发性丢包
//
// 设计模式：
//
//	使用工作池和连接池优化资源利用
type Sender struct {
	fdtID     uint8
	toi       uint32 // Transport Object Identifier (RFC 6726)
	tsi       uint32 // Transport Session Identifier (RFC 6726)
	config    encoder.EncoderConfig
	encoder   encoder.BaseEncoder
	inputFile *os.File

	fileSize   int64
	chunkCount uint32
	fd         int

	totalSent    int64
	totalPackets int64
	totalFiles   uint16
	startTime    time.Time
	// Per-file send timing
	sendStarted          int32
	sendStart            time.Time
	sendEnd              time.Time
	rateLimiter          *rate.Limiter
	rateLimitBytesPerSec int
	sentChunkBytes       int64
	onProgress           func(int64)
	MaxConcurrentSends   int
	fatalSendErr         int32   // 原子标记：发送遇到致命错误
	dropRatio            float64 // 随机丢包比例 (0.0-1.0)，0=不丢，0.09=丢9%
	CSVEnabled           bool
	symbolCipher         *flutecrypto.SymbolCipher
	lastPacketUnixNano   int64
	rngState             uint64
	lastPoolStats        ringbuf.Stats
	lastSchedStats       scheduler.DynamicPoolStats
	lastGCDelta          SenderGCStats
	profiler             *metrics.TransferProfiler
	lastProfile          metrics.ProfileReport
}

// SetProfiler 零侵入注入自定义性能/尾延迟/GC 采样器。
func (s *Sender) SetProfiler(p *metrics.TransferProfiler) {
	s.profiler = p
}

// ProfileReport 返回最近一次发送的 P99 尾延迟、GC 抖动、goroutine 与堆对象分配报告。
func (s *Sender) ProfileReport() metrics.ProfileReport {
	return s.lastProfile
}

// SenderGCStats 记录单次发送过程中的 GC 与内存抖动统计。
type SenderGCStats struct {
	NumGC        uint32
	PauseTotalNs uint64
	MaxPauseNs   uint64
	HeapAlloc    uint64
	TotalAlloc   uint64
	Sys          uint64
	Duration     time.Duration
	Throughput   float64
	Goodput      float64
}

// SetSymbolCipher 设置可选的 SM4-CTR 逐符号加密器（先 FEC 编码，后加密）。
func (s *Sender) SetSymbolCipher(c *flutecrypto.SymbolCipher) {
	s.symbolCipher = c
}

// LastPacketTime 返回最后一个包成功发送的时间。
func (s *Sender) LastPacketTime() time.Time {
	ns := atomic.LoadInt64(&s.lastPacketUnixNano)
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// PoolStats 返回最近一次发送的 RingBuffer 对象池统计。
func (s *Sender) PoolStats() ringbuf.Stats {
	return s.lastPoolStats
}

// SchedulerStats 返回最近一次发送的 agilePool 动态调度统计。
func (s *Sender) SchedulerStats() scheduler.DynamicPoolStats {
	return s.lastSchedStats
}

// GCStats 返回最近一次发送的 GC 与内存统计。
func (s *Sender) GCStats() SenderGCStats {
	return s.lastGCDelta
}

func (s *Sender) nextRandFloat() float64 {
	for {
		old := atomic.LoadUint64(&s.rngState)
		if old == 0 {
			old = 0x9e3779b97f4a7c15
		}
		x := old
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		if atomic.CompareAndSwapUint64(&s.rngState, old, x) {
			return float64(x>>11) / float64(uint64(1)<<53)
		}
	}
}

// SetProgressCallback 设置进度回调函数

// SetSendPercentage 设置发送百分比，用于模拟随机丢包恢复测试。
// percentage: 1-100，实际发送数据包的比例。若传入 91，则有 9% 的概率丢弃每个包。
func (s *Sender) SetSendPercentage(pct int32) {
	if pct >= 100 || pct <= 0 {
		s.dropRatio = 0
	} else {
		s.dropRatio = 1.0 - float64(pct)/100.0
	}
}
func (s *Sender) SetProgressCallback(cb func(int64)) {
	s.onProgress = cb
}

// GetTotalSent 返回已发送的总字节数（线程安全）
func (s *Sender) GetTotalSent() int64 {
	return atomic.LoadInt64(&s.totalSent)
}

// initEncoderConfig 初始化编码器配置
// 功能说明：
//
//	根据元数据包中的传输选项信息（OTI）构建编码器配置
//
// 参数：
//
//	mt - 元数据包，包含文件信息和传输参数
//
// 返回值：
//
//	encoder.EncoderConfig - 初始化完成的编码器配置
//
// 配置解析逻辑：
//  1. 确定编码算法类型
//  2. 计算分块大小和对齐
//  3. 设置RS码的参数（数据分片、校验分片）
//  4. 配置冗余比率和最大包大小
//
// 特殊处理：
//
//	对于Reed-Solomon编码，需要特殊处理符号大小
func initEncoderConfig(mt *meta.MetaPkt, redundancyRatio float64) encoder.EncoderConfig {
	// 获取编码器类型
	encoderType := mt.Oti.FECEncodingID

	// 基础文件信息
	fileSize := mt.File.TransferLen
	chunkSize := mt.Oti.MaximumChunkSize // symbol count per source block
	if chunkSize == 0 {
		chunkSize = uint32(constant.DefaultChunkSize)
	}
	// 符号大小处理
	symbolSize := mt.Oti.SymbolSize

	// 前向纠错参数
	dataShards := mt.Oti.DataShards      // Reed-Solomon
	parityShards := mt.Oti.ParityShards  // Reed-Solomon
	maxPacketSize := mt.MaxPacketSize

	// 构建编码器配置
	encoderConfig := encoder.EncoderConfig{
		Type:            encoder.EncoderType(encoderType),
		FileSize:        fileSize,
		ChunkSize:       chunkSize,
		SymbolSize:      symbolSize,
		DataShards:      uint16(dataShards),
		ParityShards:    uint16(parityShards),
		RedundancyRatio: redundancyRatio,
		MaxPacketSize:   maxPacketSize,
	}
	return encoderConfig
}

// InitSender 从元数据包初始化发送端
// 功能说明：
//
//	将元数据包转换为发送端配置，创建发送端实例
//
// 参数：
//
//	mt - 元数据包，包含完整的文件传输描述
//
// 返回值：
//
//	*Sender - 初始化的发送端实例
//	error - 初始化过程中的错误
//
// 路径解析：
//
//	尝试两种路径格式：直接文件路径和目录+文件名组合
func InitSender(mt *meta.MetaPkt, limiter *rate.Limiter, maxConcurrentSends int, redundancyRatio float64) (*Sender, error) {
	inputFilePath := mt.File.SendPath
	if _, err := os.Stat(inputFilePath); os.IsNotExist(err) {
		inputFilePath = filepath.Join(mt.File.SendPath, mt.File.Name)
	}

	config := initEncoderConfig(mt, redundancyRatio)
	// TOI 默认使用 FdtID,TSI 使用 0
	toi := uint32(mt.File.FdtID)
	tsi := uint32(0)
	return NewSender(inputFilePath, config, mt.File.FdtID, toi, tsi, mt.TotalFiles, limiter, maxConcurrentSends)
}

// NewSender 创建新的发送端实例
// 功能说明：
//
//	初始化发送端的所有组件，包括文件句柄、编码器、速率限制器等
//
// 参数：
//
//	inputFilePath - 输入文件的完整路径
//	config - 编码器配置参数
//	fdtID - 文件数据传输标识符
//	toi - Transport Object Identifier (RFC 6726)
//	tsi - Transport Session Identifier (RFC 6726)
//	totalFiles - 总文件数（用于计算速率限制）
//	limiter - 全局速率限制器（可选）
//	maxConcurrentSends - 最大并发发送数
//
// 返回值：
//
//	*Sender - 创建成功的发送端实例
//	error - 创建过程中的错误
//
// 关键步骤：
//  1. 打开并验证输入文件
//  2. 调整分块大小为内存页对齐
//  3. 创建指定类型的编码器
//  4. 配置速率限制器
//
// 错误处理：
//
//	文件不存在、文件为空、分块大小无效等情况
func NewSender(inputFilePath string, config encoder.EncoderConfig, fdtID uint8, toi uint32, tsi uint32, totalFiles uint16, limiter *rate.Limiter, maxConcurrentSends int) (*Sender, error) {
	// 打开输入文件
	file, err := os.Open(inputFilePath)
	if err != nil {
		return nil, err
	}

	// 获取文件信息
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}

	// 检查文件是否为空
	if info.Size() == 0 {
		file.Close()
		return nil, fmt.Errorf("input file is empty")
	}

	// ChunkSize 现在是 symbol 数量，需要转换为字节数用于文件分块
	symbolsPerChunk := int(config.ChunkSize)
	if symbolsPerChunk <= 0 {
		file.Close()
		return nil, fmt.Errorf("invalid chunk size (symbol count): %d", config.ChunkSize)
	}
	chunkBytes := int64(symbolsPerChunk) * int64(config.SymbolSize) // 每个 chunk 的字节数

	config.FileSize = uint64(info.Size())
	config.Fd = int(file.Fd())
	config.FName = inputFilePath

	// 创建编码器实例
	enc, err := encoder.NewEncoder(config)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("failed to create encoder: unsupported type %d", config.Type)
	}

	// 计算总分块数（基于字节数）
	chunkCount := uint32((info.Size() + chunkBytes - 1) / chunkBytes)

	// 配置速率限制器
	var rateBytesPerSec int
	if limiter != nil {
		// 如果提供了全局限制器，使用它
		rateBytesPerSec = int(limiter.Limit())
	} else {
		// 如果没有提供全局限制器，则创建独立的限制器
		// 根据总文件数平分默认带宽
		limitMbps := float64(constant.DefaultSendRateLimitMbps)
		if totalFiles > 0 {
			limitMbps /= float64(totalFiles)
		}
		limiter, rateBytesPerSec = CreateRateLimiter(limitMbps, int(config.MaxPacketSize))
		if limiter != nil {
			log.Printf("Created per-file rate limiter: %.2f Mbps", limitMbps)
		}
	}

	// 创建发送端实例
	sender := &Sender{
		fdtID:                fdtID,
		toi:                  toi,
		tsi:                  tsi,
		config:               config,
		encoder:              enc,
		inputFile:            file,
		fileSize:             info.Size(),
		chunkCount:           chunkCount,
		fd:                   int(file.Fd()),
		startTime:            time.Now(),
		rateLimiter:          limiter,
		rateLimitBytesPerSec: rateBytesPerSec,
		totalFiles:           totalFiles,
		MaxConcurrentSends:   maxConcurrentSends,
	}
	// Log redundancy parameters
	symPerChunk := int64(symbolsPerChunk) // ChunkSize 现在是 symbol 数量
	switch config.Type {
	case encoder.EncoderNoCode:
		log.Printf("[Sender] fdtID(%d) FEC=NoCode, Symbol=%d, SymbolsPerChunk=%d, Chunks=%d, ChunkBytes=%d, Overhead=0%%",
			fdtID, config.SymbolSize, symbolsPerChunk, chunkCount, chunkBytes)
	case encoder.EncoderRaptorQ:
		overheadPct := (config.RedundancyRatio - 1.0) * 100
		totalSym := int64(float64(symPerChunk) * config.RedundancyRatio)
		log.Printf("[Sender] fdtID(%d) FEC=RaptorQ, Symbol=%d, SymbolsPerChunk=%d, Chunks=%d, ChunkBytes=%d, Ratio=%.2f, TotalSymbols=%d, Overhead=+%.2f%%",
			fdtID, config.SymbolSize, symbolsPerChunk, chunkCount, chunkBytes,
			config.RedundancyRatio, totalSym, overheadPct)
	}
	sender.rngState = uint64(time.Now().UnixNano()) ^ (uint64(fdtID) << 32) | 1
	return sender, nil
}

// CreateRateLimiter 创建全局速率限制器
// 功能说明：
//
//	根据配置的总带宽和最大包大小创建速率限制器
//
// 参数：
//
//	limitMbps - 总带宽限制 (Mbps)
//	maxPacketSize - 最大数据包大小（字节）
//
// 返回值：
//
//	*rate.Limiter - 速率限制器实例
//	int - 每秒字节数限制
//
// 算法逻辑：
//  1. 转换为每秒字节数
//  2. 设置较大的突发大小以避免限制过严
//  3. 考虑包大小对突发大小的影响
func CreateRateLimiter(limitMbps float64, maxPacketSize int) (*rate.Limiter, int) {
	log.Printf("Configured rate limit: %.2f Mbps", limitMbps)

	// 检查是否需要速率限制
	if limitMbps <= 0 {
		return nil, 0
	}

	// 转换为每秒字节数
	bytesPerSec := int(limitMbps * 1_000_000 / 8)
	if bytesPerSec <= 0 {
		return nil, 0
	}

	// 计算突发大小（桶容量）- 使用较大的突发以避免限制过严
	// 设置为 0.5 秒的数据量，这样可以容纳短暂的突发流量
	burst := bytesPerSec / 2
	if burst <= 0 {
		burst = bytesPerSec
	}

	// 考虑包大小，确保突发至少能容纳一个完整的数据包
	packetSize := 1500
	if maxPacketSize > 0 {
		packetSize = int(maxPacketSize) + 8 // 包含序列号头部
	}
	if burst < packetSize {
		burst = packetSize
	}

	log.Printf("Rate limiter: %d bytes/sec, burst: %d bytes", bytesPerSec, burst)

	// 创建令牌桶速率限制器
	limiter := rate.NewLimiter(rate.Limit(float64(bytesPerSec)), burst)
	return limiter, bytesPerSec
}

type sendTask struct {
	chunkIdx   uint32
	symbolID   uint32
	buf        []byte
	enqueuedAt int64
}

// processSendTask 异步处理发送任务
func (s *Sender) processSendTask(sck *sock.MsSocket, bufPool *ringbuf.ByteRingPool, profiler *metrics.TransferProfiler, task sendTask) {
	buf := task.buf
	chunkIdx := task.chunkIdx
	symbolID := task.symbolID

	// 构建 LCT 头部 (RFC 6726)
	lctHeader := meta.NewLCTHeader(s.toi, uint8(s.config.Type), s.tsi)
	lctHeader.ChunkIndex = chunkIdx
	lctHeader.SymbolID = symbolID

	// 编码 LCT 头部
	lctBytes, err := lctHeader.Encode()
	if err != nil {
		log.Printf("encode LCT header failed: chunk %d symbol %d: %v", chunkIdx, symbolID, err)
		bufPool.Put(buf[:cap(buf)])
		atomic.StoreInt32(&s.fatalSendErr, 1)
		return
	}

	// 将 LCT 头部复制到缓冲区开头
	copy(buf[:meta.LCTHeaderLength], lctBytes)

	// 随机丢包：按 dropRatio 概率跳过发送
	if s.dropRatio > 0 && s.nextRandFloat() < s.dropRatio {
		bufPool.Put(buf[:cap(buf)])
		return
	}

	// 发送数据
	if _, err := sck.Socket.WriteToUDP(buf, sck.Addr); err != nil {
		log.Printf("write failed: chunk %d symbol %d: %v", chunkIdx, symbolID, err)
		bufPool.Put(buf[:cap(buf)])
		atomic.StoreInt32(&s.fatalSendErr, 1) // 标记致命错误
		return
	}
	// 标记连接已使用
	sck.MarkSent()
	nowNs := time.Now().UnixNano()
	atomic.StoreInt64(&s.lastPacketUnixNano, nowNs)
	if profiler != nil && task.enqueuedAt > 0 {
		profiler.RecordPacketNs(nowNs - task.enqueuedAt)
	}

	// 标记发送开始（第一次成功写）
	if atomic.CompareAndSwapInt32(&s.sendStarted, 0, 1) {
		s.sendStart = time.Now()
	}
	// 返还缓冲区到 RingBuffer 池中
	bufPool.Put(buf[:cap(buf)])

	// 更新统计信息
	atomic.AddInt64(&s.totalPackets, 1)
	sent := atomic.AddInt64(&s.totalSent, int64(len(buf)))
	if s.onProgress != nil {
		s.onProgress(sent)
	}
}

// GetTotalBytesToSend 计算预计发送的总字节数（包含头部）
func (s *Sender) GetTotalBytesToSend() int64 {
	// For NoCode and RaptorQ
	symSize := int64(s.config.SymbolSize)
	if symSize == 0 {
		symSize = 1
	}

	// ChunkSize 现在是 symbol 数量，需要转换为字节数
	symbolsPerChunk := int64(s.config.ChunkSize)
	chunkBytes := symbolsPerChunk * symSize
	fileSize := int64(s.fileSize)

	// Calculate full chunks
	fullChunks := fileSize / chunkBytes
	lastChunkSize := fileSize % chunkBytes

	var totalBytes int64

	// Helper to calculate bytes for a chunk of given size
	calcChunkBytes := func(size int64) int64 {
		symbols := (size + symSize - 1) / symSize
		if s.config.Type == encoder.EncoderRaptorQ {
			symbols = int64(float64(symbols) * s.config.RedundancyRatio)
			// RaptorQ typically sends full symbols
			return symbols * int64(symSize+meta.LCTHeaderLength)
		}
		// NoCode: payload is exactly size, plus headers
		return size + (symbols * meta.LCTHeaderLength)
	}

	if fullChunks > 0 {
		totalBytes += fullChunks * calcChunkBytes(chunkBytes)
	}
	if lastChunkSize > 0 {
		totalBytes += calcChunkBytes(lastChunkSize)
	}

	return totalBytes
}

// Start 启动数据传输
// 功能说明：
//
//	启动文件数据的读取、编码和网络发送过程
//
// 参数：
//
//	ctx - 上下文，用于传递取消信号和控制流程
//
// 返回值：
//
//	error - 发送过程中的错误
//
// 核心流程：
//  1. 从连接池获取UDP连接
//  2. 初始化缓冲区池
//  3. 设置内存映射数据提供器
//  4. 创建发送回调函数
//  5. 调用编码器进行编码和发送
//
// 关键技术：
//   - 内存映射：提高大文件读取性能
//   - 符号级交织：抵抗突发丢包
//   - 连接池：复用网络连接
//   - 缓冲区池：减少内存分配开销
func (s *Sender) Start(ctx context.Context) error {
	profiler := s.profiler
	if profiler == nil {
		profiler = metrics.NewTransferProfiler(50 * time.Millisecond)
	}

	// 获取全局连接池
	p := pool.GetConnPool()
	if p == nil {
		return fmt.Errorf("connection pool not initialized")
	}

	// 获取文件传输连接
	var getErr error
	_, conns, getErr := p.GetFileConn(s.fdtID)
	if getErr != nil {
		return fmt.Errorf("failed to get connections for fdtID %d: %w", s.fdtID, getErr)
	}

	if len(conns) == 0 {
		return fmt.Errorf("no connections available for fdtID %d", s.fdtID)
	}

	// 使用第一个连接（简化实现，实际可轮询）
	conn := conns[0]

	// 启动保活协程，防止在准备阶段或发送间隙连接被回收
	// 特别是对于第二个文件，连接可能已经处于空闲监控状态

	// 随机丢包模式：记录 drop 比例用于日志
	if s.dropRatio > 0 {
		log.Printf("fdtID(%d): random drop mode enabled, dropRatio=%.2f (send ≈ %.0f%%)", s.fdtID, s.dropRatio, (1.0-s.dropRatio)*100)
	}

	keepAliveStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-keepAliveStop:
				return
			case <-ticker.C:
				conn.MarkSent()
			}
		}
	}()
	defer close(keepAliveStop)

	// 初始化预分配 RingBuffer 缓冲池（替代 sync.Pool，消除 GC 扫描与周期性清空抖动）
	packetBufSize := meta.LCTHeaderLength + int(s.config.SymbolSize)
	bufPool := ringbuf.NewByteRingPool(32768, packetBufSize)

	// 使用基于 agilePool/v2 的动态协程池根据任务量动态调度发送 goroutine
	maxWorkers := int64(runtime.NumCPU() * 4)
	if maxWorkers < 8 {
		maxWorkers = 8
	}
	dynPool := scheduler.NewDynamicPool(scheduler.DynamicPoolConfig{
		PoolOptions: scheduler.PoolOptions{
			MaxWorkers:        maxWorkers,
			TaskQueueSize:     16384,
			WarmIdleWorkers:   -1,
			UseBacklogScaling: true,
			CleanPeriod:       200 * time.Millisecond,
		},
		OnTaskTiming: func(queueWait, _ time.Duration) {
			profiler.RecordQueueWaitNs(queueWait.Nanoseconds())
		},
	})
	defer dynPool.Close()

	// 移除 mmap，改用直接文件读取
	// mappedData, mapErr := mmap.Map(s.inputFile, mmap.RDONLY, 0)
	// if mapErr != nil {
	// 	return fmt.Errorf("mmap file failed: %w", mapErr)
	// }
	// defer mappedData.Unmap()

	// 数据提供器函数 - 通过 ReadAt 直接读取文件
	// 这种方式对超大文件更稳定，且不会占用大量虚拟内存
	// ChunkSize 现在是 symbol 数量，需要转换为字节数
	chunkBytes := int64(s.config.ChunkSize) * int64(s.config.SymbolSize)
	provider := func(chunkIdx uint32) ([]byte, int, error) {
		if chunkIdx >= s.chunkCount {
			return nil, 0, fmt.Errorf("chunk index out of bounds")
		}

		// 计算文件偏移
		offset := int64(chunkIdx) * chunkBytes
		if offset >= s.fileSize {
			return nil, 0, fmt.Errorf("chunk offset out of bounds")
		}

		// 计算分块长度
		length := chunkBytes
		if offset+length > s.fileSize {
			length = s.fileSize - offset
		}

		// 分配缓冲区并读取数据
		// 注意：这里每次都会分配内存，但对于大文件传输，相比 mmap 的缺页中断开销，
		// 这种方式更可控，且 Go 的 GC 对这种短期小对象处理很快。
		// 如果追求极致性能，可以使用 sync.Pool 复用这个 buffer，
		// 但考虑到 encoder 可能会持有这个 slice，需要小心处理生命周期。
		data := make([]byte, length)
		n, err := s.inputFile.ReadAt(data, offset)
		if err != nil && err != io.EOF {
			return nil, 0, fmt.Errorf("read file failed at offset %d: %w", offset, err)
		}

		// ReadAt 可能返回少于请求的数据（如果遇到 EOF），但我们已经计算了 length
		// 所以如果 n < length 且没有 error，通常是不应该发生的（除非文件被截断）
		if int64(n) < length {
			// 调整 slice 大小
			data = data[:n]
		}

		return data, n, nil
	}

	// 创建发送回调函数
	callback := encoder.NewChunkSendCallback(ctx, func(chunkIdx uint32, symbolID uint32, chunkSz uint32, symbolData []byte) error {
		// 应用速率限制
		if s.rateLimiter != nil {
			packetBytes := len(symbolData) + meta.LCTHeaderLength // LCT header (24 bytes)
			if err := s.rateLimiter.WaitN(ctx, packetBytes); err != nil {
				return fmt.Errorf("rate limit wait failed: %w", err)
			}
		}

		// 从 RingBuffer 池获取缓冲区并复制数据
		buf := bufPool.Get()
		needed := meta.LCTHeaderLength + len(symbolData)
		if cap(buf) < needed {
			buf = make([]byte, needed)
		}
		buf = buf[:needed]
		copy(buf[meta.LCTHeaderLength:], symbolData)

		// 创新点三（正交设计）：先 FEC 编码，后逐符号 SM4-CTR 加密（密文长度与明文严格一致）
		if s.symbolCipher != nil {
			payload := buf[meta.LCTHeaderLength:needed]
			if encErr := s.symbolCipher.CryptSymbol(s.toi, chunkIdx, symbolID, payload, payload); encErr != nil {
				bufPool.Put(buf[:cap(buf)])
				return fmt.Errorf("SM4-CTR encrypt failed: %w", encErr)
			}
		}

		// 发生致命错误时停止编码，防止空转
		if atomic.LoadInt32(&s.fatalSendErr) == 1 {
			bufPool.Put(buf[:cap(buf)])
			return fmt.Errorf("fatal send error")
		}
		task := sendTask{chunkIdx: chunkIdx, symbolID: symbolID, buf: buf, enqueuedAt: time.Now().UnixNano()}
		if subErr := dynPool.SubmitCtx(ctx, func() error {
			s.processSendTask(conn, bufPool, profiler, task)
			return nil
		}); subErr != nil {
			bufPool.Put(buf[:cap(buf)])
			return subErr
		}
		return nil
	})

	// 启动编码和发送过程
	var err error
	err = s.encoder.Encode(ctx, s.chunkCount, provider, callback)

	// 等待 agilePool 动态调度池中的所有发送任务完成
	dynPool.Wait()
	s.lastPoolStats = bufPool.Stats()
	s.lastSchedStats = dynPool.Stats()

	// 标记发送结束并记录时间（如果曾经开始过）
	if atomic.LoadInt32(&s.sendStarted) == 1 {
		s.sendEnd = time.Now()
		dur := s.sendEnd.Sub(s.sendStart)
		totalBytes := atomic.LoadInt64(&s.totalSent)

		seconds := dur.Seconds()
		if seconds <= 0 {
			seconds = 0.000001 // 防止除以零，对于极小文件假设1微秒
		}

		mbps := (float64(totalBytes) * 8.0 / seconds) / 1e6

		log.Printf("fdtID(%d): send finished at %s, duration=%s", s.fdtID, s.sendEnd.Format(time.RFC3339Nano), dur.String())
		log.Printf("fdtID(%d): bytes sent=%d, duration=%s, throughput=%.4f Mbps", s.fdtID, totalBytes, dur.String(), mbps)
		log.Printf("fdtID(%d): total chunks sent=%d", s.fdtID, s.chunkCount)

		// 计算有效传输速率 (Goodput)
		goodput := (float64(s.fileSize) * 8.0 / seconds) / 1e6

		log.Printf("fdtID(%d): file size=%d, effective rate (goodput)=%.4f Mbps", s.fdtID, s.fileSize, goodput)
		// Redundancy statistics
		totalPackets := atomic.LoadInt64(&s.totalPackets)
		headerBytes := totalPackets * 8
		symbolPayload := totalBytes - headerBytes // pure symbol data, without 8-byte seq header
		wireOverhead := totalBytes - s.fileSize
		symOverhead := symbolPayload - s.fileSize
		wireRatio := float64(totalBytes) / float64(s.fileSize)
		symRatio := float64(symbolPayload) / float64(s.fileSize)
		log.Printf("fdtID(%d): redundancy stats: packets=%d, file=%d bytes, header=%d bytes",
			s.fdtID, totalPackets, s.fileSize, headerBytes)
		log.Printf("fdtID(%d):   symbol layer: payload=%d bytes, ratio=%.4f, overhead=+%d bytes (+%.2f%%)",
			s.fdtID, symbolPayload, symRatio, symOverhead, (symRatio-1.0)*100)
		log.Printf("fdtID(%d):   wire layer:   total=%d bytes, ratio=%.4f, overhead=+%d bytes (+%.2f%%)",
			s.fdtID, totalBytes, wireRatio, wireOverhead, (wireRatio-1.0)*100)

		// FEC-specific details — also compute baseSymbols for CSV logging
		var baseSymbols int64
		switch s.config.Type {
		case encoder.EncoderRaptorQ:
			symSz := int64(s.config.SymbolSize)
			if symSz == 0 {
				symSz = 1
			}
			// ChunkSize 现在是 symbol 数量，需要转换为字节数
			chunkBytes := int64(s.config.ChunkSize) * symSz
			lastSz := s.fileSize % chunkBytes
			fullCh := s.fileSize / chunkBytes
			baseSymbols = fullCh * ((chunkBytes + symSz - 1) / symSz)
			if lastSz > 0 {
				baseSymbols += (lastSz + symSz - 1) / symSz
			}
			totalSymWithRatio := int64(float64(baseSymbols) * s.config.RedundancyRatio)
			log.Printf("fdtID(%d):   RaptorQ detail: baseSymbols~%d, withRatio=%d, actualSent=%d, extra=%+d",
				s.fdtID, baseSymbols, totalSymWithRatio, totalPackets, totalPackets-int64(baseSymbols))
		case encoder.EncoderNoCode:
			symSz := int64(s.config.SymbolSize)
			if symSz == 0 {
				symSz = 1
			}
			baseSymbols = (s.fileSize + symSz - 1) / symSz
			log.Printf("fdtID(%d):   NoCode detail: baseSymbols=%d, actualSent=%d, overhead=0",
				s.fdtID, baseSymbols, totalPackets)
		}

		// Write CSV performance record (if enabled)
		if s.CSVEnabled {
			csvDir := "results"
			if err := os.MkdirAll(csvDir, 0755); err != nil {
				log.Printf("[CSV] failed to create results directory: %v", err)
			}
			csvPath := filepath.Join(csvDir, "sender_performance.csv")
			// 修复符号数 = 实际发送符号数 - 源符号数
			repairSymbols := totalPackets - baseSymbols
			if repairSymbols < 0 {
				repairSymbols = 0
			}
			status := "sent"
			sendPct := (1.0 - s.dropRatio) * 100
			if sendPct < 100 {
				status = fmt.Sprintf("partial_%.0fpct", sendPct)
			}
			writeSendCSV(
				csvPath, sendPct,
				s.fdtID, fecTypeName(s.config.Type), filepath.Base(s.config.FName),
				s.fileSize, s.config.ChunkSize, s.config.SymbolSize, s.chunkCount,
				s.config.RedundancyRatio,
				s.sendEnd, dur, mbps, goodput,
				totalPackets, totalBytes, headerBytes, symbolPayload,
				symRatio, wireRatio, symOverhead, wireOverhead,
				baseSymbols, repairSymbols, status,
			)
		}

		// 零侵入运行时指标汇总（尾延迟 P99、GC 抖动、Goroutine 与堆对象分配）
		rep := profiler.Finish()
		s.lastProfile = rep
		s.lastGCDelta = SenderGCStats{
			NumGC:        rep.Runtime.NumGC,
			PauseTotalNs: rep.Runtime.PauseTotalNs,
			MaxPauseNs:   rep.Runtime.PauseMaxNs,
			HeapAlloc:    rep.Runtime.HeapAllocBytes,
			TotalAlloc:   rep.Runtime.TotalAllocBytes,
			Sys:          rep.Runtime.SysBytes,
			Duration:     dur,
			Throughput:   mbps,
			Goodput:      goodput,
		}
	} else {
		s.lastProfile = profiler.Finish()
	}
	return err
}

// fecTypeName returns human-readable name for the FEC encoder type.
func fecTypeName(t encoder.EncoderType) string {
	switch t {
	case encoder.EncoderNoCode:
		return "NoCode"
	case encoder.EncoderRaptorQ:
		return "RaptorQ"
	default:
		return "Unknown"
	}
}

// writeSendCSV appends a single sender performance record to the CSV file,
// creating the file with a header row if it does not exist yet.
func writeSendCSV(csvPath string, sendPct float64,
	fdtID uint8, fecType string, fileName string, fileSize int64,
	chunkSize uint32, symbolSize uint16, chunks uint32, configRatio float64,
	sendEnd time.Time, dur time.Duration, throughputMbps float64, goodputMbps float64,
	totalPackets int64, totalBytes int64, headerBytes int64, symbolPayload int64,
	symRatio float64, wireRatio float64, symOverhead int64, wireOverhead int64,
	baseSymbols int64, repairSymbols int64, status string) {

	needHeader := false
	if _, err := os.Stat(csvPath); os.IsNotExist(err) {
		needHeader = true
	}

	f, err := os.OpenFile(csvPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("[CSV] failed to open/create %s: %v", csvPath, err)
		return
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	if needHeader {
		w.Write([]string{
			"Timestamp", "FdtID", "FEC", "FileName", "FileSize",
			"SymbolSize", "SourceBlockSize", "RepairSymbols",
			"RedundancyRatioPct", "TotalSentSymbols",
			"Chunks", "ConfigRatio", "SendPercentage",
			"DurationSec", "ThroughputMbps", "GoodputMbps",
			"TotalPackets", "TotalBytes", "HeaderBytes", "SymbolPayload",
			"SymRatio", "WireRatio", "SymOverheadBytes", "WireOverheadBytes",
			"SourceBlockSymbols", "RepairSymbols",
			"TotalPackets", "TotalBytes",
			"Status",
		})
	}

	// 使用传入的 repairSymbols 和 status 参数
	var redundancyPct float64
	if baseSymbols > 0 {
		redundancyPct = float64(repairSymbols) / float64(baseSymbols) * 100
	}

	record := []string{
		sendEnd.Format(time.RFC3339),
		strconv.Itoa(int(fdtID)),
		fecType,
		fileName,
		strconv.FormatInt(fileSize, 10),
		strconv.Itoa(int(symbolSize)),
		strconv.FormatUint(uint64(chunkSize), 10),
		strconv.FormatInt(repairSymbols, 10),
		strconv.FormatFloat(redundancyPct, 'f', 2, 64),
		strconv.FormatInt(totalPackets, 10),
		strconv.FormatUint(uint64(chunks), 10),
		strconv.FormatFloat(configRatio, 'f', 2, 64),
		strconv.FormatFloat(sendPct, 'f', 1, 64),
		strconv.FormatFloat(dur.Seconds(), 'f', 6, 64),
		strconv.FormatFloat(throughputMbps, 'f', 4, 64),
		strconv.FormatFloat(goodputMbps, 'f', 4, 64),
		strconv.FormatInt(totalPackets, 10),
		strconv.FormatInt(totalBytes, 10),
		strconv.FormatInt(headerBytes, 10),
		strconv.FormatInt(symbolPayload, 10),
		strconv.FormatFloat(symRatio, 'f', 4, 64),
		strconv.FormatFloat(wireRatio, 'f', 4, 64),
		strconv.FormatInt(symOverhead, 10),
		strconv.FormatInt(wireOverhead, 10),
		strconv.FormatInt(baseSymbols, 10),
		strconv.FormatInt(repairSymbols, 10),
		status,
	}

	if err := w.Write(record); err != nil {
		log.Printf("[CSV] write error: %v", err)
	}
}
