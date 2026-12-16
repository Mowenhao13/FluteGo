package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	flutecrypto "FluteGo/pkg/crypto"
)

// GenesisPrevHash is the 64-zero SM3 anchor used as PrevHash for Seq=1.
const GenesisPrevHash = "0000000000000000000000000000000000000000000000000000000000000000"

const maxScanLineBytes = 16 * 1024 * 1024

// ChunkDiag records per-chunk reception and FEC recovery diagnostics.
type ChunkDiag struct {
	ChunkIdx           uint32 `json:"chunkIdx"`
	ExpectedSymbols    uint16 `json:"expectedSymbols"`
	ReceivedSymbols    int    `json:"receivedSymbols"`
	Recovered          bool   `json:"recovered"`
	Decoded            bool   `json:"decoded"`
	LastPacketUnixNano int64  `json:"lastPacketUnixNano"`
}

// AuditEntry represents one immutable record in the zero-feedback hash-chained JSONL audit log.
type AuditEntry struct {
	Seq             uint64      `json:"seq"`
	Timestamp       string      `json:"timestamp"`
	Role            string      `json:"role"`
	EventType       string      `json:"eventType"`
	FdtID           uint8       `json:"fdtId"`
	TOI             uint32      `json:"toi"`
	FileName        string      `json:"fileName"`
	FileSize        uint64      `json:"fileSize"`
	SM3             string      `json:"sm3"`
	Encrypted       bool        `json:"encrypted"`
	SigVerified     string      `json:"sigVerified"`
	Priority        string      `json:"priority"`
	ChunksTotal     uint32      `json:"chunksTotal"`
	ChunksDone      uint32      `json:"chunksDone"`
	ChunksRecovered uint32      `json:"chunksRecovered"`
	LastPacketTime  string      `json:"lastPacketTime"`
	ChunkDetails    []ChunkDiag `json:"chunkDetails,omitempty"`
	Detail          string      `json:"detail"`
	PrevHash        string      `json:"prevHash"`
	EntryHash       string      `json:"entryHash"`
}

// canonicalEntry mirrors AuditEntry without EntryHash so canonical JSON never includes EntryHash.
type canonicalEntry struct {
	Seq             uint64      `json:"seq"`
	Timestamp       string      `json:"timestamp"`
	Role            string      `json:"role"`
	EventType       string      `json:"eventType"`
	FdtID           uint8       `json:"fdtId"`
	TOI             uint32      `json:"toi"`
	FileName        string      `json:"fileName"`
	FileSize        uint64      `json:"fileSize"`
	SM3             string      `json:"sm3"`
	Encrypted       bool        `json:"encrypted"`
	SigVerified     string      `json:"sigVerified"`
	Priority        string      `json:"priority"`
	ChunksTotal     uint32      `json:"chunksTotal"`
	ChunksDone      uint32      `json:"chunksDone"`
	ChunksRecovered uint32      `json:"chunksRecovered"`
	LastPacketTime  string      `json:"lastPacketTime"`
	ChunkDetails    []ChunkDiag `json:"chunkDetails,omitempty"`
	Detail          string      `json:"detail"`
	PrevHash        string      `json:"prevHash"`
}

// ComputeEntryHash computes SM3(canonical JSON without EntryHash) for e.
func ComputeEntryHash(e AuditEntry) (string, error) {
	c := canonicalEntry{
		Seq:             e.Seq,
		Timestamp:       e.Timestamp,
		Role:            e.Role,
		EventType:       e.EventType,
		FdtID:           e.FdtID,
		TOI:             e.TOI,
		FileName:        e.FileName,
		FileSize:        e.FileSize,
		SM3:             e.SM3,
		Encrypted:       e.Encrypted,
		SigVerified:     e.SigVerified,
		Priority:        e.Priority,
		ChunksTotal:     e.ChunksTotal,
		ChunksDone:      e.ChunksDone,
		ChunksRecovered: e.ChunksRecovered,
		LastPacketTime:  e.LastPacketTime,
		ChunkDetails:    e.ChunkDetails,
		Detail:          e.Detail,
		PrevHash:        e.PrevHash,
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("audit: marshal canonical entry: %w", err)
	}
	return flutecrypto.SM3Bytes(raw), nil
}

// Logger is a thread-safe JSONL audit writer maintaining a hash chain across restarts.
type Logger struct {
	mu       sync.Mutex
	path     string
	file     *os.File
	seq      uint64
	lastHash string
	closed   bool
}

