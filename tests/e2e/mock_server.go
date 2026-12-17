//go:build ignore

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"FluteGo/pkg/apiserver"
	"FluteGo/pkg/metrics"
)

func main() {
	senderPort := flag.Int("sender-port", 18181, "sender HTTP/WS port")
	receiverPort := flag.Int("receiver-port", 18182, "receiver HTTP/WS port")
	htmlPath := flag.String("html", "pkg/web/static/index.html", "path to static index.html")
	flag.Parse()

	htmlBytes, err := os.ReadFile(*htmlPath)
	if err != nil {
		log.Fatalf("read static html %s: %v", *htmlPath, err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	senderSrv := buildSenderServer(*senderPort, htmlBytes)
	recvSrv := buildReceiverServer(*receiverPort, htmlBytes)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := senderSrv.Start(ctx); err != nil {
			log.Printf("sender server exit: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := recvSrv.Start(ctx); err != nil {
			log.Printf("receiver server exit: %v", err)
		}
	}()

	waitPortReady(*senderPort)
	waitPortReady(*receiverPort)
	fmt.Printf("MOCK_SERVERS_READY sender=http://127.0.0.1:%d receiver=http://127.0.0.1:%d\n", *senderPort, *receiverPort)

	<-ctx.Done()
	wg.Wait()
}

func waitPortReady(port int) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	log.Fatalf("timeout waiting for %s", addr)
}

func buildSenderServer(port int, htmlBytes []byte) *apiserver.Server {
	var fdtSeq atomic.Uint32
	srv := apiserver.New(port, "sender").
		WithDestIP("127.0.0.1").
		WithFilePort(3400).
		WithSendRedundancyRatio(1.15).
		WithStaticContent(htmlBytes)

	srv.SetDestFunc(func(ip string) error {
		if ip == "" {
			return errors.New("destIP cannot be empty")
		}
		return nil
	})

	srv.SetSendExFunc(func(req apiserver.SendRequest) (uint8, error) {
		data, err := io.ReadAll(req.Data)
		if err != nil {
			return 0, err
		}
		sum := sha256.Sum256(data)
		sm3Hex := hex.EncodeToString(sum[:])
		id := uint8(fdtSeq.Add(1))
		fileSize := int64(len(data))

		srv.State().RegisterFileEx(apiserver.TransferRecord{
			FdtID:          id,
			Role:           "sender",
			FileName:       req.FileName,
			FileSize:       fileSize,
			BytesDone:      0,
			Progress:       0.1,
			SpeedMbps:      48.0,
			FECType:        req.FECType,
			Status:         "transferring",
			Priority:       req.Priority,
			Encrypted:      req.Encrypt,
			SM3:            sm3Hex,
			SigVerified:    "verified",
			ChunksDone:     1,
			ChunksTotal:    4,
			LastPacketTime: time.Now().UTC().Format(time.RFC3339),
		})

		go func(fdtID uint8, size int64) {
			time.Sleep(180 * time.Millisecond)
			srv.State().UpdateRecord(fdtID, func(rec *apiserver.TransferRecord) {
				rec.BytesDone = size / 2
				rec.Progress = 0.5
				rec.SpeedMbps = 80.0
				rec.ChunksDone = 2
				rec.LastPacketTime = time.Now().UTC().Format(time.RFC3339)
			})
			time.Sleep(180 * time.Millisecond)
			srv.State().UpdateRecord(fdtID, func(rec *apiserver.TransferRecord) {
				rec.BytesDone = size
				rec.Progress = 1.0
				rec.SpeedMbps = 96.0
				rec.Status = "completed"
				rec.ChunksDone = 4
				rec.LastPacketTime = time.Now().UTC().Format(time.RFC3339)
			})
		}(id, fileSize)

		return id, nil
	})

	return srv
}

func buildReceiverServer(port int, htmlBytes []byte) *apiserver.Server {
	srv := apiserver.New(port, "receiver").
		WithDestIP("127.0.0.1").
		WithFilePort(3400).
		WithSaveDir("/tmp/flute-recv").
		WithStaticContent(htmlBytes)
	srv.SetReceiverReady(true)

	srv.SetSaveDirFunc(func(dir string) error {
		if dir == "" {
			return errors.New("saveDir cannot be empty")
		}
		return nil
	})

	srv.State().RegisterFileEx(apiserver.TransferRecord{
		FdtID:           1,
		Role:            "receiver",
		FileName:        "stream-chunked.dat",
		FileSize:        2097152,
		BytesDone:       1048576,
		Progress:        0.5,
		SpeedMbps:       64.0,
		FECType:         "RaptorQ",
		Status:          "transferring",
		Priority:        "medium",
		Encrypted:       true,
		SM3:             "a1b2c3d4e5f60708a1b2c3d4e5f60708a1b2c3d4e5f60708a1b2c3d4e5f60708",
		SigVerified:     "verified",
		ChunksDone:      2,
		ChunksTotal:     4,
		ChunksRecovered: 1,
		LastPacketTime:  "2026-12-16T05:15:00Z",
	})

	srv.State().RegisterFileEx(apiserver.TransferRecord{
		FdtID:           2,
		Role:            "receiver",
		FileName:        "signed-firmware.bin",
		FileSize:        1048576,
		BytesDone:       1048576,
		Progress:        1.0,
		SpeedMbps:       120.0,
		FECType:         "RaptorQ",
		Status:          "completed",
		Priority:        "high",
		Encrypted:       true,
		SM3:             "99887766554433221100ffeeddccbbaa99887766554433221100ffeeddccbbaa",
		SigVerified:     "verified",
		ChunksDone:      4,
		ChunksTotal:     4,
		ChunksRecovered: 2,
		LastPacketTime:  "2026-12-16T05:16:30Z",
	})

	srv.SetDiagnosticsFunc(func(fdtID *uint8) (apiserver.DiagnosticsResponse, error) {
		snap := srv.State().Snapshot()
		out := make([]apiserver.TransferDiagnostics, 0)
		for _, r := range snap {
			if fdtID != nil && r.FdtID != *fdtID {
				continue
			}
			chunks := []apiserver.ChunkDiagnostic{
				{ChunkIndex: 0, SymbolsReceived: 1000, SymbolsNeeded: 1000, RepairUsed: 0, Status: "decoded"},
				{ChunkIndex: 1, SymbolsReceived: 1004, SymbolsNeeded: 1000, RepairUsed: 18, Status: "recovered"},
				{ChunkIndex: 2, SymbolsReceived: 1000, SymbolsNeeded: 1000, RepairUsed: 0, Status: "decoded"},
				{ChunkIndex: 3, SymbolsReceived: 1002, SymbolsNeeded: 1000, RepairUsed: 9, Status: "recovered"},
			}
			mockProf := &metrics.ProfileReport{
				PacketLatency: metrics.LatencySummary{
					Count: 4000, MinNs: 1200, MeanNs: 18500, P50Ns: 14000, P95Ns: 62000, P99Ns: 145000, P999Ns: 410000, MaxNs: 980000,
				},
				Runtime: metrics.RuntimeReport{
					StartGoroutines: 18, PeakGoroutines: 34, EndGoroutines: 19,
					NumGC: 3, PauseP99Ns: 420000, PauseStdDevNs: 85000, PauseMaxNs: 450000,
					PeakHeapAllocBytes: 24 * 1024 * 1024, TotalAllocBytes: 48 * 1024 * 1024, AllocObjects: 12500,
				},
			}
			out = append(out, apiserver.TransferDiagnostics{
				FdtID:           r.FdtID,
				FileName:        r.FileName,
				Status:          r.Status,
				ChunksDone:      r.ChunksDone,
				ChunksTotal:     r.ChunksTotal,
				ChunksRecovered: r.ChunksRecovered,
				LastPacketTime:  r.LastPacketTime,
				SigVerified:     r.SigVerified,
				SM3:             r.SM3,
				Encrypted:       r.Encrypted,
				Profile:         mockProf,
				Chunks:          chunks,
			})
		}
		return apiserver.DiagnosticsResponse{Transfers: out}, nil
	})

	srv.SetAuditLogsFunc(func() (apiserver.AuditLogsResponse, error) {
		return apiserver.AuditLogsResponse{
			ChainValid:    true,
			TotalEntries:  2,
			TamperedIndex: -1,
			Entries: []apiserver.AuditEntry{
				{
					Index:     0,
					Timestamp: "2026-12-16T05:15:00Z",
					Event:     "RECV_START",
					FdtID:     1,
					FileName:  "stream-chunked.dat",
					Detail:    "FDT verified, SM4 enabled",
					PrevHash:  "0000000000000000000000000000000000000000000000000000000000000000",
					Hash:      "11223344556677889900aabbccddeeff11223344556677889900aabbccddeeff",
				},
				{
					Index:     1,
					Timestamp: "2026-12-16T05:16:30Z",
					Event:     "RECV_COMPLETE",
					FdtID:     2,
					FileName:  "signed-firmware.bin",
					Detail:    "SM2 signature verified, SM3 matched, 2 chunks FEC recovered",
					PrevHash:  "11223344556677889900aabbccddeeff11223344556677889900aabbccddeeff",
					Hash:      "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
				},
			},
		}, nil
	})

	return srv
}
