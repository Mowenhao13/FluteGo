/*
 * 软件著作权声明：
 * 本文件包含的代码是 FluteGo 软件的组成部分
 * 版权所有 (C) 2025
 * 保留所有权利。
 */

package system

import (
	"FluteGo/constant"
	"FluteGo/pkg/audit"
	flutecrypto "FluteGo/pkg/crypto"
	"FluteGo/pkg/errs"
	"FluteGo/pkg/filedesc"
	meta "FluteGo/pkg/meta"
	"FluteGo/pkg/metrics"
	"FluteGo/pkg/oti"
	"FluteGo/pkg/pool"
	receiver "FluteGo/pkg/receiver"
	"FluteGo/pkg/ringbuf"
	"FluteGo/pkg/scheduler"
	"FluteGo/pkg/sock"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// ReceiverSystem 接收端系统
// 功能说明：
//
//	管理文件接收的整个生命周期，包括元数据接收、文件数据接收、错误处理和状态报告
//
// 核心组件：
//   - 元数据接收程序：监听UDP端口接收文件传输的元数据
//   - 文件接收程序：根据元数据启动多端口并行接收文件数据
//   - 错误处理程序：分级处理各种类型的错误
//   - 连接池管理：复用UDP连接，提高性能
//
// 设计模式：
//
//	使用工作池模式控制并发接收任务，避免资源耗尽
type ReceiverSystem struct {
	ctx             context.Context
	cancel          context.CancelFunc
	metaChan        chan *meta.MetaPkt
	metaCloseOnce   sync.Once
	errChans        errs.ErrorChannels
	dynPool         *scheduler.DynamicPool
	wg              sync.WaitGroup
	activeReceivers int32
	maxWorkers      int32
	enableMd5       bool
	recvPool        *pool.ConnPool
	metaConn        *sock.MsSocket
	fileDataConn    *sock.MsSocket // 共享的统一端口连接（BASE_FILE_PORT=3400），同时承载 FDT(TOI=0) 与文件数据(TOI>0)
	targets         sync.Map
	curReceived     sync.Map

	// 国密可信配置与链式审计日志
	secMu         sync.RWMutex
	sm4Cipher     *flutecrypto.SymbolCipher
	sm4Enabled    bool
	sm4KeyMask    string
	sm2PubKey     *ecdsa.PublicKey
	sm2PubHex     string
	sm2VerifyMode string // "off" | "optional" | "strict"
	AuditLogger   *audit.Logger

	// 逐块接收与历史诊断快照
	diagMu      sync.RWMutex
	diagHistory map[uint8]FileDiagnostics

	// 单端口架构下活跃的 Receiver 映射（fdtID -> *receiver.Receiver）
	activeReceiverMap sync.Map

	// 诊断计数器：dropped=队列满丢弃，orphan=Receiver未注册时丢弃
	droppedPackets   uint64
	orphanPackets    uint64
	fdtPackets       uint64 // TOI=0 的 FDT 包数
	fileDataPackets  uint64 // TOI>0 的文件数据包数
	lctDecodeErrors  uint64 // LCT 头部解码失败数

	// orphan 包缓存：fdtID -> *orphanBuffer
	// 统一端口架构下，文件数据包可能在 Receiver 注册前到达，
	// 这些包会被缓存，待 Receiver 注册后立即回放，避免窗口期丢包。
	orphanBufs    sync.Map
	orphanBufSize int // 每个 fdtID 最多缓存的 orphan 包数

	FileReporter FileReporter
	DestIP       string
	SaveDir      string
	saveDirMu    sync.RWMutex // protects SaveDir for concurrent reads/writes

	// OnMetaReceived is an optional callback invoked once per unique FdtID when
	// a MetaPkt is accepted. Set this before calling StartMetaProgram.
	OnMetaReceived   func(fdtID uint8, fileName string, fileSize int64, fecType, md5 string)
	OnMetaReceivedEx func(pkt *meta.MetaPkt, fecType string)
	OnFileCompleted  func(diag FileDiagnostics)
}

// FileDiagnostics 保存单个接收任务的逐块与可信验证诊断快照。
type FileDiagnostics struct {
	FdtID           uint8
	FileName        string
	Status          string
	ChunksDone      uint32
	ChunksTotal     uint32
	ChunksRecovered uint32
	LastPacketTime  string
	SigVerified     string
	ExpectedSM3     string
	ActualSM3       string
	SM3Verified     bool
	Encrypted       bool
	Priority        string
	Stats           receiver.TransferStats
	Profile         metrics.ProfileReport
	Chunks          []audit.ChunkDiag
}

// FileReporter 文件报告器
// 功能说明：
//
//	收集和分发文件传输的状态报告
//
// 设计特点：
//
//	使用通道机制实现生产者-消费者模式，解耦报告生成和消费
type FileReporter struct {
	ReportChan chan FileReport
	FileChans  map[uint8]chan FileReport
}

// FileReport 文件传输报告
// 字段说明：
//
//	FdtID         - 文件数据传输标识符，唯一标识一个传输任务
//	TotalBytes    - 文件总字节数
//	ReceivedBytes - 已接收字节数
//	Status        - 传输状态：0-传输中，1-已完成，2-错误
//	TotalFiles    - 总文件数（在批量传输中使用）
type FileReport struct {
	FdtID         uint8
	TotalBytes    uint64
	ReceivedBytes uint64
	Status        uint8 // 0-transferring, 1-completed, 2-error
	TotalFiles    uint16
}

// contextKey 上下文键类型
// 用途：
//
//	用于在context.Context中安全地存储和检索值
//	防止键名冲突
type contextKey struct {
	name string
}

// 上下文键定义
// 使用私有结构体类型作为键，避免字符串键的冲突风险
var (
	fdtIDKey    = contextKey{"fdtID"}
	fileSizeKey = contextKey{"fileSize"}
)

// InitReceiverSystem 初始化接收端系统
// 功能说明：
//
//	创建并配置接收端系统的所有组件
//
// 参数：
//
//	maxWorkers - 最大工作协程数，控制并发接收任务数
//	destIP     - 目标IP地址，用于绑定网络连接
//	saveDir    - 文件保存目录路径
//
// 返回值：
//
//	*ReceiverSystem - 初始化完成的接收端系统实例
//	error - 初始化过程中发生的错误
//
// 初始化步骤：
//  1. 创建工作池和错误通道
//  2. 初始化全局连接池
//  3. 设置文件报告器
func InitReceiverSystem(maxWorkers int32, destIP string, saveDir string, enableMd5 bool) (*ReceiverSystem, error) {
	return InitReceiverSystemWithMulticast(maxWorkers, destIP, saveDir, enableMd5, "")
}

// InitReceiverSystemWithMulticast 初始化接收端系统（支持多播）
// 功能说明：
//
//	创建并配置接收端系统的所有组件，支持加入多播组
//
// 参数：
//
//	maxWorkers  - 最大工作协程数，控制并发接收任务数
//	destIP      - 目标IP地址，用于绑定网络连接
//	saveDir     - 文件保存目录路径
//	enableMd5   - 是否启用MD5校验
//	multicastIP - 多播地址，为空时表示单播模式
//
// 返回值：
//
//	*ReceiverSystem - 初始化完成的接收端系统实例
//	error - 初始化过程中发生的错误
func InitReceiverSystemWithMulticast(maxWorkers int32, destIP string, saveDir string, enableMd5 bool, multicastIP string) (*ReceiverSystem, error) {
	// 参数验证和默认值设置
	if maxWorkers <= 0 {
		maxWorkers = 2 // 单文件传输，避免并行解码拖慢速度
	}

	// 创建可取消的上下文
	ctx, cancel := context.WithCancel(context.Background())

	// 初始化系统实例（使用 agilePool/v2 动态调度接收工作协程）
	dynPool := scheduler.NewDynamicPool(scheduler.DynamicPoolConfig{
		PoolOptions: scheduler.PoolOptions{
			MaxWorkers:        int64(maxWorkers),
			TaskQueueSize:     64,
			WarmIdleWorkers:   -1,
			UseBacklogScaling: true,
			CleanPeriod:       500 * time.Millisecond,
		},
	})

	s := &ReceiverSystem{
		ctx:           ctx,
		cancel:        cancel,
		metaChan:      make(chan *meta.MetaPkt, 20),
		errChans:      errs.InitErrorChannels(),
		dynPool:       dynPool,
		maxWorkers:    maxWorkers,
		enableMd5:     enableMd5,
		sm2VerifyMode: "optional",
		diagHistory:   make(map[uint8]FileDiagnostics),
		FileReporter: FileReporter{
			ReportChan: make(chan FileReport, 100),
			FileChans:  make(map[uint8]chan FileReport),
		},
		DestIP:  destIP,
		SaveDir: saveDir,
	}

	// 初始化全局连接池
	pool.InitConnPoolWithMulticast(destIP, constant.POOL_RECV, multicastIP)
	s.recvPool = pool.GetConnPool()
	if s.recvPool == nil {
		return nil, fmt.Errorf("pool not initialized")
	}

	// 设置 orphan 包缓存上限（每个 fdtID 最多缓存 4096 个包 = ~4MB 内存）
	s.orphanBufSize = 4096

	return s, nil
}

// StartErrorProgram 启动错误处理程序
// 功能说明：
//
//	在独立协程中启动错误处理循环
//
// 设计模式：
//
//	使用多路复用选择器从不同级别的错误通道读取错误
//
// 错误级别：
//
//	Debug    - 调试信息，仅记录日志
//	Warning  - 警告信息，记录日志并可进行恢复操作
//	Error    - 一般错误，影响单个文件传输
//	Fatal    - 严重错误，可能停止整个系统
func (s *ReceiverSystem) StartErrorProgram() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.handleErrors()
	}()
}