// NewLogger opens or creates a JSONL audit log at path.
// If the file already has entries, it resumes Seq and PrevHash from the tail entry.
func NewLogger(path string) (*Logger, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("audit: empty log path")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("audit: create log dir: %w", err)
		}
	}

	seq := uint64(0)
	lastHash := GenesisPrevHash

	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		entries, err := ReadEntries(path, 0)
		if err != nil {
			return nil, fmt.Errorf("audit: resume from existing log: %w", err)
		}
		if len(entries) > 0 {
			tail := entries[len(entries)-1]
			if tail.EntryHash == "" {
				return nil, errors.New("audit: existing tail entry has empty entryHash")
			}
			seq = tail.Seq
			lastHash = tail.EntryHash
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("audit: stat log: %w", err)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("audit: open log file: %w", err)
	}

	return &Logger{
		path:     path,
		file:     f,
		seq:      seq,
		lastHash: lastHash,
	}, nil
}

// Log appends an AuditEntry to the JSONL log, populating Seq, Timestamp (if empty),
// PrevHash, and EntryHash automatically under the logger mutex.
func (l *Logger) Log(entry AuditEntry) (AuditEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed || l.file == nil {
		return AuditEntry{}, errors.New("audit: logger is closed")
	}

	entry.Seq = l.seq + 1
	if entry.Timestamp == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	entry.PrevHash = l.lastHash

	hash, err := ComputeEntryHash(entry)
	if err != nil {
		return AuditEntry{}, err
	}
	entry.EntryHash = hash

	line, err := json.Marshal(entry)
	if err != nil {
		return AuditEntry{}, fmt.Errorf("audit: marshal entry: %w", err)
	}
	line = append(line, '\n')

	if _, err := l.file.Write(line); err != nil {
		return AuditEntry{}, fmt.Errorf("audit: write entry: %w", err)
	}
	if err := l.file.Sync(); err != nil {
		return AuditEntry{}, fmt.Errorf("audit: sync log: %w", err)
	}

	l.seq = entry.Seq
	l.lastHash = entry.EntryHash
	return entry, nil
}

// Close closes the underlying log file. Calling Close multiple times is safe.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		return err
	}
	return nil
}

// Path returns the log file path.
func (l *Logger) Path() string {
	return l.path
}

// LastSeq returns the sequence number of the most recently written entry (0 if empty).
func (l *Logger) LastSeq() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq
}

// LastHash returns the current chain tip hash (GenesisPrevHash if empty).
func (l *Logger) LastHash() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastHash
}

