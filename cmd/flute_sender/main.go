package main

import (
	"FluteGo/constant"
	"FluteGo/pkg/apiserver"
	"FluteGo/pkg/audit"
	"FluteGo/pkg/config"
	flutecrypto "FluteGo/pkg/crypto"
	"FluteGo/pkg/encoder"
	"FluteGo/pkg/meta"
	"FluteGo/pkg/oti"
	"FluteGo/pkg/pool"
	"FluteGo/pkg/redundancy"
	"FluteGo/pkg/scheduler"
	sender "FluteGo/pkg/sender"
	"FluteGo/pkg/sock"
	"FluteGo/pkg/web"
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/emmansun/gmsm/sm2"
	"golang.org/x/time/rate"
)

var (
	globalPool *pool.ConnPool
	poolMu     sync.Mutex
	poolDestIP string
)

var (
	currentDestIP   string
	currentDestIPMu sync.RWMutex
)

// nextFdtID and nextPort are global atomic counters shared across API sends.
var nextFdtID atomic.Uint32
var nextPort  atomic.Int32

type senderSecurityState struct {
	mu          sync.RWMutex
	sm4Enabled  bool
	sm4KeyHex   string
	sm2Sign     bool
	sm2Priv     *sm2.PrivateKey
	sm2PubHex   string
}

func (st *senderSecurityState) get() (sm4Enabled bool, sm4KeyHex string, sm2Sign bool, priv *sm2.PrivateKey, pubHex string) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.sm4Enabled, st.sm4KeyHex, st.sm2Sign, st.sm2Priv, st.sm2PubHex
}

func (st *senderSecurityState) toAPI() apiserver.SecurityConfig {
	st.mu.RLock()
	defer st.mu.RUnlock()
	mask := ""
	if len(st.sm4KeyHex) >= 8 {
		mask = st.sm4KeyHex[:4] + "****" + st.sm4KeyHex[len(st.sm4KeyHex)-4:]
	} else if st.sm4KeyHex != "" {
		mask = "****"
	}
	return apiserver.SecurityConfig{
		SM4Enabled:     st.sm4Enabled,
		SM4KeyMask:     mask,
		SM4KeySet:      st.sm4KeyHex != "",
		SM2SignEnabled: st.sm2Sign,
		SM2VerifyMode:  "optional",
		SM2PublicKey:   st.sm2PubHex,
	}
}

func parsePriority(p string) scheduler.Priority {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "high":
		return scheduler.PriorityHigh
	case "low":
		return scheduler.PriorityLow
	default:
		return scheduler.PriorityMedium
	}
}

func normalizePriority(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "high":
		return "high"
	case "low":
		return "low"
	default:
		return "medium"
	}
}

func signFDTWithSM2(fdt *meta.FDTInstance, priv *sm2.PrivateKey, pubHex string) error {
	if priv == nil || fdt == nil {
		return nil
	}
	fdt.SignerPublicKey = pubHex
	payload, err := fdt.CanonicalSigningPayload()
	if err != nil {
		return err
	}
	sig, err := flutecrypto.SignBatch(priv, payload)
	if err != nil {
		return err
	}
	fdt.BatchSignature = hex.EncodeToString(sig)
	return nil
}

func ensurePool(destIP string) error {
	poolMu.Lock()
	defer poolMu.Unlock()
	if globalPool != nil && poolDestIP == destIP {
		return nil
	}
	if globalPool != nil {
		globalPool.CloseAllConns()
	}
	// 如果目标是多播地址，使用多播模式初始化（设置 TTL 和出口接口）
	if net.ParseIP(destIP).IsMulticast() {
		pool.InitConnPoolWithMulticast(destIP, 0, destIP)
	} else {
		pool.InitConnPool(destIP, 0)
	}
	p := pool.GetConnPool()
	if p == nil {
		return fmt.Errorf("pool init failed")
	}
	globalPool = p
	poolDestIP = destIP
	return nil
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start() //nolint:errcheck
}