// handleErrors 错误处理主循环
// 功能说明：
//
//	持续监听各个错误级别的通道，分发处理不同类型的错误
//
// 处理流程：
//  1. 从错误通道接收错误
//  2. 根据错误级别记录日志
//  3. 调用对应的错误处理器
//
// 退出条件：
//
//	当系统上下文被取消时退出循环
func (s *ReceiverSystem) handleErrors() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case debugErr := <-s.errChans.DebugChan:
			// 调试信息，通常只记录日志
			log.Printf("DEBUG: %v", debugErr)
			s.handleDebug(debugErr)
		case warningErr := <-s.errChans.WarningChan:
			// 警告信息，记录日志并可能进行一些恢复操作
			log.Printf("WARNING: %v", warningErr)
			s.handleWarning(warningErr)

		case errorErr := <-s.errChans.ErrorChan:
			// 一般错误，需要记录并可能影响单个文件传输
			log.Printf("ERROR: %v", errorErr)
			s.handleError(errorErr)
		case fatalErr := <-s.errChans.FatalChan:
			// 严重错误，可能需要停止整个系统或重要组件
			log.Printf("FATAL: %v", fatalErr)
			s.handleFatalError(fatalErr)
		}
	}
}

// updateFileStatus 更新文件状态
// 功能说明：
//
//	根据传输状态更新文件状态信息
//
// 参数：
//
//	fdtID      - 文件数据传输标识符
//	status     - 传输状态
//	erroeLevel - 错误级别
//
// 待实现：
//
//	当前为TODO占位符，需要实现具体的状态更新逻辑
func (s *ReceiverSystem) updateFileStatus(fdtID uint8, status uint8, erroeLevel uint8) {
	//TODO:
}

