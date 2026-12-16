package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func sampleEntry(toi uint32, name string) AuditEntry {
	return AuditEntry{
		Role:            "receiver",
		EventType:       "FILE_COMPLETE",
		FdtID:           1,
		TOI:             toi,
		FileName:        name,
		FileSize:        1048576,
		SM3:             "66c7f0f462eeedd9d1f2d46bdc10e4e24167c4875cf2f7a2297da02b8f4ba8e0",
		Encrypted:       true,
		SigVerified:     "PASS",
		Priority:        "high",
		ChunksTotal:     2,
		ChunksDone:      2,
		ChunksRecovered: 1,
		LastPacketTime:  "2026-12-16T05:00:00Z",
		ChunkDetails: []ChunkDiag{
			{ChunkIdx: 0, ExpectedSymbols: 256, ReceivedSymbols: 256, Recovered: false, Decoded: true, LastPacketUnixNano: 1765861200000000000},
			{ChunkIdx: 1, ExpectedSymbols: 256, ReceivedSymbols: 270, Recovered: true, Decoded: true, LastPacketUnixNano: 1765861200100000000},
		},
		Detail: "decoded via RaptorQ",
	}
}

func TestLoggerAppendReloadAndVerify(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")

	logger, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	e1, err := logger.Log(sampleEntry(101, "alpha.bin"))
	if err != nil {
		t.Fatalf("Log e1: %v", err)
	}
	if e1.Seq != 1 || e1.PrevHash != GenesisPrevHash || len(e1.EntryHash) != 64 {
		t.Fatalf("unexpected e1 header: %+v", e1)
	}

	e2, err := logger.Log(sampleEntry(102, "beta.bin"))
	if err != nil {
		t.Fatalf("Log e2: %v", err)
	}
	if e2.Seq != 2 || e2.PrevHash != e1.EntryHash {
		t.Fatalf("unexpected e2 linkage: %+v", e2)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reload from tail and append e3
	reloaded, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger reload: %v", err)
	}
	if reloaded.LastSeq() != 2 || reloaded.LastHash() != e2.EntryHash {
		t.Fatalf("reload tail mismatch: seq=%d hash=%s", reloaded.LastSeq(), reloaded.LastHash())
	}
	e3, err := reloaded.Log(sampleEntry(103, "gamma.bin"))
	if err != nil {
		t.Fatalf("Log e3: %v", err)
	}
	if e3.Seq != 3 || e3.PrevHash != e2.EntryHash {
		t.Fatalf("unexpected e3 linkage: %+v", e3)
	}
	_ = reloaded.Close()

	// Verify full chain
	res, err := VerifyLog(logPath)
	if err != nil {
		t.Fatalf("VerifyLog: %v", err)
	}
	if !res.Valid || res.TotalEntries != 3 || res.FirstSeq != 1 || res.LastSeq != 3 || res.LastHash != e3.EntryHash {
		t.Fatalf("VerifyLog unexpected result: %+v", res)
	}
	if res.TotalChunks != 6 || res.ChunksDone != 6 || res.ChunksRecovered != 3 || res.ChunkDiagCount != 6 {
		t.Fatalf("unexpected chunk stats: %+v", res)
	}

	// ReadEntries tests
	all, err := ReadEntries(logPath, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("ReadEntries(0): len=%d err=%v", len(all), err)
	}
	tail2, err := ReadEntries(logPath, 2)
	if err != nil || len(tail2) != 2 || tail2[0].Seq != 2 || tail2[1].Seq != 3 {
		t.Fatalf("ReadEntries(2): got=%+v err=%v", tail2, err)
	}
}

func buildLogWithEntries(t *testing.T, count int) (string, []string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "chain.jsonl")
	logger, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	for i := 0; i < count; i++ {
		if _, err := logger.Log(sampleEntry(uint32(200+i), string(rune('a'+i))+".dat")); err != nil {
			t.Fatalf("Log %d: %v", i, err)
		}
	}
	_ = logger.Close()

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return logPath, lines
}