func main() {
	// --- CLI mode flags ---
	cliMode := flag.Bool("cli", false, "Run in CLI mode (no JSON config, no API server)")
	destIPFlag := flag.String("dest-ip", "", "Destination IP address (required in CLI mode)")
	filePathFlag := flag.String("file", "", "File to send (required in CLI mode)")
	fecTypeFlag := flag.String("fec", "RaptorQ", "FEC type: NoCode, RaptorQ")
	fdtIDFlag := flag.Int("fdt-id", 1, "File transfer ID (1-255, change per test to reuse receiver)")
	maxPacketSizeFlag := flag.Int("max-packet-size", 1408, "Maximum UDP packet size")
	baseFilePortFlag := flag.Int("base-file-port", 3400, "Base unified file & FDT transfer port")
	_ = flag.Int("meta-port", 3399, "Meta port (deprecated, unified on base-file-port 3400)")
	numPortsFlag := flag.Int("num-ports", 1, "Number of transfer ports")
	sendFileDirFlag := flag.String("send-file-dir", "cmd/send_files/", "Directory for sent files")
	sendRedundancyRatioFlag := flag.Float64("send-redundancy-ratio", 1.15, "Redundancy ratio")
	rateLimitMbpsFlag := flag.Int("rate-limit-mbps", 500, "Rate limit in Mbps")
	percentageFlag := flag.Int("percentage", 100, "Send percentage of total data (1-100, for loss recovery testing)")
	startSendWaitFlag := flag.Int("start-send-wait", 1, "Seconds to wait before sending")
	csvFlag := flag.Bool("csv", false, "Save transfer results to CSV file alongside the sent file")
	mcastIfaceFlag := flag.String("mcast-iface", "", "Multicast outgoing interface IP (e.g. 192.168.0.5, required for cross-device multicast)")
	encryptFlag := flag.Bool("encrypt", false, "Enable per-symbol SM4-CTR encryption")
	sm4KeyFlag := flag.String("sm4-key", "", "SM4 128-bit key in 32-char hex")
	sm2PrivFlag := flag.String("sm2-priv", "", "SM2 private key in 64-char hex for FDT batch signing")
	sm2SignFlag := flag.Bool("sm2-sign", false, "Enable SM2 batch signature on FDT (auto-generates ephemeral key if --sm2-priv omitted)")
	priorityFlag := flag.String("priority", "medium", "Transfer priority: high, medium, low")
	auditLogFlag := flag.String("audit-log", "logs/sender_audit.jsonl", "Path to hash-chained sender audit log")
	noBrowserFlag := flag.Bool("no-browser", false, "Do not auto-open browser in server mode")
	gcStatsFlag := flag.Bool("gc-stats", false, "Print detailed GC, memory, RingBuffer, and agilePool stats")
	flag.Parse()

	if *cliMode {
		// CLI 模式：默认使用多播地址发送
		targetDestIP := *destIPFlag
		if targetDestIP == "" {
			targetDestIP = constant.MulticastAddr
			log.Printf("[CLI] No --dest-ip specified, using multicast: %s", targetDestIP)
		}
		// 设置多播出口接口（跨设备必须指定，否则可能选错网卡）
		if *mcastIfaceFlag != "" {
			pool.SetMulticastIfaceIP(*mcastIfaceFlag)
			log.Printf("[CLI] Multicast interface set to %s", *mcastIfaceFlag)
		}
		runCLISender(targetDestIP, *filePathFlag, *fecTypeFlag, uint8(*fdtIDFlag),
			*maxPacketSizeFlag, *baseFilePortFlag, *numPortsFlag,
			*sendFileDirFlag, *sendRedundancyRatioFlag, *rateLimitMbpsFlag, *percentageFlag, *startSendWaitFlag,
			*csvFlag, *encryptFlag, *sm4KeyFlag, *sm2SignFlag, *sm2PrivFlag, *priorityFlag, *auditLogFlag, *gcStatsFlag)
		return
	}

	cfg, err := config.Load("config_sender.json")
	if err != nil {
		log.Printf("[config] load error: %v, using defaults", err)
		cfg = config.Default()
	}

	// 设置多播出口接口（跨设备多播必须指定，从配置文件读取）
	if cfg.Network.MulticastIfaceIP != "" {
		pool.SetMulticastIfaceIP(cfg.Network.MulticastIfaceIP)
		log.Printf("[config] Multicast interface set to %s", cfg.Network.MulticastIfaceIP)
	}

	// Signal context for graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Initialize currentDestIP from config.
	currentDestIPMu.Lock()
	currentDestIP = cfg.DestIP
	currentDestIPMu.Unlock()

	// Global rate limiter.
	limiter, _ := sender.CreateRateLimiter(float64(cfg.Sender.RateLimitMbps), 1500)

	// Initialize atomic counters.
	nextFdtID.Store(0)
	nextPort.Store(int32(cfg.Network.BaseFilePort))

	// 初始化发送端安全配置（支持命令行或环境变量，SM2 未配置时自动生成会话签名密钥）
	secState := &senderSecurityState{
		sm4Enabled: *encryptFlag,
		sm4KeyHex:  strings.TrimSpace(*sm4KeyFlag),
		sm2Sign:    *sm2SignFlag || *sm2PrivFlag != "",
	}
	if *sm2PrivFlag != "" {
		priv, parseErr := flutecrypto.ParseSM2PrivateKeyHex(*sm2PrivFlag)
		if parseErr != nil {
			log.Fatalf("[security] invalid --sm2-priv: %v", parseErr)
		}
		secState.sm2Priv = priv
		secState.sm2PubHex, _ = flutecrypto.MarshalSM2PublicKeyHex(&priv.PublicKey)
	} else {
		// 默认生成一个会话级 SM2 签名密钥对，便于开箱即用签名与验签
		priv, genErr := flutecrypto.GenerateSM2KeyPair()
		if genErr == nil {
			secState.sm2Priv = priv
			secState.sm2PubHex, _ = flutecrypto.MarshalSM2PublicKeyHex(&priv.PublicKey)
			secState.sm2Sign = true
		}
	}

	// 初始化链式审计日志
	auditLogger, auditErr := audit.NewLogger(*auditLogFlag)
	if auditErr != nil {
		log.Printf("[audit] warning: cannot open sender audit log %s: %v", *auditLogFlag, auditErr)
	} else {
		defer auditLogger.Close()
	}

	// 初始化基于 agilePool/v2 的三级优先级调度器（高/中/低，同级严格 FIFO）
	prioritySched := scheduler.NewPriorityScheduler(scheduler.Config{
		MaxInFlight: 1,
		PoolOptions: scheduler.PoolOptions{
			MaxWorkers:        4,
			TaskQueueSize:     64,
			WarmIdleWorkers:   -1,
			UseBacklogScaling: true,
			CleanPeriod:       300 * time.Millisecond,
		},
	})
	defer func() {
		prioritySched.Close()
		prioritySched.Wait()
	}()

	// 初始化 FDT 增量更新管理器（通过统一端口 3400 发布）
	fdtMgr := sender.NewFDTManager(30*time.Second, sender.PublishModeObjectsBeingTransferred, func(fdt *meta.FDTInstance) error {
		currentDestIPMu.RLock()
		destIP := currentDestIP
		currentDestIPMu.RUnlock()
		if err := ensurePool(destIP); err != nil {
			return err
		}
		poolMu.Lock()
		p := globalPool
		poolMu.Unlock()
		if p == nil {
			return fmt.Errorf("pool not initialized")
		}
		fdtXML, err := fdt.SerializeFDT()
		if err != nil {
			return err
		}
		lctHdr := meta.NewLCTHeader(meta.TOIFDT, 0, 0)
		lctBytes, err := lctHdr.Encode()
		if err != nil {
			return err
		}
		pkt := make([]byte, len(lctBytes)+len(fdtXML))
		copy(pkt[:len(lctBytes)], lctBytes)
		copy(pkt[len(lctBytes):], fdtXML)

		conns, _ := p.CreateFileConn(uint8(fdt.FdtID), 1, cfg.Network.BaseFilePort)
		if len(conns) == 0 {
			return fmt.Errorf("no unified port conn for FDT publish")
		}
		destAddr := &net.UDPAddr{IP: net.ParseIP(p.DestIP), Port: cfg.Network.BaseFilePort}
		_, err = conns[0].Socket.WriteToUDP(pkt, destAddr)
		return err
	})
	fdtMgr.SetSigner(func(fdt *meta.FDTInstance) error {
		_, _, sm2Sign, priv, pubHex := secState.get()
		if !sm2Sign || priv == nil {
			return nil
		}
		return signFDTWithSM2(fdt, priv, pubHex)
	})
	fdtMgr.Start()
	defer fdtMgr.Stop()

	// Set up API server.
	srv := apiserver.New(cfg.Server.Port, "sender").
		WithDestIP(cfg.DestIP).
		WithFilePort(cfg.Network.BaseFilePort).
		WithSendRedundancyRatio(cfg.Sender.SendRedundancyRatio)

	// Register setDestFn — lets the frontend update the destination IP at runtime.
	srv.SetDestFunc(func(ip string) error {
		currentDestIPMu.Lock()
		currentDestIP = ip
		currentDestIPMu.Unlock()
		srv.WithDestIP(ip)
		return nil
	})

	// Register redundancy calculator hook using pkg/redundancy.
	srv.SetRedundancyCalcFunc(func(req apiserver.RedundancyCalcRequest) (apiserver.RedundancyCalcResponse, error) {
		symSz := req.SymbolSize
		if symSz <= 0 {
			symSz = 1024
		}
		chunkSyms := req.ChunkSymbols
		if chunkSyms <= 0 {
			chunkSyms = constant.DefaultChunkSize
		}
		res, err := redundancy.CalculateOptimalRedundancy(redundancy.CalcRequest{
			FileSize:         uint64(req.FileSize),
			SymbolSize:       uint32(symSz),
			ChunkSymbols:     uint32(chunkSyms),
			LossRate:         req.LossRate,
			TargetFailProb:   req.TargetFailProb,
			ActualTotalRatio: req.ActualRatio,
		})
		if err != nil {
			return apiserver.RedundancyCalcResponse{}, err
		}
		return apiserver.RedundancyCalcResponse{
			RecommendedRatio: res.MinTotalRatio,
			RecommendedPct:   res.MinRedundancyRatio * 100,
			SourceSymbols:    int(res.SourceSymbolsPerBlock),
			MinSymbols:       int(res.TotalSymbolsPerBlock),
			RepairSymbols:    int(res.TotalSymbolsPerBlock) - int(res.SourceSymbolsPerBlock),
			AchievedFailProb: res.FileFailProb,
			ActualRatio:      res.ActualTotalRatio,
			WasteRatio:       res.BandwidthWasteRatio,
			WastePct:         res.BandwidthWastePercent,
			UnderProvisioned: res.RedundancyInsufficient,
		}, nil
	})

	// Register security config hook.
	srv.SetSecurityConfigFunc(
		func() (apiserver.SecurityConfig, error) {
			return secState.toAPI(), nil
		},
		func(upd apiserver.SecurityConfigUpdate) (apiserver.SecurityConfig, error) {
			secState.mu.Lock()
			if upd.SM4Enabled != nil {
				secState.sm4Enabled = *upd.SM4Enabled
			}
			if upd.SM4KeyHex != nil && strings.TrimSpace(*upd.SM4KeyHex) != "" {
				if _, err := flutecrypto.ParseSM4KeyHex(*upd.SM4KeyHex); err != nil {
					secState.mu.Unlock()
					return apiserver.SecurityConfig{}, err
				}
				secState.sm4KeyHex = strings.TrimSpace(*upd.SM4KeyHex)
			}
			if upd.SM2SignEnabled != nil {
				secState.sm2Sign = *upd.SM2SignEnabled
			}
			secState.mu.Unlock()
			return secState.toAPI(), nil
		},
	)

	// Register audit logs hook.
	srv.SetAuditLogsFunc(func() (apiserver.AuditLogsResponse, error) {
		entries, err := audit.ReadEntries(*auditLogFlag, 200)
		if err != nil {
			if os.IsNotExist(err) {
				return apiserver.AuditLogsResponse{ChainValid: true, TamperedIndex: -1}, nil
			}
			return apiserver.AuditLogsResponse{}, err
		}
		vRes, vErr := audit.VerifyLog(*auditLogFlag)
		chainValid := vErr == nil && (vRes == nil || vRes.Valid)
		tamperedIdx := -1
		if vRes != nil && !vRes.Valid && len(vRes.Errors) > 0 {
			tamperedIdx = vRes.Errors[0].Line - 1
		}
		apiEntries := make([]apiserver.AuditEntry, 0, len(entries))
		for i, e := range entries {
			apiEntries = append(apiEntries, apiserver.AuditEntry{
				Index:     i + 1,
				Timestamp: e.Timestamp,
				Event:     e.EventType,
				FdtID:     e.FdtID,
				FileName:  e.FileName,
				Detail:    e.Detail,
				PrevHash:  e.PrevHash,
				Hash:      e.EntryHash,
			})
		}
		return apiserver.AuditLogsResponse{
			ChainValid:    chainValid,
			TotalEntries:  len(apiEntries),
			TamperedIndex: tamperedIdx,
			Entries:       apiEntries,
		}, nil
	})

	// Shared send handler supporting priority, SM4 encryption, and SM2 signing.
	handleSendReq := func(req apiserver.SendRequest) (uint8, error) {
		currentDestIPMu.RLock()
		destIP := currentDestIP
		currentDestIPMu.RUnlock()

		if err := ensurePool(destIP); err != nil {
			return 0, fmt.Errorf("pool: %w", err)
		}

		poolMu.Lock()
		p := globalPool
		poolMu.Unlock()

		fid := uint8(nextFdtID.Add(1))
		if fid == 0 {
			fid = uint8(nextFdtID.Add(1))
		}
		savePath := filepath.Join(os.TempDir(), fmt.Sprintf("flutego_send_%d_%s", fid, filepath.Base(req.FileName)))
		f, err := os.Create(savePath)
		if err != nil {
			return 0, fmt.Errorf("cannot create file: %w", err)
		}
		if _, err := io.Copy(f, req.Data); err != nil {
			f.Close()
			os.Remove(savePath)
			return 0, fmt.Errorf("write error: %w", err)
		}
		f.Close()

		f, err = os.Open(savePath)
		if err != nil {
			os.Remove(savePath)
			return 0, fmt.Errorf("cannot open saved file: %w", err)
		}

		portBase := cfg.Network.BaseFilePort
		if portBase <= 0 {
			portBase = constant.BASE_FILE_PORT
		}
		numPorts := uint8(constant.NUM_PORTS)
		o := fecTypeToOti(req.FECType)

		conns, connErrs := p.CreateFileConn(fid, numPorts, portBase)
		for _, cErr := range connErrs {
			if cErr != nil {
				log.Printf("[sendFn] conn error for fdtID %d: %v", fid, cErr)
			}
		}
		if len(conns) == 0 {
			f.Close()
			os.Remove(savePath)
			return 0, fmt.Errorf("no connections available for fdtID %d", fid)
		}

		metaPkt, err := meta.InitMetaPkt(f, o, portBase, uint16(numPorts), fid)
		if err != nil {
			f.Close()
			os.Remove(savePath)
			p.CloseFileConn(fid)
			return 0, fmt.Errorf("meta init error: %w", err)
		}

		prioStr := normalizePriority(req.Priority)
		sm4Enabled, cfgKeyHex, sm2Sign, sm2Priv, sm2PubHex := secState.get()
		useEncrypt := req.Encrypt || sm4Enabled
		keyHex := strings.TrimSpace(req.SM4KeyHex)
		if keyHex == "" {
			keyHex = cfgKeyHex
		}
		var cipher *flutecrypto.SymbolCipher
		if useEncrypt {
			if keyHex == "" {
				f.Close()
				os.Remove(savePath)
				p.CloseFileConn(fid)
				return 0, fmt.Errorf("SM4 encryption enabled but no SM4 key configured")
			}
			cipher, err = flutecrypto.NewSymbolCipherHex(keyHex)
			if err != nil {
				f.Close()
				os.Remove(savePath)
				p.CloseFileConn(fid)
				return 0, fmt.Errorf("invalid SM4 key: %w", err)
			}
		}

		metaPkt.File.TOI = uint32(fid)
		metaPkt.File.Priority = prioStr
		metaPkt.File.Encrypted = useEncrypt

		sigStatus := "none"
		if sm2Sign && sm2Priv != nil {
			sigStatus = "verified"
		}
		srv.State().RegisterFileEx(apiserver.TransferRecord{
			FdtID:       fid,
			Role:        "sender",
			FileName:    metaPkt.File.Name,
			FileSize:    int64(metaPkt.File.TransferLen),
			FECType:     senderFECTypeName(metaPkt.Oti.FECEncodingID),
			MD5:         metaPkt.File.Md5,
			SM3:         metaPkt.File.SM3,
			Status:      "pending",
			Priority:    prioStr,
			Encrypted:   useEncrypt,
			SigVerified: sigStatus,
		})

		// 通过 FDTManager 注册增量更新条目
		fdtMgr.SetOTI(o.FECEncodingID, o.SymbolSize, o.MaximumChunkSize)
		fdtMgr.AddFile(meta.FDTFile{
			ContentLocation: metaPkt.File.Name,
			TOI:             uint32(fid),
			TransferLength:  metaPkt.File.TransferLen,
			ContentLength:   metaPkt.File.ContentLength,
			ContentType:     metaPkt.File.ContentType,
			ContentEncoding: metaPkt.File.ContentEncoding,
			ContentMD5:      metaPkt.File.Md5,
			ContentSM3:      metaPkt.File.SM3,
			Encrypted:       useEncrypt,
			Priority:        prioStr,
			FileETag:        metaPkt.File.FileETag,
		})

		var signPriv *sm2.PrivateKey
		if sm2Sign {
			signPriv = sm2Priv
		}

		if subErr := prioritySched.Submit(parsePriority(prioStr), func() error {
			defer p.CloseFileConn(fid)
			defer f.Close()
			defer os.Remove(savePath)

			sendErr := sendFileWithSecurity(p, metaPkt, limiter, nil, nil, 1, srv, req.RedundancyRatio, *csvFlag, cipher, signPriv, sm2PubHex, auditLogger)
			if sendErr != nil {
				log.Printf("[sendFn] SendFile error fdtID %d: %v", fid, sendErr)
				srv.State().UpdateRecord(fid, func(r *apiserver.TransferRecord) {
					r.Status = "failed"
				})
			}
			return sendErr
		}); subErr != nil {
			f.Close()
			os.Remove(savePath)
			p.CloseFileConn(fid)
			return 0, fmt.Errorf("priority scheduler submit failed: %w", subErr)
		}

		return fid, nil
	}

	srv.SetSendExFunc(handleSendReq)
	srv.SetSendFunc(func(fileName string, data io.Reader, fecType string, redundancyRatio float64) (uint8, error) {
		return handleSendReq(apiserver.SendRequest{
			FileName:        fileName,
			Data:            data,
			FECType:         fecType,
			RedundancyRatio: redundancyRatio,
			Priority:        "medium",
		})
	})
	srv.WithUploadDir(cfg.Sender.SendFileDir)
	srv.WithStaticContent(web.HTML)

	// Shutdown: close pool.
	defer func() {
		poolMu.Lock()
		if globalPool != nil {
			globalPool.CloseMetaConn()
		}
		poolMu.Unlock()
	}()

	if cfg.Server.Enabled {
		go srv.Start(ctx) //nolint:errcheck
		time.Sleep(300 * time.Millisecond)
		if !*noBrowserFlag {
			openBrowser(fmt.Sprintf("http://localhost:%d", cfg.Server.Port))
		}
	}

	// Wait for shutdown signal.
	<-ctx.Done()
	log.Println("Exit program")
}