// handleError 处理一般错误
// 功能说明：
//
//	处理级别为Error的错误，通常影响单个文件传输
//
// 典型处理：
//  1. 记录错误日志
//  2. 更新文件状态为错误状态
//  3. 可能的恢复操作（如重试机制）
func (s *ReceiverSystem) handleError(err *errs.LeveledError) {
	// 错误处理：记录错误，可能影响单个文件
	// 例如：重试机制或报告给监控系统
	s.updateFileStatus(err.FdtID, 2, uint8(errs.LevelError))
}

// handleWarning 处理警告
// 功能说明：
//
//	处理级别为Warning的警告，通常是需要注意但不影响流程的情况
func (s *ReceiverSystem) handleWarning(err *errs.LeveledError) {
	s.updateFileStatus(err.FdtID, 2, uint8(errs.LevelWarning))
}

// handleFatalError 处理致命错误
// 功能说明：
//
//	处理级别为Fatal的错误，可能导致系统或组件停止
//
// 典型处理：
//  1. 记录致命错误日志
//  2. 可能需要停止相关服务
//  3. 发送警报通知
func (s *ReceiverSystem) handleFatalError(err *errs.LeveledError) {
	s.updateFileStatus(err.FdtID, 2, uint8(errs.LevelFatal))
}

// handleDebug 处理调试信息
// 功能说明：
//
//	处理级别为Debug的调试信息，通常用于开发调试
func (s *ReceiverSystem) handleDebug(err *errs.LeveledError) {
	s.updateFileStatus(err.FdtID, 2, uint8(errs.LevelDebug))
}

// reportError 报告错误
// 功能说明：
//
//	将错误分类并发送到对应的错误通道
//
// 参数：
//
//	ctx    - 上下文，包含传输任务信息
//	level  - 错误级别
//	err    - 原始错误
//	fdtID  - 关联的文件数据传输标识符
//
// 处理流程：
//  1. 创建分级错误对象
//  2. 根据错误级别发送到对应通道
//  3. 由handleErrors协程统一处理
func (s *ReceiverSystem) reportError(ctx context.Context, level uint8, err error, fdtID uint8) {
	Err := errs.InitError(ctx, level, err, fdtID)
	switch Err.Level {
	case errs.LevelDebug:
		s.errChans.DebugChan <- Err
		return
	case errs.LevelWarning:
		s.errChans.WarningChan <- Err
		return
	case errs.LevelError:
		s.errChans.ErrorChan <- Err
		return
	case errs.LevelFatal:
		s.errChans.FatalChan <- Err
		return
	}
}

// packetData 用于在读取协程和处理协程之间传递数据包
type packetData struct {
	data []byte
}

// orphanBuffer 缓存 Receiver 注册前到达的数据包
type orphanBuffer struct {
	mu     sync.Mutex
	pkts   [][]byte // 缓存的完整数据包（含LCT头部）
	max    int      // 最大缓存数
}

func newOrphanBuffer(maxSize int) *orphanBuffer {
	return &orphanBuffer{
		max: maxSize,
	}
}

func (ob *orphanBuffer) add(data []byte) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if len(ob.pkts) >= ob.max {
		return // 超过上限，丢弃
	}
	// 复制一份再缓存，避免外部引用导致数据竞争
	buf := make([]byte, len(data))
	copy(buf, data)
	ob.pkts = append(ob.pkts, buf)
}

func (ob *orphanBuffer) replay(ctx context.Context, recv *receiver.Receiver) int {
	ob.mu.Lock()
	pkts := ob.pkts
	ob.pkts = nil // 清空，不释放底层数组
	count := len(pkts)
	ob.mu.Unlock()

	for _, pkt := range pkts {
		recv.EnqueuePacket(ctx, pkt)
	}
	return count
}

func (ob *orphanBuffer) count() int {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return len(ob.pkts)
}

// registerReceiver 注册一个活跃的文件接收器，用于单端口数据包分发。
func (s *ReceiverSystem) registerReceiver(fdtID uint8, recv *receiver.Receiver) {
	s.activeReceiverMap.Store(fdtID, recv)

	// 回放缓存的 orphan 包
	if bufVal, ok := s.orphanBufs.Load(fdtID); ok {
		buf := bufVal.(*orphanBuffer)
		n := buf.replay(context.Background(), recv)
		if n > 0 {
			log.Printf("[MetaReceiver] Replayed %d buffered orphan packets for fdtID=%d", n, fdtID)
		}
		s.orphanBufs.Delete(fdtID)
	}

	log.Printf("[MetaReceiver] Receiver registered for fdtID=%d", fdtID)
}

