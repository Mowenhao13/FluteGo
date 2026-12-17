package main

import (
	"FluteGo/constant"
	"FluteGo/pkg/apiserver"
	"FluteGo/pkg/audit"
	"FluteGo/pkg/config"
	"FluteGo/pkg/meta"
	"FluteGo/pkg/pool"
	"FluteGo/pkg/receiver"
	"FluteGo/pkg/redundancy"
	"FluteGo/pkg/system"
	"FluteGo/pkg/utils"
	"FluteGo/pkg/web"
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ncruces/zenity"
	"github.com/schollz/progressbar/v3"
)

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

func defaultDownloadsDir() string {
	home, err := os.UserHomeDir()
	if err == nil {
		d := filepath.Join(home, "Downloads")
		if _, statErr := os.Stat(d); statErr == nil {
			return d
		}
	}
	if runtime.GOOS == "windows" {
		return `C:\Downloads`
	}
	return "."
}

func runCLIReceiver(destIP, saveDir string, csvEnabled bool, sm4KeyHex, sm2PubHex, sm2VerifyMode, auditLogPath string, gcStats bool) {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("[CLI] ===== Receiver CLI Mode =====")
	log.Printf("[CLI] Dest IP: %s, Save Dir: %s, CSV: %v, SM4: %v, SM2Mode: %s",
		destIP, saveDir, csvEnabled, sm4KeyHex != "", sm2VerifyMode)

	// 创建保存目录
	if err := os.MkdirAll(saveDir, 0755); err != nil {
		log.Fatalf("[CLI] Failed to create save dir: %v", err)
	}
	if saveDir != "" && saveDir[len(saveDir)-1] != '/' {
		saveDir += "/"
	}

	mcastIP := ""
	if ip := net.ParseIP(destIP); ip != nil && ip.IsMulticast() {
		mcastIP = destIP
	}

	// 初始化接收系统
	log.Println("[CLI] Initializing receiver system...")
	sys, err := system.InitReceiverSystemWithMulticast(10, "0.0.0.0", saveDir, true, mcastIP)
	if err != nil {
		log.Fatalf("[CLI] Failed to initialize system: %v", err)
	}
	if csvEnabled {
		receiver.CsvEnabled = true
	}

	if sm4KeyHex != "" || sm2PubHex != "" || sm2VerifyMode != "" {
		if secErr := sys.ConfigureSecurity(sm4KeyHex != "", sm4KeyHex, sm2PubHex, sm2VerifyMode); secErr != nil {
			log.Fatalf("[CLI] Failed to configure security: %v", secErr)
		}
	}

	if auditLogPath != "" {
		al, alErr := audit.NewLogger(auditLogPath)
		if alErr != nil {
			log.Printf("[CLI] warning: cannot open audit log %s: %v", auditLogPath, alErr)
		} else {
			sys.SetAuditLogger(al)
		}
	}

	sys.OnFileCompleted = func(diag system.FileDiagnostics) {
		log.Printf("[CLI-DIAG] FdtID=%d File=%s Status=%s Chunks=%d/%d Recovered=%d SM3Verified=%v SigVerified=%s Encrypted=%v Throughput=%.2fMbps",
			diag.FdtID, diag.FileName, diag.Status, diag.ChunksDone, diag.ChunksTotal, diag.ChunksRecovered,
			diag.SM3Verified, diag.SigVerified, diag.Encrypted, diag.Stats.ThroughputMbps)
		if gcStats {
			prof := diag.Profile
			rt := prof.Runtime
			pl := prof.PacketLatency
			cl := prof.ChunkLatency
			log.Printf("[CLI-LATENCY] Receiver PacketLatency(ns): Count=%d Min=%d Mean=%.0f P50=%d P95=%d P99=%d P999=%d Max=%d",
				pl.Count, pl.MinNs, pl.MeanNs, pl.P50Ns, pl.P95Ns, pl.P99Ns, pl.P999Ns, pl.MaxNs)
			log.Printf("[CLI-CHUNK-LATENCY] Receiver ChunkDecodeWrite(ms): Count=%d P50=%.3f P95=%.3f P99=%.3f Max=%.3f",
				cl.Count, float64(cl.P50Ns)/1e6, float64(cl.P95Ns)/1e6, float64(cl.P99Ns)/1e6, float64(cl.MaxNs)/1e6)
			log.Printf("[CLI-GC] Receiver GC & Jitter: NumGC=%d, PauseTotal=%.3fms, PauseP50=%.3fms, PauseP95=%.3fms, PauseP99=%.3fms, PauseMax=%.3fms, PauseStdDev=%.3fms, GCCPUFraction=%.4f",
				rt.NumGC, float64(rt.PauseTotalNs)/1e6, float64(rt.PauseP50Ns)/1e6, float64(rt.PauseP95Ns)/1e6,
				float64(rt.PauseP99Ns)/1e6, float64(rt.PauseMaxNs)/1e6, rt.PauseStdDevNs/1e6, rt.GCCPUFraction)
			log.Printf("[CLI-GOROUTINE] Receiver Goroutines: Start=%d, Peak=%d, End=%d, Delta=%+d",
				rt.StartGoroutines, rt.PeakGoroutines, rt.EndGoroutines, rt.GoroutineDelta)
			log.Printf("[CLI-HEAP] Receiver Heap & Allocs: HeapAlloc=%.2fMB, PeakHeap=%.2fMB, HeapInuse=%.2fMB, Sys=%.2fMB, TotalAlloc=%.2fMB (%.2fMB/s), AllocObjs=%d (%.0f/s), FreeObjs=%d, LiveObjs=%d",
				float64(rt.HeapAllocBytes)/(1024*1024), float64(rt.PeakHeapAllocBytes)/(1024*1024), float64(rt.HeapInuseBytes)/(1024*1024),
				float64(rt.SysBytes)/(1024*1024), float64(rt.TotalAllocBytes)/(1024*1024), rt.AllocBytesPerSec/(1024*1024),
				rt.AllocObjects, rt.AllocObjectsPerSec, rt.FreeObjects, rt.LiveObjects)
			ps := receiver.PacketPool.Stats()
			log.Printf("[CLI-RingBuf] Receiver PacketPool: Cap=%d, BufSize=%d, Hits=%d, Misses=%d, Puts=%d, Drops=%d",
				ps.Capacity, ps.BufSize, ps.Hits, ps.Misses, ps.Puts, ps.Drops)
		}
	}

	// 处理信号
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 启动错误处理
	sys.StartErrorProgram()
	log.Println("[CLI] Error handling subsystem started.")

	// 启动元数据接收（统一端口 3400）
	sys.StartMetaProgram()
	log.Println("[CLI] FDT receiver subsystem started (unified port 3400).")

	// 启动文件接收工作器
	sys.StartFileProgram()
	log.Println("[CLI] File receiver subsystem started.")

	// 监控进度
	go func() {
		log.Println("[CLI] Monitoring file progress...")
		completedFiles := 0

		for {
			select {
			case <-ctx.Done():
				return
			case report := <-sys.FileReporter.ReportChan:
				switch report.Status {
				case 0: // Transferring
					pct := float64(report.ReceivedBytes) / float64(report.TotalBytes) * 100
					log.Printf("[CLI] [FdtID:%d] Progress: %.1f%% (%d/%d bytes)",
						report.FdtID, pct, report.ReceivedBytes, report.TotalBytes)

				case 1: // Completed
					completedFiles++
					log.Printf("[CLI] ✅ File %d transfer COMPLETED. Total: %d bytes. Completed: %d",
						report.FdtID, report.TotalBytes, completedFiles)

				case 2: // Error
					log.Printf("[CLI] ❌ File %d transfer ERROR.", report.FdtID)
				}
			}
		}
	}()

	// 等待信号
	<-ctx.Done()
	log.Println("[CLI] Shutdown signal received. Cleaning up...")
	sys.Shutdown()
	log.Println("[CLI] System shutdown complete.")
}