func sendData(p *pool.ConnPool, wsck *sock.MsSocket, data []byte, port int) error {
	if p == nil {
		return fmt.Errorf("pool not initialized")
	}
	destIPLocal := strings.TrimSpace(p.DestIP)
	if destIPLocal == "" {
		return fmt.Errorf("destination IP address not set")
	}
	ip := net.ParseIP(destIPLocal)
	if ip == nil {
		return fmt.Errorf("invalid IP address: %s", destIPLocal)
	}
	destAddr := &net.UDPAddr{
		IP:   ip,
		Port: port,
	}
	_, err := wsck.Socket.WriteToUDP(data, destAddr)
	return err
}

func SendFile(p *pool.ConnPool, mt *meta.MetaPkt, limiter *rate.Limiter, onOverhead func(int64), onProgress func(int64), maxConcurrentSends int, srv *apiserver.Server, redundancyRatio float64, csvEnabled bool) error {
	return sendFileWithSecurity(p, mt, limiter, onOverhead, onProgress, maxConcurrentSends, srv, redundancyRatio, csvEnabled, nil, nil, "", nil)
}

func sendFileWithSecurity(p *pool.ConnPool, mt *meta.MetaPkt, limiter *rate.Limiter, onOverhead func(int64), onProgress func(int64), maxConcurrentSends int, srv *apiserver.Server, redundancyRatio float64, csvEnabled bool, cipher *flutecrypto.SymbolCipher, sm2Priv *sm2.PrivateKey, sm2PubHex string, auditLogger *audit.Logger) error {
	// 构建 FDT XML 并通过统一端口 3400 发送
	fdt := meta.NewFDTInstance(uint32(mt.File.FdtID), 1, uint32(time.Now().Add(24*time.Hour).Unix()))
	// 设置会话级 FEC-OTI (RFC 5052)，接收端依赖这些参数解码
	fdt.FECOTIFECEncodingID = mt.Oti.FECEncodingID
	fdt.FECOTIMaxSourceBlockLength = mt.Oti.MaximumChunkSize
	fdt.FECOTIEncodingSymbolLength = mt.Oti.SymbolSize
	fdtFile := meta.FDTFile{
		ContentLocation: mt.File.Name,
		TOI:             uint32(mt.File.FdtID),
		TransferLength:  mt.File.TransferLen,
		ContentLength:   mt.File.ContentLength,
		ContentType:     mt.File.ContentType,
		ContentEncoding: mt.File.ContentEncoding,
		ContentMD5:      mt.File.Md5,
		ContentSM3:      mt.File.SM3,
		Encrypted:       mt.File.Encrypted,
		Priority:        mt.File.Priority,
		FileETag:        mt.File.FileETag,
	}
	fdt.AddFile(fdtFile)

	if sm2Priv != nil {
		if err := signFDTWithSM2(fdt, sm2Priv, sm2PubHex); err != nil {
			return fmt.Errorf("failed to SM2 sign FDT: %w", err)
		}
	}

	fdtXML, fdtErr := fdt.SerializeFDT()
	if fdtErr != nil {
		return fmt.Errorf("Failed to serialize FDT: %v", fdtErr)
	}

	// 构建 LCT 头部 (TOI=0 表示 FDT，RFC 6726)
	lctHeader := meta.NewLCTHeader(meta.TOIFDT, 0, 0)
	lctBytes, lctErr := lctHeader.Encode()
	if lctErr != nil {
		return fmt.Errorf("Failed to encode LCT header for FDT: %v", lctErr)
	}

	// 拼接 LCT 头部 + FDT XML
	fdtPacket := make([]byte, len(lctBytes)+len(fdtXML))
	copy(fdtPacket[:len(lctBytes)], lctBytes)
	copy(fdtPacket[len(lctBytes):], fdtXML)

	// 获取文件连接（统一端口）
	_, fileConns, getConnErr := p.GetFileConn(mt.File.FdtID)
	if getConnErr != nil || len(fileConns) == 0 {
		return fmt.Errorf("No file connection available for fdtID %d", mt.File.FdtID)
	}
	fileConn := fileConns[0]

	unifiedPort := mt.BasePort
	if unifiedPort <= 0 {
		unifiedPort = constant.BASE_FILE_PORT
	}
	unifiedAddr := &net.UDPAddr{IP: net.ParseIP(p.DestIP), Port: unifiedPort}
	log.Printf("[SendFile] Sending FDT XML (%d bytes + %d LCT header) to %s:%d (unified port) ...",
		len(fdtXML), len(lctBytes), p.DestIP, unifiedPort)
	// 重发 FDT XML 3 次，防止跨设备多播丢包导致接收端无法创建 Receiver
	for i := 0; i < 3; i++ {
		if _, wErr := fileConn.Socket.WriteToUDP(fdtPacket, unifiedAddr); wErr != nil {
			return fmt.Errorf("Failed to send FDT XML: %v", wErr)
		}
		if i < 2 {
			time.Sleep(200 * time.Millisecond)
		}
	}

	log.Printf("[SendFile] FDT XML sent (3x for redundancy) to unified port %d", unifiedPort)
	log.Printf("Sender will be started after %d seconds\n", constant.START_SEND_WAIT)
	time.Sleep(constant.START_SEND_WAIT * time.Second)

	s, err := sender.InitSender(mt, limiter, maxConcurrentSends, redundancyRatio)
	if err != nil {
		return fmt.Errorf("Failed to init sender: %v", err)
	}
	if cipher != nil {
		s.SetSymbolCipher(cipher)
	}

	if srv != nil {
		totalBytes := s.GetTotalBytesToSend()
		if srv.State() != nil {
			stateAdapter := srv.State().SenderProgressAdapter(mt.File.FdtID, int64(mt.File.TransferLen), totalBytes)
			if onProgress != nil {
				orig := onProgress
				onProgress = func(sent int64) {
					orig(sent)
					stateAdapter(sent)
				}
			} else {
				onProgress = stateAdapter
			}
		}
	}

	if onOverhead != nil {
		totalBytes := s.GetTotalBytesToSend()
		overhead := totalBytes - int64(mt.File.TransferLen)
		onOverhead(overhead)
	}

	if onProgress != nil {
		s.SetProgressCallback(onProgress)
	}

	s.CSVEnabled = csvEnabled
	sendErr := s.Start(context.Background())

	if auditLogger != nil {
		gc := s.GCStats()
		sigSt := "none"
		if sm2Priv != nil {
			sigSt = "signed"
		}
		lastPkt := ""
		if t := s.LastPacketTime(); !t.IsZero() {
			lastPkt = t.Format(time.RFC3339Nano)
		}
		evType := "send_completed"
		if sendErr != nil {
			evType = "send_failed"
		}
		_, _ = auditLogger.Log(audit.AuditEntry{
			Role:           "sender",
			EventType:      evType,
			FdtID:          mt.File.FdtID,
			TOI:            uint32(mt.File.FdtID),
			FileName:       mt.File.Name,
			FileSize:       mt.File.TransferLen,
			SM3:            mt.File.SM3,
			Encrypted:      mt.File.Encrypted,
			SigVerified:    sigSt,
			Priority:       mt.File.Priority,
			LastPacketTime: lastPkt,
			Detail:         fmt.Sprintf("fec=%s ratio=%.4f throughput=%.2fMbps goodput=%.2fMbps gc=%d maxPause=%dns", senderFECTypeName(mt.Oti.FECEncodingID), redundancyRatio, gc.Throughput, gc.Goodput, gc.NumGC, gc.MaxPauseNs),
		})
	}
	return sendErr
}