// unregisterReceiver 注销文件接收器。
func (s *ReceiverSystem) unregisterReceiver(fdtID uint8) {
	s.activeReceiverMap.Delete(fdtID)
}

// ConfigureSecurity 配置接收端的国密 SM4 解密密钥与 SM2 验签公钥/模式。
func (s *ReceiverSystem) ConfigureSecurity(sm4Enabled bool, sm4KeyHex string, sm2PubHex string, verifyMode string) error {
	var cipher *flutecrypto.SymbolCipher
	var keyMask string
	if sm4KeyHex != "" {
		c, err := flutecrypto.NewSymbolCipherHex(sm4KeyHex)
		if err != nil {
			return fmt.Errorf("invalid SM4 key: %w", err)
		}
		cipher = c
		if len(sm4KeyHex) >= 8 {
			keyMask = sm4KeyHex[:4] + "****" + sm4KeyHex[len(sm4KeyHex)-4:]
		} else {
			keyMask = "****"
		}
	}

	var pub *ecdsa.PublicKey
	if sm2PubHex != "" {
		p, err := flutecrypto.ParseSM2PublicKeyHex(sm2PubHex)
		if err != nil {
			return fmt.Errorf("invalid SM2 public key: %w", err)
		}
		pub = p
	}

	if verifyMode == "" {
		verifyMode = "optional"
	}

	s.secMu.Lock()
	s.sm4Enabled = sm4Enabled
	if cipher != nil {
		s.sm4Cipher = cipher
		s.sm4KeyMask = keyMask
	} else if !sm4Enabled {
		s.sm4Cipher = nil
	}
	if pub != nil {
		s.sm2PubKey = pub
		s.sm2PubHex = sm2PubHex
	}
	s.sm2VerifyMode = verifyMode
	s.secMu.Unlock()
	return nil
}

// GetSecurityStatus 返回当前接收端的脱敏安全配置状态。
func (s *ReceiverSystem) GetSecurityStatus() (sm4Enabled bool, sm4KeyMask string, sm4KeySet bool, verifyMode string, sm2PubHex string) {
	s.secMu.RLock()
	defer s.secMu.RUnlock()
	return s.sm4Enabled, s.sm4KeyMask, s.sm4Cipher != nil, s.sm2VerifyMode, s.sm2PubHex
}

// SetAuditLogger 设置接收端链式审计日志记录器。
func (s *ReceiverSystem) SetAuditLogger(l *audit.Logger) {
	s.AuditLogger = l
}

// GetDiagnostics 返回活跃或已完成接收任务的逐块诊断信息。
func (s *ReceiverSystem) GetDiagnostics(fdtID *uint8) []FileDiagnostics {
	resultMap := make(map[uint8]FileDiagnostics)

	s.diagMu.RLock()
	for k, v := range s.diagHistory {
		if fdtID == nil || *fdtID == k {
			resultMap[k] = v
		}
	}
	s.diagMu.RUnlock()

	// 活跃接收器实时状态覆盖历史快照
	s.activeReceiverMap.Range(func(key, value interface{}) bool {
		id := key.(uint8)
		if fdtID != nil && *fdtID != id {
			return true
		}
		recv := value.(*receiver.Receiver)
		done, total, recov := recv.GetChunkSummary()
		expSM3, actSM3, sm3OK, sigVer, enc, prio := recv.GetVerificationResult()
		lastPkt := recv.GetLastPacketTime()
		lastStr := ""
		if !lastPkt.IsZero() {
			lastStr = lastPkt.Format(time.RFC3339Nano)
		}
		stats := recv.CollectStats("receiving")
		prof := recv.GetLiveProfile()
		resultMap[id] = FileDiagnostics{
			FdtID:           id,
			FileName:        stats.FileName,
			Status:          "transferring",
			ChunksDone:      done,
			ChunksTotal:     total,
			ChunksRecovered: recov,
			LastPacketTime:  lastStr,
			SigVerified:     sigVer,
			ExpectedSM3:     expSM3,
			ActualSM3:       actSM3,
			SM3Verified:     sm3OK,
			Encrypted:       enc,
			Priority:        prio,
			Stats:           stats,
			Profile:         prof,
			Chunks:          recv.GetChunkDiagnostics(),
		}
		return true
	})

	out := make([]FileDiagnostics, 0, len(resultMap))
	for _, v := range resultMap {
		out = append(out, v)
	}
	return out
}

// Shutdown 优雅关闭接收端系统及动态协程池。
func (s *ReceiverSystem) Shutdown() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.fileDataConn != nil && s.fileDataConn.Socket != nil {
		s.fileDataConn.Socket.Close()
	}
	s.wg.Wait()
	if s.dynPool != nil {
		s.dynPool.Close()
	}
	if s.AuditLogger != nil {
		_ = s.AuditLogger.Close()
	}
}