// VerifyError describes a single integrity violation detected in the audit chain.
type VerifyError struct {
	Line     int    `json:"line"`
	Index    int    `json:"index"`
	Seq      uint64 `json:"seq"`
	Kind     string `json:"kind"` // "parse_error", "genesis_mismatch", "seq_mismatch", "chain_break", "hash_mismatch"
	Message  string `json:"message"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// VerifyResult summarizes chain verification and chunk diagnostics for an audit log.
type VerifyResult struct {
	LogPath          string        `json:"logPath"`
	Valid            bool          `json:"valid"`
	TotalEntries     int           `json:"totalEntries"`
	FirstSeq         uint64        `json:"firstSeq"`
	LastSeq          uint64        `json:"lastSeq"`
	LastHash         string        `json:"lastHash"`
	TotalChunks      uint64        `json:"totalChunks"`
	ChunksDone       uint64        `json:"chunksDone"`
	ChunksRecovered  uint64        `json:"chunksRecovered"`
	ChunkDiagEntries int           `json:"chunkDiagEntries"`
	ChunkDiagCount   int           `json:"chunkDiagCount"`
	UnrecoveredChunks int          `json:"unrecoveredChunks"`
	Errors           []VerifyError `json:"errors,omitempty"`
}

// ReadEntries reads AuditEntry records from the JSONL file at path.
// If limit > 0, it returns at most the last limit entries in chronological order;
// if limit <= 0, all entries are returned.
func ReadEntries(path string, limit int) ([]AuditEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxScanLineBytes)

	var entries []AuditEntry
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var entry AuditEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, fmt.Errorf("audit: invalid JSON at line %d: %w", lineNum, err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("audit: scan log: %w", err)
	}

	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries, nil
}

// VerifyLog validates genesis PrevHash, strictly sequential Seq numbers,
// PrevHash->EntryHash chain linkage, and recomputes SM3 EntryHash for every record.
func VerifyLog(path string) (*VerifyResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	res := &VerifyResult{
		LogPath:  path,
		Valid:    true,
		LastHash: GenesisPrevHash,
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxScanLineBytes)

	lineNum := 0
	idx := 0
	var prevEntry *AuditEntry

	for scanner.Scan() {
		lineNum++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}

		var entry AuditEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			res.Valid = false
			res.Errors = append(res.Errors, VerifyError{
				Line:    lineNum,
				Index:   idx,
				Kind:    "parse_error",
				Message: fmt.Sprintf("failed to parse JSON: %v", err),
			})
			idx++
			prevEntry = nil
			continue
		}

		if res.TotalEntries == 0 {
			res.FirstSeq = entry.Seq
		}
		res.TotalEntries++
		res.LastSeq = entry.Seq
		res.LastHash = entry.EntryHash

		// Aggregate chunk diagnostics
		res.TotalChunks += uint64(entry.ChunksTotal)
		res.ChunksDone += uint64(entry.ChunksDone)
		res.ChunksRecovered += uint64(entry.ChunksRecovered)
		if entry.ChunksTotal > entry.ChunksDone {
			res.UnrecoveredChunks += int(entry.ChunksTotal - entry.ChunksDone)
		}
		if len(entry.ChunkDetails) > 0 {
			res.ChunkDiagEntries++
			res.ChunkDiagCount += len(entry.ChunkDetails)
		}

		if idx == 0 {
			if entry.Seq != 1 {
				res.Valid = false
				res.Errors = append(res.Errors, VerifyError{
					Line:     lineNum,
					Index:    idx,
					Seq:      entry.Seq,
					Kind:     "seq_mismatch",
					Message:  fmt.Sprintf("genesis entry must have seq=1, got %d (possible head deletion)", entry.Seq),
					Expected: "1",
					Actual:   fmt.Sprintf("%d", entry.Seq),
				})
			}
			if entry.PrevHash != GenesisPrevHash {
				res.Valid = false
				res.Errors = append(res.Errors, VerifyError{
					Line:     lineNum,
					Index:    idx,
					Seq:      entry.Seq,
					Kind:     "genesis_mismatch",
					Message:  "genesis entry PrevHash does not match all-zero anchor (possible head deletion or tampering)",
					Expected: GenesisPrevHash,
					Actual:   entry.PrevHash,
				})
			}
		} else if prevEntry != nil {
			expectedSeq := prevEntry.Seq + 1
			if entry.Seq != expectedSeq {
				res.Valid = false
				res.Errors = append(res.Errors, VerifyError{
					Line:     lineNum,
					Index:    idx,
					Seq:      entry.Seq,
					Kind:     "seq_mismatch",
					Message:  fmt.Sprintf("non-sequential seq at index %d: expected %d, got %d (possible deletion or reordering)", idx, expectedSeq, entry.Seq),
					Expected: fmt.Sprintf("%d", expectedSeq),
					Actual:   fmt.Sprintf("%d", entry.Seq),
				})
			}
			if entry.PrevHash != prevEntry.EntryHash {
				res.Valid = false
				res.Errors = append(res.Errors, VerifyError{
					Line:     lineNum,
					Index:    idx,
					Seq:      entry.Seq,
					Kind:     "chain_break",
					Message:  fmt.Sprintf("PrevHash mismatch at index %d (seq %d): chain broken", idx, entry.Seq),
					Expected: prevEntry.EntryHash,
					Actual:   entry.PrevHash,
				})
			}
		}

		computed, err := ComputeEntryHash(entry)
		if err != nil {
			res.Valid = false
			res.Errors = append(res.Errors, VerifyError{
				Line:    lineNum,
				Index:   idx,
				Seq:     entry.Seq,
				Kind:    "hash_mismatch",
				Message: fmt.Sprintf("failed to compute EntryHash: %v", err),
			})
		} else if entry.EntryHash != computed {
			res.Valid = false
			res.Errors = append(res.Errors, VerifyError{
				Line:     lineNum,
				Index:    idx,
				Seq:      entry.Seq,
				Kind:     "hash_mismatch",
				Message:  fmt.Sprintf("EntryHash mismatch at index %d (seq %d): record was tampered", idx, entry.Seq),
				Expected: computed,
				Actual:   entry.EntryHash,
			})
		}

		entryCopy := entry
		prevEntry = &entryCopy
		idx++
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("audit: scan log: %w", err)
	}

	return res, nil
}