// fecTypeToOti converts a FEC type string to an OTI instance.
func fecTypeToOti(fecType string) oti.Oti {
	switch fecType {
	case "RaptorQ":
		return oti.NewRaptorQ(1024) // SymbolSize = 1KB
	default:
		return oti.NewNoCode(1024) // SymbolSize = 1KB
	}
}

// senderFECTypeName maps a FECEncodingID to a human-readable string.
func senderFECTypeName(id uint8) string {
	switch id {
	case 0:
		return "NoCode"
	case 1:
		return "RaptorQ"
	default:
		return "Unknown"
	}
}

// runCLISender runs the sender in CLI mode (no JSON config, no API server).
func runCLISender(destIP, filePath, fecType string, fid uint8,
	maxPacketSize, baseFilePort, numPorts int,
	sendFileDir string, sendRedundancyRatio float64,
	rateLimitMbps, percentage, startSendWait int, csvEnabled bool,
	encrypt bool, sm4KeyHex string, sm2Sign bool, sm2PrivHex string, priority string, auditLogPath string, gcStats bool) {

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("[CLI] ===== Sender CLI Mode =====")
	log.Printf("[CLI] Target: %s, File: %s, FEC: %s, Ratio: %.2f, Rate: %d Mbps, Encrypt: %v, Priority: %s",
		destIP, filePath, fecType, sendRedundancyRatio, rateLimitMbps, encrypt, normalizePriority(priority))

	// Validate required parameters
	if destIP == "" {
		log.Fatal("[CLI] --dest-ip is required")
	}
	if filePath == "" {
		log.Fatal("[CLI] --file is required")
	}

	// Check file exists and compute SM3 digest
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		log.Fatalf("[CLI] Cannot access file %s: %v", filePath, err)
	}
	fileSizeMB := float64(fileInfo.Size()) / (1024 * 1024)
	log.Printf("[CLI] File: %s, Size: %d bytes (%.2f MB)", filepath.Base(filePath), fileInfo.Size(), fileSizeMB)

	sm3Hex, sm3Err := flutecrypto.SM3File(filePath)
	if sm3Err != nil {
		log.Fatalf("[CLI] Failed to compute SM3: %v", sm3Err)
	}
	log.Printf("[CLI] SM3 digest: %s", sm3Hex)

	var cipher *flutecrypto.SymbolCipher
	if encrypt {
		if strings.TrimSpace(sm4KeyHex) == "" {
			log.Fatal("[CLI] --sm4-key is required when --encrypt is true")
		}
		cipher, err = flutecrypto.NewSymbolCipherHex(sm4KeyHex)
		if err != nil {
			log.Fatalf("[CLI] Invalid --sm4-key: %v", err)
		}
	}

	var sm2Priv *sm2.PrivateKey
	var sm2PubHex string
	if sm2Sign || sm2PrivHex != "" {
		if sm2PrivHex != "" {
			sm2Priv, err = flutecrypto.ParseSM2PrivateKeyHex(sm2PrivHex)
			if err != nil {
				log.Fatalf("[CLI] Invalid --sm2-priv: %v", err)
			}
		} else {
			sm2Priv, err = flutecrypto.GenerateSM2KeyPair()
			if err != nil {
				log.Fatalf("[CLI] Failed to generate SM2 keypair: %v", err)
			}
		}
		sm2PubHex, _ = flutecrypto.MarshalSM2PublicKeyHex(&sm2Priv.PublicKey)
		log.Printf("[CLI] SM2 Signer Public Key: %s", sm2PubHex)
	}

	var auditLogger *audit.Logger
	if auditLogPath != "" {
		auditLogger, err = audit.NewLogger(auditLogPath)
		if err != nil {
			log.Printf("[CLI] warning: cannot open audit log %s: %v", auditLogPath, err)
		} else {
			defer auditLogger.Close()
		}
	}

	// Build OTI from FEC type
	o := fecTypeToOti(fecType)
	log.Printf("[CLI] OTI: FEC=%d, Symbol=%d (payload), Chunk=%d (symbols)",
		o.FECEncodingID, o.SymbolSize, o.MaximumChunkSize)

	// Init connection pool (sender mode) - 统一端口 3400
	if net.ParseIP(destIP).IsMulticast() {
		pool.InitConnPoolWithMulticast(destIP, constant.POOL_SEND, destIP)
	} else {
		pool.InitConnPool(destIP, constant.POOL_SEND)
	}
	p := pool.GetConnPool()
	if p == nil {
		log.Fatal("[CLI] Failed to initialize connection pool")
	}
	defer func() {
		p.CloseAllConns()
	}()

	// Create file connections - 统一端口，所有数据与 FDT 通过 baseFilePort 发送
	conns, connErrs := p.CreateFileConn(fid, uint8(numPorts), baseFilePort)
	for _, cerr := range connErrs {
		if cerr != nil {
			log.Printf("[CLI] Connection warning: %v", cerr)
		}
	}
	if len(conns) == 0 {
		log.Fatal("[CLI] No file connections available")
	}
	defer p.CloseFileConn(fid)

	// 构建 FDT XML 并通过统一端口发送 (TOI=0)
	fdt := meta.NewFDTInstance(uint32(fid), 1, uint32(time.Now().Add(24*time.Hour).Unix()))
	fdt.FECOTIFECEncodingID = o.FECEncodingID
	fdt.FECOTIMaxSourceBlockLength = o.MaximumChunkSize
	fdt.FECOTIEncodingSymbolLength = o.SymbolSize
	fdtFile := meta.FDTFile{
		ContentLocation: filepath.Base(filePath),
		TOI:             uint32(fid),
		TransferLength:  uint64(fileInfo.Size()),
		ContentLength:   uint64(fileInfo.Size()),
		ContentType:     "application/octet-stream",
		ContentEncoding: "identity",
		ContentSM3:      sm3Hex,
		Encrypted:       encrypt,
		Priority:        normalizePriority(priority),
		FileETag:        fmt.Sprintf("%d-%d", fid, time.Now().UnixNano()),
	}
	fdt.AddFile(fdtFile)

	if sm2Priv != nil {
		if err := signFDTWithSM2(fdt, sm2Priv, sm2PubHex); err != nil {
			log.Fatalf("[CLI] Failed to SM2 sign FDT: %v", err)
		}
	}

	fdtXML, fdtErr := fdt.SerializeFDT()
	if fdtErr != nil {
		log.Fatalf("[CLI] Failed to serialize FDT: %v", fdtErr)
	}

	// 构建 LCT 头部 (TOI=0 表示 FDT，RFC 6726)
	lctHeader := meta.NewLCTHeader(meta.TOIFDT, 0, 0)
	lctBytes, lctErr := lctHeader.Encode()
	if lctErr != nil {
		log.Fatalf("[CLI] Failed to encode LCT header for FDT: %v", lctErr)
	}

	// 拼接 LCT 头部 + FDT XML
	fdtPacket := make([]byte, len(lctBytes)+len(fdtXML))
	copy(fdtPacket[:len(lctBytes)], lctBytes)
	copy(fdtPacket[len(lctBytes):], fdtXML)

	// Send FDT XML via unified port (TOI=0)
	_, fileConns, getConnErr := p.GetFileConn(fid)
	if getConnErr != nil || len(fileConns) == 0 {
		log.Fatal("[CLI] No file connection available")
	}
	fileConn := fileConns[0]
	unifiedAddr := &net.UDPAddr{IP: net.ParseIP(destIP), Port: baseFilePort}
	log.Printf("[CLI] Sending FDT XML (%d bytes + %d LCT header) to %s:%d (unified port) ...",
		len(fdtXML), len(lctBytes), destIP, baseFilePort)
	// 重发 FDT XML 3 次，防止跨设备多播丢包导致接收端无法创建 Receiver
	for i := 0; i < 3; i++ {
		if _, wErr := fileConn.Socket.WriteToUDP(fdtPacket, unifiedAddr); wErr != nil {
			log.Fatalf("[CLI] Failed to send FDT XML: %v", wErr)
		}
		if i < 2 {
			time.Sleep(200 * time.Millisecond)
		}
	}
	log.Printf("[CLI] FDT XML sent. Waiting %d seconds before data...", startSendWait)
	time.Sleep(time.Duration(startSendWait) * time.Second)

	// Build encoder config WITH overridden redundancy ratio
	chunkSize := uint32(o.MaximumChunkSize)
	if chunkSize == 0 {
		chunkSize = uint32(constant.DefaultChunkSize)
	}
	config := encoder.EncoderConfig{
		Type:            encoder.EncoderType(o.FECEncodingID),
		FileSize:        uint64(fileInfo.Size()),
		ChunkSize:       chunkSize,
		SymbolSize:      o.SymbolSize,
		RedundancyRatio: sendRedundancyRatio,
		MaxPacketSize:   uint16(maxPacketSize),
	}
	log.Printf("[CLI] Encoder config: ratio=%.2f, chunk=%d (symbols), symbol=%d",
		config.RedundancyRatio, config.ChunkSize, config.SymbolSize)

	// Create rate limiter
	limiter, _ := sender.CreateRateLimiter(float64(rateLimitMbps), maxPacketSize)

	// Create sender via NewSender
	toi := uint32(fid)
	tsi := uint32(0)
	s, sErr := sender.NewSender(filePath, config, fid, toi, tsi, 1, limiter, runtime.NumCPU())
	if sErr != nil {
		log.Fatalf("[CLI] Failed to create sender: %v", sErr)
	}
	if cipher != nil {
		s.SetSymbolCipher(cipher)
	}

	// 设置发送百分比（用于丢包恢复测试）
	s.SetSendPercentage(int32(percentage))
	if percentage != 100 {
		log.Printf("[CLI] Percentage mode: sending %d%% of total data (simulating %.0f%% loss)", percentage, 100.0-float64(percentage))
	}

	// Progress callback - print at every percent change
	totalToSend := s.GetTotalBytesToSend()
	fileSize := int64(fileInfo.Size())
	var lastPct int64 = -1
	s.SetProgressCallback(func(sent int64) {
		var payloadBytes int64
		if sent >= totalToSend {
			payloadBytes = fileSize
		} else if totalToSend > 0 && fileSize > 0 {
			payloadBytes = int64(float64(sent) * float64(fileSize) / float64(totalToSend))
		} else {
			payloadBytes = sent
		}
		if payloadBytes > fileSize {
			payloadBytes = fileSize
		}
		pct := payloadBytes * 100 / fileSize
		if pct != lastPct {
			lastPct = pct
			if pct%10 == 0 || pct == 100 {
				log.Printf("[CLI] Sending: %d%% (%d/%d bytes)", pct, payloadBytes, fileSize)
			}
		}
	})

	// Start sending
	log.Printf("[CLI] Starting data transmission (ratio=%.2f, rate=%dMbps)...", sendRedundancyRatio, rateLimitMbps)
	s.CSVEnabled = csvEnabled
	sendStart := time.Now()
	if err := s.Start(context.Background()); err != nil {
		log.Fatalf("[CLI] Send error: %v", err)
	}
	duration := time.Since(sendStart)
	mbps := (float64(fileSize) * 8.0 / duration.Seconds()) / 1e6
	log.Printf("[CLI] ===== SEND COMPLETE =====")
	log.Printf("[CLI] Duration: %v, Throughput (payload): %.2f Mbps", duration, mbps)

	gc := s.GCStats()
	prof := s.ProfileReport()
	poolSt := s.PoolStats()
	schedSt := s.SchedulerStats()
	if gcStats {
		rt := prof.Runtime
		pl := prof.PacketLatency
		ql := prof.QueueLatency
		log.Printf("[CLI-LATENCY] Sender PacketLatency(ns): Count=%d Min=%d Mean=%.0f P50=%d P95=%d P99=%d P999=%d Max=%d",
			pl.Count, pl.MinNs, pl.MeanNs, pl.P50Ns, pl.P95Ns, pl.P99Ns, pl.P999Ns, pl.MaxNs)
		log.Printf("[CLI-QUEUE-LATENCY] Sender AgilePoolQueueWait(ns): Count=%d P50=%d P95=%d P99=%d Max=%d",
			ql.Count, ql.P50Ns, ql.P95Ns, ql.P99Ns, ql.MaxNs)
		log.Printf("[CLI-GC] Sender GC & Jitter: NumGC=%d, PauseTotal=%.3fms, PauseP50=%.3fms, PauseP95=%.3fms, PauseP99=%.3fms, PauseMax=%.3fms, PauseStdDev=%.3fms, GCCPUFraction=%.4f",
			rt.NumGC, float64(rt.PauseTotalNs)/1e6, float64(rt.PauseP50Ns)/1e6, float64(rt.PauseP95Ns)/1e6,
			float64(rt.PauseP99Ns)/1e6, float64(rt.PauseMaxNs)/1e6, rt.PauseStdDevNs/1e6, rt.GCCPUFraction)
		log.Printf("[CLI-GOROUTINE] Sender Goroutines: Start=%d, Peak=%d, End=%d, Delta=%+d",
			rt.StartGoroutines, rt.PeakGoroutines, rt.EndGoroutines, rt.GoroutineDelta)
		log.Printf("[CLI-HEAP] Sender Heap & Allocs: HeapAlloc=%.2fMB, PeakHeap=%.2fMB, HeapInuse=%.2fMB, Sys=%.2fMB, TotalAlloc=%.2fMB (%.2fMB/s), AllocObjs=%d (%.0f/s), FreeObjs=%d, LiveObjs=%d",
			float64(rt.HeapAllocBytes)/(1024*1024), float64(rt.PeakHeapAllocBytes)/(1024*1024), float64(rt.HeapInuseBytes)/(1024*1024),
			float64(rt.SysBytes)/(1024*1024), float64(rt.TotalAllocBytes)/(1024*1024), rt.AllocBytesPerSec/(1024*1024),
			rt.AllocObjects, rt.AllocObjectsPerSec, rt.FreeObjects, rt.LiveObjects)
		log.Printf("[CLI-RingBuf] Sender RingBuffer: Cap=%d, BufSize=%d, Hits=%d, Misses=%d, Puts=%d, Drops=%d",
			poolSt.Capacity, poolSt.BufSize, poolSt.Hits, poolSt.Misses, poolSt.Puts, poolSt.Drops)
		log.Printf("[CLI-agilePool] Sender DynamicPool: Submitted=%d, Completed=%d, Rejected=%d, WorkerCreated=%d, RunningWorkers=%d, ScalerTarget=%d",
			schedSt.Submitted, schedSt.Completed, schedSt.Rejected, schedSt.WorkerCreateCount, schedSt.RunningWorkers, schedSt.ScalerTarget)
	}

	if auditLogger != nil {
		sigSt := "none"
		if sm2Priv != nil {
			sigSt = "signed"
		}
		_, _ = auditLogger.Log(audit.AuditEntry{
			Role:        "sender",
			EventType:   "send_completed",
			FdtID:       fid,
			TOI:         toi,
			FileName:    filepath.Base(filePath),
			FileSize:    uint64(fileInfo.Size()),
			SM3:         sm3Hex,
			Encrypted:   encrypt,
			SigVerified: sigSt,
			Priority:    normalizePriority(priority),
			Detail:      fmt.Sprintf("fec=%s ratio=%.4f duration=%s goodput=%.2fMbps gc=%d maxPause=%dns", fecType, sendRedundancyRatio, duration, mbps, gc.NumGC, gc.MaxPauseNs),
		})
	}
}