// dispatchFilePacket 根据 TOI 将文件数据包分发给对应的 Receiver。
// pool 非 nil 时表示 data 来自 RingBuffer 缓冲池，处理完后（或入队失败时）自动归还。
func (s *ReceiverSystem) dispatchFilePacket(ctx context.Context, toi uint32, data []byte, pool *ringbuf.ByteRingPool) {
	fdtID := uint8(toi)
	if recvVal, ok := s.activeReceiverMap.Load(fdtID); ok {
		recv := recvVal.(*receiver.Receiver)
		// 通过带缓冲的队列异步处理，避免 AddSymbol 或写入文件阻塞接收循环
		if err := recv.EnqueuePooledPacket(ctx, data, pool); err != nil {
			// 队列满时丢弃包（EnqueuePooledPacket 已归还 pool buffer）
			atomic.AddUint64(&s.droppedPackets, 1)
		}
	} else {
		// Receiver 尚未注册（可能 FDT 还在处理中）
		// 缓存到 orphan 缓冲区，注册后回放
		cnt := atomic.AddUint64(&s.orphanPackets, 1)
		bufVal, _ := s.orphanBufs.LoadOrStore(uint32(fdtID), newOrphanBuffer(s.orphanBufSize))
		buf := bufVal.(*orphanBuffer)
		buf.add(data)
		// orphan buffer 会拷贝数据，归还 pool buffer
		if pool != nil {
			pool.Put(data[:cap(data)])
		}
		if cnt <= 5 || cnt%1000 == 0 {
			log.Printf("[MetaReceiver] ORPHAN packet: TOI=%d (fdtID=%d), buffered=%d (orphan #%d)", toi, fdtID, buf.count(), cnt)
		}
	}
}

// StartMetaProgram 启动元数据接收生命周期（RFC 6726 统一端口架构）
// 在统一端口（BASE_FILE_PORT=3400）中，FDT XML（TOI=0）与文件数据（TOI>0）均由
// startFileDataListener 统一接收并按 TOI 路由，不再单独占用 3399 端口。
func (s *ReceiverSystem) StartMetaProgram() {
	log.Printf("[MetaReceiver] Unified port %d enabled (FDT XML TOI=0 and file data TOI>0 share port %d)",
		constant.BASE_FILE_PORT, constant.BASE_FILE_PORT)
}

func (s *ReceiverSystem) handleFDTPacket(fdtXML []byte) {
	fdt, err := meta.DeserializeFDT(fdtXML)
	if err != nil {
		log.Printf("[MetaReceiver] Failed to deserialize FDT XML: %v", err)
		return
	}

	// SM2 批次签名验签
	s.secMu.RLock()
	pubKey := s.sm2PubKey
	verifyMode := s.sm2VerifyMode
	s.secMu.RUnlock()

	sigStatus := "none"
	if verifyMode != "off" {
		if fdt.BatchSignature != "" {
			payload, payloadErr := fdt.CanonicalSigningPayload()
			sigBytes, hexErr := hex.DecodeString(fdt.BatchSignature)
			verifyKey := pubKey
			if verifyKey == nil && verifyMode == "optional" && fdt.SignerPublicKey != "" {
				verifyKey, _ = flutecrypto.ParseSM2PublicKeyHex(fdt.SignerPublicKey)
			}
			if payloadErr == nil && hexErr == nil && verifyKey != nil && flutecrypto.VerifyBatch(verifyKey, payload, sigBytes) {
				sigStatus = "verified"
			} else {
				sigStatus = "failed"
				log.Printf("[MetaReceiver] SM2 signature verification FAILED for FdtID=%d", fdt.FdtID)
			}
		} else if verifyMode == "strict" {
			sigStatus = "failed"
			log.Printf("[MetaReceiver] Missing SM2 signature in strict mode for FdtID=%d", fdt.FdtID)
		}
	}

	log.Printf("[MetaReceiver] Parsed FDT: FdtID=%d, Version=%d, Files=%d, SigStatus=%s",
		fdt.FdtID, fdt.Version, len(fdt.Files), sigStatus)

	for _, file := range fdt.Files {
		prio := file.Priority
		if prio == "" {
			prio = "medium"
		}
		mt := &meta.MetaPkt{
			File: &filedesc.FileDesc{
				FdtID:           uint8(fdt.FdtID),
				TOI:             file.TOI,
				Name:            file.ContentLocation,
				TransferLen:     file.TransferLength,
				ContentLength:   file.ContentLength,
				ContentType:     file.ContentType,
				ContentEncoding: file.ContentEncoding,
				Md5:             file.ContentMD5,
				SM3:             file.ContentSM3,
				Encrypted:       file.Encrypted,
				Priority:        prio,
				SigVerified:     sigStatus,
				FileETag:        file.FileETag,
			},
			Oti: oti.Oti{
				FECEncodingID:    fdt.FECOTIFECEncodingID,
				SymbolSize:       fdt.FECOTIEncodingSymbolLength,
				MaximumChunkSize: fdt.FECOTIMaxSourceBlockLength,
			},
			TotalFiles: uint16(len(fdt.Files)),
		}

		if file.FECOTIFECEncodingID != 0 {
			mt.Oti.FECEncodingID = file.FECOTIFECEncodingID
		}
		if file.FECOTIEncodingSymbolLength != 0 {
			mt.Oti.SymbolSize = file.FECOTIEncodingSymbolLength
		}
		if file.FECOTIMaxSourceBlockLength != 0 {
			mt.Oti.MaximumChunkSize = file.FECOTIMaxSourceBlockLength
		}

		log.Printf("[MetaReceiver] Processing file: %s (FdtID: %d, TOI: %d, SymbolSize: %d, ChunkSize: %d, Encrypted: %v, Priority: %s)",
			mt.File.Name, mt.File.FdtID, file.TOI, mt.Oti.SymbolSize, mt.Oti.MaximumChunkSize, mt.File.Encrypted, mt.File.Priority)

		select {
		case s.metaChan <- mt:
		default:
			go func(mtPkt *meta.MetaPkt) {
				select {
				case s.metaChan <- mtPkt:
				case <-s.ctx.Done():
				}
			}(mt)
		}
	}
}