func main() {
	runtime.GOMAXPROCS(runtime.NumCPU())

	cliMode := flag.Bool("cli", false, "Run in CLI mode (no JSON config, no API server)")
	destIPFlag := flag.String("dest-ip", "127.0.0.1", "Destination IP address")
	saveDirFlag := flag.String("save-dir", "/tmp/receiver_test/", "Directory to save received files")
	csvFlag := flag.Bool("csv", false, "Save transfer results to CSV file")
	mcastIfaceFlag := flag.String("mcast-iface", "", "Multicast incoming interface IP (e.g. 192.168.0.10, required for cross-device multicast)")
	sm4KeyFlag := flag.String("sm4-key", "", "SM4 128-bit key in 32-char hex for decrypting encrypted symbols")
	sm2PubFlag := flag.String("sm2-pub", "", "SM2 public key in hex for FDT signature verification")
	sm2VerifyFlag := flag.String("sm2-verify", "optional", "SM2 verification mode: off, optional, strict")
	auditLogFlag := flag.String("audit-log", "logs/receiver_audit.jsonl", "Path to hash-chained receiver audit log")
	noBrowserFlag := flag.Bool("no-browser", false, "Do not auto-open browser in server mode")
	gcStatsFlag := flag.Bool("gc-stats", false, "Print detailed GC, memory, and RingBuffer stats")
	flag.Parse()

	// 设置多播接口（跨设备多播必须指定，否则可能加入错误的接口导致收不到包）
	if *mcastIfaceFlag != "" {
		pool.SetMulticastIfaceIP(*mcastIfaceFlag)
		log.Printf("[receiver] Multicast interface set to %s", *mcastIfaceFlag)
	}

	if *cliMode {
		runCLIReceiver(*destIPFlag, *saveDirFlag, *csvFlag, strings.TrimSpace(*sm4KeyFlag), strings.TrimSpace(*sm2PubFlag), *sm2VerifyFlag, *auditLogFlag, *gcStatsFlag)
		return
	}

	cfg, err := config.Load("config_receiver.json")
	if err != nil {
		log.Printf("[config] load error: %v, using defaults", err)
		cfg = config.Default()
	}

	// 从配置文件读取多播接口（如果命令行未指定）
	if *mcastIfaceFlag == "" && cfg.Network.MulticastIfaceIP != "" {
		pool.SetMulticastIfaceIP(cfg.Network.MulticastIfaceIP)
		log.Printf("[config] Multicast interface set to %s", cfg.Network.MulticastIfaceIP)
	}

	// Receiver 模式：获取本机实际 IP 地址而不是使用配置中的 127.0.0.1
	// 使用多播地址接收，不需要配置静态 ARP
	multicastIP := constant.MulticastAddr
	log.Printf("[receiver] Using multicast address: %s", multicastIP)

	saveFileDir := cfg.Receiver.SaveFileDir
	if saveFileDir == "" {
		saveFileDir = utils.SelectSaveFileDir()
		log.Printf("[receiver] Using default save dir: %s", saveFileDir)
	}

	if err := os.MkdirAll(saveFileDir, 0755); err != nil {
		log.Printf("Warning: could not create save dir %s: %v", saveFileDir, err)
	}

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Println("Starting Receiver System...")

	// Enable CSV if --csv flag is set
	if *csvFlag {
		receiver.CsvEnabled = true
		log.Println("[csv] CSV logging enabled")
	}

	// 1. Initialize System.
	sys, err := system.InitReceiverSystemWithMulticast(10, "0.0.0.0", saveFileDir, true, multicastIP)
	if err != nil {
		log.Fatalf("Failed to initialize system: %v", err)
	}

	if *sm4KeyFlag != "" || *sm2PubFlag != "" || *sm2VerifyFlag != "" {
		if secErr := sys.ConfigureSecurity(*sm4KeyFlag != "", strings.TrimSpace(*sm4KeyFlag), strings.TrimSpace(*sm2PubFlag), *sm2VerifyFlag); secErr != nil {
			log.Fatalf("Failed to configure security: %v", secErr)
		}
	}

	if *auditLogFlag != "" {
		if al, alErr := audit.NewLogger(*auditLogFlag); alErr != nil {
			log.Printf("[audit] warning: cannot open receiver audit log %s: %v", *auditLogFlag, alErr)
		} else {
			sys.SetAuditLogger(al)
		}
	}

	// Handle OS signals for graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// API server — set up before starting subsystems so OnMetaReceivedEx is wired.
	srv := apiserver.New(cfg.Server.Port, "receiver").
		WithDestIP(multicastIP).
		WithFilePort(cfg.Network.BaseFilePort)
	sys.OnMetaReceivedEx = func(pkt *meta.MetaPkt, fec string) {
		srv.State().RegisterFileEx(apiserver.TransferRecord{
			FdtID:       pkt.File.FdtID,
			Role:        "receiver",
			FileName:    pkt.File.Name,
			FileSize:    int64(pkt.File.TransferLen),
			FECType:     fec,
			MD5:         pkt.File.Md5,
			SM3:         pkt.File.SM3,
			Status:      "pending",
			Priority:    pkt.File.Priority,
			Encrypted:   pkt.File.Encrypted,
			SigVerified: pkt.File.SigVerified,
		})
	}
	sys.OnFileCompleted = func(diag system.FileDiagnostics) {
		srv.State().UpdateRecord(diag.FdtID, func(r *apiserver.TransferRecord) {
			if diag.ActualSM3 != "" {
				r.SM3 = diag.ActualSM3
			}
			r.SigVerified = diag.SigVerified
			r.ChunksDone = diag.ChunksDone
			r.ChunksTotal = diag.ChunksTotal
			r.ChunksRecovered = diag.ChunksRecovered
			r.LastPacketTime = diag.LastPacketTime
			if diag.Status != "completed" {
				r.Status = "failed"
			} else {
				r.Status = "completed"
			}
		})
	}
	srv.WithStaticContent(web.HTML)
	srv.SetBrowseDirFunc(func() (string, error) {
		return zenity.SelectFile(
			zenity.Title("选择接收目录"),
			zenity.Directory(),
			zenity.Filename(saveFileDir),
		)
	})
	srv.SetDiagnosticsFunc(func(fdtID *uint8) (apiserver.DiagnosticsResponse, error) {
		diags := sys.GetDiagnostics(fdtID)
		out := make([]apiserver.TransferDiagnostics, 0, len(diags))
		for _, d := range diags {
			chunks := make([]apiserver.ChunkDiagnostic, 0, len(d.Chunks))
			for _, c := range d.Chunks {
				st := "pending"
				if c.Recovered {
					st = "recovered"
				} else if c.Decoded {
					st = "decoded"
				} else if c.ReceivedSymbols > 0 {
					st = "receiving"
				}
				var repairUsed uint32
				if c.ReceivedSymbols > int(c.ExpectedSymbols) {
					repairUsed = uint32(c.ReceivedSymbols - int(c.ExpectedSymbols))
				}
				chunks = append(chunks, apiserver.ChunkDiagnostic{
					ChunkIndex:      c.ChunkIdx,
					SymbolsReceived: uint32(c.ReceivedSymbols),
					SymbolsNeeded:   uint32(c.ExpectedSymbols),
					RepairUsed:      repairUsed,
					Status:          st,
				})
			}
			sm3Val := d.ActualSM3
			if sm3Val == "" {
				sm3Val = d.ExpectedSM3
			}
			profCopy := d.Profile
			out = append(out, apiserver.TransferDiagnostics{
				FdtID:           d.FdtID,
				FileName:        d.FileName,
				Status:          d.Status,
				ChunksDone:      d.ChunksDone,
				ChunksTotal:     d.ChunksTotal,
				ChunksRecovered: d.ChunksRecovered,
				LastPacketTime:  d.LastPacketTime,
				SigVerified:     d.SigVerified,
				SM3:             sm3Val,
				Encrypted:       d.Encrypted,
				Profile:         &profCopy,
				Chunks:          chunks,
			})
		}
		return apiserver.DiagnosticsResponse{Transfers: out}, nil
	})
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
	srv.SetSecurityConfigFunc(
		func() (apiserver.SecurityConfig, error) {
			en, mask, set, mode, pub := sys.GetSecurityStatus()
			return apiserver.SecurityConfig{
				SM4Enabled:    en,
				SM4KeyMask:    mask,
				SM4KeySet:     set,
				SM2VerifyMode: mode,
				SM2PublicKey:  pub,
			}, nil
		},
		func(upd apiserver.SecurityConfigUpdate) (apiserver.SecurityConfig, error) {
			en, _, _, mode, pub := sys.GetSecurityStatus()
			keyHex := ""
			if upd.SM4Enabled != nil {
				en = *upd.SM4Enabled
			}
			if upd.SM4KeyHex != nil {
				keyHex = strings.TrimSpace(*upd.SM4KeyHex)
			}
			if upd.SM2VerifyMode != nil {
				mode = *upd.SM2VerifyMode
			}
			if err := sys.ConfigureSecurity(en, keyHex, pub, mode); err != nil {
				return apiserver.SecurityConfig{}, err
			}
			en2, mask2, set2, mode2, pub2 := sys.GetSecurityStatus()
			return apiserver.SecurityConfig{
				SM4Enabled:    en2,
				SM4KeyMask:    mask2,
				SM4KeySet:     set2,
				SM2VerifyMode: mode2,
				SM2PublicKey:  pub2,
			}, nil
		},
	)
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

	if cfg.Server.Enabled {
		go srv.Start(ctx) //nolint:errcheck
		time.Sleep(300 * time.Millisecond)
		if !*noBrowserFlag {
			openBrowser(fmt.Sprintf("http://localhost:%d", cfg.Server.Port))
		}
	}

	// 2. Start Error Handling.
	sys.StartErrorProgram()
	log.Println("Error handling subsystem started.")

	// 3. Start Meta Receiver.
	sys.StartMetaProgram()
	log.Println("Meta receiver subsystem started.")

	// 4. Start File Receiver Workers.
	sys.StartFileProgram()
	log.Println("File receiver subsystem started.")

	// Wire API server controls now that the receiver is running.
	srv.SetReceiverReady(true)
	srv.WithSaveDir(saveFileDir)
	srv.SetSaveDirFunc(func(dir string) error {
		return sys.SetSaveDir(dir)
	})

	// 5. Monitor Progress.
	go func() {
		log.Println("Monitoring file progress...")
		completedFiles := 0

		bars := make(map[uint8]*progressbar.ProgressBar)

		for {
			select {
			case <-ctx.Done():
				return
			case report := <-sys.FileReporter.ReportChan:
				// Update API state for WebSocket clients.
				srv.State().UpdateFromReceiverReport(
					report.FdtID,
					int64(report.ReceivedBytes),
					int64(report.TotalBytes),
					report.Status,
				)
				switch report.Status {
				case 0: // Transferring
					bar, ok := bars[report.FdtID]
					if !ok {
						bar = progressbar.NewOptions64(
							int64(report.TotalBytes),
							progressbar.OptionSetDescription(fmt.Sprintf("[FdtID:%d]", report.FdtID)),
							progressbar.OptionSetWriter(os.Stderr),
							progressbar.OptionShowBytes(true),
							progressbar.OptionSetWidth(15),
							progressbar.OptionThrottle(65*time.Millisecond),
							progressbar.OptionShowCount(),
							progressbar.OptionOnCompletion(func() {
								fmt.Fprint(os.Stderr, "\n")
							}),
							progressbar.OptionSpinnerType(14),
							progressbar.OptionFullWidth(),
						)
						bars[report.FdtID] = bar
					}
					bar.Set64(int64(report.ReceivedBytes)) //nolint:errcheck

				case 1: // Completed
					completedFiles++
					if bar, ok := bars[report.FdtID]; ok {
						bar.Finish() //nolint:errcheck
						delete(bars, report.FdtID)
					}

					log.Printf("✅ File %d transfer COMPLETED. Total: %d bytes. Completed: %d",
						report.FdtID, report.TotalBytes, completedFiles)
					// 不自动退出，持续接收后续文件，由用户 Ctrl+C 退出
				case 2: // Error
					if bar, ok := bars[report.FdtID]; ok {
						bar.Finish() //nolint:errcheck
						delete(bars, report.FdtID)
					}
					log.Printf("❌ File %d transfer ERROR.", report.FdtID)
				}
			}
		}
	}()

	// Wait for signal.
	<-ctx.Done()
	log.Println("Shutdown signal received. Cleaning up...")
	sys.Shutdown()
	log.Println("System shutdown complete.")
}