func TestTamperDetection(t *testing.T) {
	logPath, lines := buildLogWithEntries(t, 4)

	// Tamper entry at index 1 (seq 2)
	var e AuditEntry
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	e.FileName = "tampered.dat"
	e.ChunkDetails[0].ReceivedSymbols = 999
	mod, _ := json.Marshal(e)
	lines[1] = string(mod)

	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	res, err := VerifyLog(logPath)
	if err != nil {
		t.Fatalf("VerifyLog: %v", err)
	}
	if res.Valid {
		t.Fatal("expected VerifyLog to detect tamper")
	}
	found := false
	for _, ve := range res.Errors {
		if ve.Index == 1 && ve.Seq == 2 && ve.Kind == "hash_mismatch" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected hash_mismatch at index 1 seq 2, got %+v", res.Errors)
	}
}

func TestDeletionDetection(t *testing.T) {
	t.Run("delete middle entry", func(t *testing.T) {
		logPath, lines := buildLogWithEntries(t, 4)
		// Delete index 1 (seq 2)
		deleted := append([]string{lines[0]}, lines[2:]...)
		if err := os.WriteFile(logPath, []byte(strings.Join(deleted, "\n")+"\n"), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		res, err := VerifyLog(logPath)
		if err != nil {
			t.Fatalf("VerifyLog: %v", err)
		}
		if res.Valid {
			t.Fatal("expected VerifyLog to fail on middle deletion")
		}
		hasSeqMismatch := false
		hasChainBreak := false
		for _, ve := range res.Errors {
			if ve.Index == 1 && ve.Seq == 3 && ve.Kind == "seq_mismatch" {
				hasSeqMismatch = true
			}
			if ve.Index == 1 && ve.Seq == 3 && ve.Kind == "chain_break" {
				hasChainBreak = true
			}
		}
		if !hasSeqMismatch || !hasChainBreak {
			t.Fatalf("expected seq_mismatch and chain_break at index 1 seq 3, got %+v", res.Errors)
		}
	})

	t.Run("delete head entry", func(t *testing.T) {
		logPath, lines := buildLogWithEntries(t, 3)
		deleted := lines[1:]
		if err := os.WriteFile(logPath, []byte(strings.Join(deleted, "\n")+"\n"), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		res, err := VerifyLog(logPath)
		if err != nil {
			t.Fatalf("VerifyLog: %v", err)
		}
		if res.Valid {
			t.Fatal("expected VerifyLog to fail on head deletion")
		}
		hasGenesis := false
		for _, ve := range res.Errors {
			if ve.Index == 0 && ve.Seq == 2 && ve.Kind == "genesis_mismatch" {
				hasGenesis = true
			}
		}
		if !hasGenesis {
			t.Fatalf("expected genesis_mismatch at index 0 seq 2, got %+v", res.Errors)
		}
	})
}

func TestReorderDetection(t *testing.T) {
	logPath, lines := buildLogWithEntries(t, 4)
	// Swap index 1 (seq 2) and index 2 (seq 3)
	lines[1], lines[2] = lines[2], lines[1]
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	res, err := VerifyLog(logPath)
	if err != nil {
		t.Fatalf("VerifyLog: %v", err)
	}
	if res.Valid {
		t.Fatal("expected VerifyLog to fail on reordered entries")
	}
	if len(res.Errors) == 0 {
		t.Fatal("expected non-empty errors for reordered entries")
	}
	sawIdx1 := false
	sawIdx2 := false
	for _, ve := range res.Errors {
		if ve.Index == 1 && ve.Seq == 3 && ve.Kind == "seq_mismatch" {
			sawIdx1 = true
		}
		if ve.Index == 2 && ve.Seq == 2 && ve.Kind == "seq_mismatch" {
			sawIdx2 = true
		}
	}
	if !sawIdx1 || !sawIdx2 {
		t.Fatalf("expected reorder errors at indices 1 and 2, got %+v", res.Errors)
	}
}

func TestConcurrentLogging(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "concurrent.jsonl")
	logger, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer logger.Close()

	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				if _, err := logger.Log(sampleEntry(uint32(id*100+j), "concurrent.bin")); err != nil {
					t.Errorf("concurrent Log: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()

	res, err := VerifyLog(logPath)
	if err != nil {
		t.Fatalf("VerifyLog: %v", err)
	}
	if !res.Valid || res.TotalEntries != workers*perWorker {
		t.Fatalf("concurrent log verification failed: %+v", res)
	}
}