// firstErr 返回 error 切片中的第一个非 nil 值
func firstErr(errs []error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// startFileDataListener 启动统一端口监听器（BASE_FILE_PORT=3400）
//
// 所有 FDT XML（TOI=0）与文件数据包（TOI>0）均通过此连接统一接收：
//   - TOI == 0: 交给 handleFDTPacket 解析并投递至 metaChan
//   - TOI > 0: 通过 dispatchFilePacket 分发给对应的 Receiver
// 使用固定大小预分配 RingBuffer（receiver.PacketPool）复用缓冲区，避免 sync.Pool 开销与 GC 压力。
func (s *ReceiverSystem) startFileDataListener() {
	defer s.metaCloseOnce.Do(func() { close(s.metaChan) })

	filePort := constant.BASE_FILE_PORT

	// 创建统一端口连接（BASE_FILE_PORT=3400），自动加入多播组
	fileConns, connErrs := s.recvPool.CreateFileConn(255, 1, filePort)
	for _, cerr := range connErrs {
		if cerr != nil {
			log.Printf("[UnifiedListener] failed to create connection on port %d: %v", filePort, cerr)
		}
	}
	if len(fileConns) == 0 {
		log.Printf("[UnifiedListener] FATAL: no connection created on port %d", filePort)
		s.reportError(s.ctx, uint8(errs.LevelFatal), fmt.Errorf("failed to bind unified port %d", filePort), 0)
		return
	}
	s.fileDataConn = fileConns[0]
	log.Printf("[UnifiedListener] listening for FDT (TOI=0) and file data (TOI>0) on unified port %d", filePort)

	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		// 从 RingBuffer 池获取缓冲区，避免每包分配
		buf := receiver.PacketPool.Get()

		bytesRecvd, err := s.fileDataConn.Socket.ReadFromUDP(buf)
		if err != nil {
			// 出错时归还缓冲区
			receiver.PacketPool.Put(buf)
			select {
			case <-s.ctx.Done():
				return
			default:
			}
			if opErr, ok := err.(*net.OpError); ok && opErr.Err.Error() == "use of closed network connection" {
				return
			}
			continue
		}
		if bytesRecvd == 0 {
			receiver.PacketPool.Put(buf)
			continue
		}

		if bytesRecvd < meta.LCTHeaderLength {
			receiver.PacketPool.Put(buf)
			continue
		}

		var lctHeader meta.LCTHeader
		if err := lctHeader.Decode(buf[:meta.LCTHeaderLength]); err != nil {
			atomic.AddUint64(&s.lctDecodeErrors, 1)
			receiver.PacketPool.Put(buf)
			continue
		}

		if lctHeader.TOI == meta.TOIFDT {
			// TOI=0: FDT XML，直接在统一端口处理后归还缓冲区
			atomic.AddUint64(&s.fdtPackets, 1)
			fdtCopy := make([]byte, bytesRecvd-meta.LCTHeaderLength)
			copy(fdtCopy, buf[meta.LCTHeaderLength:bytesRecvd])
			receiver.PacketPool.Put(buf)
			s.handleFDTPacket(fdtCopy)
			continue
		}

		// TOI>0: 文件数据包
		atomic.AddUint64(&s.fileDataPackets, 1)

		// 直接传递 RingBuffer 切片，无需 copy
		// dispatchFilePacket → EnqueuePooledPacket → worker 处理完后自动归还
		s.dispatchFilePacket(s.ctx, lctHeader.TOI, buf[:bytesRecvd], receiver.PacketPool)
	}
}

func (s *ReceiverSystem) StartFileProgram() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[FileDataListener] PANIC in StartFileProgram: %v", r)
		}
	}()
	log.Printf("Using %d receiverWorkers", constant.ReceiverWorkers)
	for i := 0; i < constant.ReceiverWorkers; i++ {
		s.wg.Add(1)
		go s.receiverWorker(i)
	}

	// 启动共享的文件数据监听器（端口 3400），所有文件数据包通过此连接接收并分发
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.startFileDataListener()
	}()
}

// receiverWorker 循环读取元数据包并派发接收任务。
//
// # 参数
//
//   - `id`: 工作协程 ID
//
// # 处理流程
//
//  1. 监听系统上下文
//  2. 从 `metaChan` 读取 `MetaPkt`
//  3. 调用 `processMeta` 启动接收
//
// # 退出条件
//
//	上下文取消或 `metaChan` 关闭
func (s *ReceiverSystem) receiverWorker(id int) {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case metaPkt, ok := <-s.metaChan:
			if !ok {
				return
			}
			s.processMeta(s.ctx, metaPkt)
		}
	}
}

// processMeta 验证元数据后创建接收任务。
//
// # 步骤
//
//  1. 使用 `targets` 去重
//  2. 将任务送入 `workerPool`，保证并发限制
//  3. 在独立协程中调用 `runReceiver`
//
// # 参数
//
//   - `mainCtx`: 主上下文
//   - `metaPkt`: 待处理的元数据包
func (s *ReceiverSystem) processMeta(mainCtx context.Context, metaPkt *meta.MetaPkt) {
	// 基于FdtID去重
	if _, loaded := s.targets.LoadOrStore(metaPkt.File.FdtID, true); loaded {
		return
	}

	// Invoke optional meta-received callback (once per unique FdtID).
	if s.OnMetaReceivedEx != nil {
		s.OnMetaReceivedEx(metaPkt, fecTypeName(metaPkt.Oti.FECEncodingID))
	} else if s.OnMetaReceived != nil {
		s.OnMetaReceived(
			metaPkt.File.FdtID,
			metaPkt.File.Name,
			int64(metaPkt.File.TransferLen),
			fecTypeName(metaPkt.Oti.FECEncodingID),
			metaPkt.File.Md5,
		)
	}

	// 通过 agilePool 动态协程池调度接收任务
	s.wg.Add(1)
	task := metaPkt
	if err := s.dynPool.SubmitCtx(mainCtx, func() error {
		defer s.wg.Done()
		defer s.targets.Delete(task.File.FdtID) // 传输完成后释放 FDT ID 槽位

		atomic.AddInt32(&s.activeReceivers, 1)
		defer atomic.AddInt32(&s.activeReceivers, -1)

		log.Printf("[processMeta] goroutine started via agilePool for fdtID=%d", task.File.FdtID)
		s.runReceiver(mainCtx, task)
		log.Printf("[processMeta] goroutine finished for fdtID=%d", task.File.FdtID)
		return nil
	}); err != nil {
		s.wg.Done()
		s.targets.Delete(task.File.FdtID)
		log.Printf("[processMeta] agilePool submit failed for fdtID=%d: %v", task.File.FdtID, err)
	}
}

// fecTypeName maps a FECEncodingID to a human-readable string.
func fecTypeName(id uint8) string {
	switch id {
	case 0:
		return "NoCode"
	case 1:
		return "RaptorQ"
	default:
		return "Unknown"
	}
}

// SetSaveDir atomically updates the directory where received files are saved.
// Returns an error if the path does not exist or is not a directory.
// Ensure a trailing slash is added to the directory path.
func (s *ReceiverSystem) SetSaveDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("directory not accessible: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}

	// Ensure dir ends with a slash
	if dir != "" && dir[len(dir)-1] != '/' {
		dir += "/"
	}

	s.saveDirMu.Lock()
	s.SaveDir = dir
	s.saveDirMu.Unlock()
	return nil
}

// runReceiver 执行单个文件的接收生命周期。
//
// # 描述
//
//	为当前 `MetaPkt` 构建上下文、创建连接、初始化 `Receiver`，并在完成时上报状态。
//
// # 核心步骤
//
//  1. 使用 `fdtID` 和 `fileSize` 构建上下文
//  2. 启用报告通道桥接 `receiver.Report`
//  3. 启动文件接收器 `Receiver.Start`
//
// # 错误与资源
//
//	错误通过 `reportError` 上报；所有通道与连接都会在返回前关闭
func (s *ReceiverSystem) runReceiver(mainCtx context.Context, task *meta.MetaPkt) {
	fdtID := task.File.FdtID
	ctx := context.WithValue(mainCtx, fdtIDKey, fdtID)
	if task.File.TransferLen > 0 {
		ctx = context.WithValue(ctx, fileSizeKey, task.File.TransferLen)
	}

	// 创建桥接通道，将 receiver.Report 转换为 system.FileReport
	recvReportChan := make(chan receiver.Report, 100)
	ctx = receiver.WithReportChan(ctx, recvReportChan)

	// 启动协程转发接收报告
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for r := range recvReportChan {
			// 非阻塞发送，防止 FileReporter.ReportChan 满时级联阻塞
			select {
			case s.FileReporter.ReportChan <- FileReport{
				FdtID:         r.FdtID,
				TotalBytes:    uint64(r.Total),
				ReceivedBytes: uint64(r.Received),
				Status:        r.Status,
				TotalFiles:    task.TotalFiles,
			}:
			default:
				// 通道满时丢弃
			}
			if r.Status == 1 {
				return
			}
		}
	}()

	log.Printf("[runReceiver] fdtID=%d, file=%s (dedicated file port)",
		fdtID, task.File.Name)

	// 初始化接收器
	s.saveDirMu.RLock()
	saveDir := s.SaveDir
	s.saveDirMu.RUnlock()
	recv, err := receiver.InitReceiver(task, saveDir, s.enableMd5)
	if err != nil {
		log.Printf("[runReceiver] fdtID=%d: InitReceiver failed: %v", fdtID, err)
		s.reportError(ctx, uint8(errs.LevelError), err, fdtID)
		close(recvReportChan)
		return
	}

	// 绑定国密逐符号解密器与安全元数据
	s.secMu.RLock()
	cipher := s.sm4Cipher
	s.secMu.RUnlock()
	if task.File.Encrypted && cipher != nil {
		recv.SetSymbolCipher(cipher)
	} else if task.File.Encrypted && cipher == nil {
		log.Printf("[runReceiver] WARNING: fdtID=%d is SM4 encrypted but no SM4 key configured on receiver", fdtID)
	}
	recv.SetSecurityMeta(task.File.SM3, task.File.SigVerified, task.File.Priority, task.File.Encrypted)

	recv.ShowBasicInfo()

	// 注册到单端口分发器
	s.registerReceiver(fdtID, recv)
	defer s.unregisterReceiver(fdtID)

	// 设置完成回调，记录诊断快照、写入链式审计日志并关闭报告通道
	recv.OnComplete = func() {
		actualBytes := recv.GetBytesWritten()
		if actualBytes <= 0 {
			actualBytes = int64(task.File.TransferLen)
		}
		// 超时或 SM3 校验失败时标记状态
		status := uint8(1) // Completed
		statusStr := "completed"
		expSM3, actSM3, sm3OK, sigVer, enc, prio := recv.GetVerificationResult()
		if recv.IsTimedOut() {
			status = 2 // Failed
			statusStr = "timeout"
			log.Printf("fdtID(%d): transfer timed out, reporting as failed (%d/%d bytes)\n", fdtID, actualBytes, task.File.TransferLen)
		} else if expSM3 != "" && !sm3OK {
			status = 2 // Failed
			statusStr = "integrity_failed"
			log.Printf("fdtID(%d): SM3 verification FAILED (expected=%s, actual=%s)\n", fdtID, expSM3, actSM3)
		}

		done, total, recov := recv.GetChunkSummary()
		lastPkt := recv.GetLastPacketTime()
		lastPktStr := ""
		if !lastPkt.IsZero() {
			lastPktStr = lastPkt.Format(time.RFC3339Nano)
		}
		prof := recv.FinishProfile()
		stats := recv.CollectStats(statusStr)
		chunkDiags := recv.GetChunkDiagnostics()

		diag := FileDiagnostics{
			FdtID:           fdtID,
			FileName:        task.File.Name,
			Status:          statusStr,
			ChunksDone:      done,
			ChunksTotal:     total,
			ChunksRecovered: recov,
			LastPacketTime:  lastPktStr,
			SigVerified:     sigVer,
			ExpectedSM3:     expSM3,
			ActualSM3:       actSM3,
			SM3Verified:     sm3OK,
			Encrypted:       enc,
			Priority:        prio,
			Stats:           stats,
			Profile:         prof,
			Chunks:          chunkDiags,
		}
		s.diagMu.Lock()
		s.diagHistory[fdtID] = diag
		s.diagMu.Unlock()

		if s.AuditLogger != nil {
			detail := fmt.Sprintf("fec=%s throughput=%.2fMbps sm3Match=%v sig=%s pktP99=%dns gc=%d pauseP99=%dns maxPause=%dns peakG=%d allocObjs=%d",
				stats.FECType, stats.ThroughputMbps, sm3OK, sigVer,
				prof.PacketLatency.P99Ns, stats.GCCount, prof.Runtime.PauseP99Ns, stats.MaxPauseNs,
				prof.Runtime.PeakGoroutines, prof.Runtime.AllocObjects)
			_, _ = s.AuditLogger.Log(audit.AuditEntry{
				Role:            "receiver",
				EventType:       "receive_" + statusStr,
				FdtID:           fdtID,
				TOI:             task.File.TOI,
				FileName:        task.File.Name,
				FileSize:        task.File.TransferLen,
				SM3:             actSM3,
				Encrypted:       enc,
				SigVerified:     sigVer,
				Priority:        prio,
				ChunksTotal:     total,
				ChunksDone:      done,
				ChunksRecovered: recov,
				LastPacketTime:  lastPktStr,
				ChunkDetails:    chunkDiags,
				Detail:          detail,
			})
		}

		if s.OnFileCompleted != nil {
			s.OnFileCompleted(diag)
		}

		// 非阻塞发送完成报告（防止阻塞导致 close(recvReportChan) 不执行）
		select {
		case s.FileReporter.ReportChan <- FileReport{
			FdtID:         fdtID,
			Status:        status,
			TotalFiles:    task.TotalFiles,
			TotalBytes:    task.File.TransferLen,
			ReceivedBytes: uint64(actualBytes),
		}:
		default:
			log.Printf("WARNING: report channel full, completion for fdtId=%d dropped\n", fdtID)
		}
		close(recvReportChan)
	}

	// 启动接收器（使用共享文件数据端口 BASE_FILE_PORT=3400）
	// 文件数据包由 startFileDataListener 统一接收并通过 dispatchFilePacket 分发，
	// 每个 Receiver 以被动模式运行，不持有独立 socket。
	if err := recv.RunPassive(ctx); err != nil {
		s.reportError(ctx, uint8(errs.LevelError), err, fdtID)
		// 确保错误时通道被关闭
		select {
		case <-recvReportChan:
		default:
			close(recvReportChan)
		}
	}
}

// (end of runReceiver)
