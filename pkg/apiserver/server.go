package apiserver

import (
	"FluteGo/pkg/metrics"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// Allow all origins for local / LAN use.
	CheckOrigin: func(r *http.Request) bool { return true },
}

// SendRequest describes parameters for an extended file send request.
type SendRequest struct {
	FileName        string
	Data            io.Reader
	FECType         string
	RedundancyRatio float64
	Priority        string // "high" | "medium" | "low"
	Encrypt         bool
	SM4KeyHex       string
}

// RedundancyCalcRequest is the payload for POST /api/redundancy/calc.
type RedundancyCalcRequest struct {
	FileSize       int64   `json:"fileSize"`
	LossRate       float64 `json:"lossRate"`
	TargetFailProb float64 `json:"targetFailProb"`
	SymbolSize     int     `json:"symbolSize"`
	ChunkSymbols   int     `json:"chunkSymbols"`
	ActualRatio    float64 `json:"actualRatio"`
}

// RedundancyCalcResponse is returned by POST /api/redundancy/calc.
type RedundancyCalcResponse struct {
	RecommendedRatio float64 `json:"recommendedRatio"`
	RecommendedPct   float64 `json:"recommendedPct"`
	SourceSymbols    int     `json:"sourceSymbols"`
	MinSymbols       int     `json:"minSymbols"`
	RepairSymbols    int     `json:"repairSymbols"`
	AchievedFailProb float64 `json:"achievedFailProb"`
	ActualRatio      float64 `json:"actualRatio"`
	WasteRatio       float64 `json:"wasteRatio"`
	WastePct         float64 `json:"wastePct"`
	WasteBytes       int64   `json:"wasteBytes"`
	UnderProvisioned bool    `json:"underProvisioned"`
	Notes            string  `json:"notes,omitempty"`
}

// AuditEntry represents a single hash-chained audit log record.
type AuditEntry struct {
	Index     int    `json:"index"`
	Timestamp string `json:"timestamp"`
	Event     string `json:"event"`
	FdtID     uint8  `json:"fdtId,omitempty"`
	FileName  string `json:"fileName,omitempty"`
	Detail    string `json:"detail"`
	PrevHash  string `json:"prevHash"`
	Hash      string `json:"hash"`
}

// AuditLogsResponse is returned by GET /api/audit.
type AuditLogsResponse struct {
	ChainValid    bool         `json:"chainValid"`
	TotalEntries  int          `json:"totalEntries"`
	TamperedIndex int          `json:"tamperedIndex"`
	Entries       []AuditEntry `json:"entries"`
}

// ChunkDiagnostic describes per-chunk reception and FEC recovery details.
type ChunkDiagnostic struct {
	ChunkIndex      uint32 `json:"chunkIndex"`
	SymbolsReceived uint32 `json:"symbolsReceived"`
	SymbolsNeeded   uint32 `json:"symbolsNeeded"`
	RepairUsed      uint32 `json:"repairUsed"`
	Status          string `json:"status"` // "pending"|"receiving"|"decoded"|"recovered"|"failed"
}

// TransferDiagnostics contains chunk-level diagnostics for one transfer.
type TransferDiagnostics struct {
	FdtID           uint8             `json:"fdtId"`
	FileName        string            `json:"fileName"`
	Status          string            `json:"status"`
	ChunksDone      uint32            `json:"chunksDone"`
	ChunksTotal     uint32            `json:"chunksTotal"`
	ChunksRecovered uint32            `json:"chunksRecovered"`
	LastPacketTime  string            `json:"lastPacketTime"`
	SigVerified     string            `json:"sigVerified"`
	SM3             string                 `json:"sm3"`
	Encrypted       bool                   `json:"encrypted"`
	Profile         *metrics.ProfileReport `json:"profile,omitempty"`
	Chunks          []ChunkDiagnostic      `json:"chunks"`
}

// DiagnosticsResponse is returned by GET /api/diagnostics.
type DiagnosticsResponse struct {
	Transfers []TransferDiagnostics `json:"transfers"`
}

// SecurityConfig represents masked SM4/SM2 security settings (never exposing private keys).
type SecurityConfig struct {
	SM4Enabled     bool   `json:"sm4Enabled"`
	SM4KeyMask     string `json:"sm4KeyMask"`
	SM4KeySet      bool   `json:"sm4KeySet"`
	SM2SignEnabled bool   `json:"sm2SignEnabled"`
	SM2VerifyMode  string `json:"sm2VerifyMode"` // "off"|"optional"|"strict"
	SM2KeyID       string `json:"sm2KeyId,omitempty"`
	SM2PublicKey   string `json:"sm2PublicKey,omitempty"`
}

// SecurityConfigUpdate is the payload for POST /api/security.
type SecurityConfigUpdate struct {
	SM4Enabled     *bool   `json:"sm4Enabled,omitempty"`
	SM4KeyHex      *string `json:"sm4KeyHex,omitempty"`
	SM2SignEnabled *bool   `json:"sm2SignEnabled,omitempty"`
	SM2VerifyMode  *string `json:"sm2VerifyMode,omitempty"`
}

// Server is the HTTP + WebSocket API server.
type Server struct {
	port     int
	mode     string // "sender" | "receiver"
	destIP   string
	filePort int
	state    *StateStore
	hub      *Hub

	sendFn            func(fileName string, data io.Reader, fecType string, redundancyRatio float64) (uint8, error)
	sendExFn          func(SendRequest) (uint8, error)
	setSaveDirFn      func(dir string) error
	setDestFn         func(ip string) error
	uploadDir         string
	staticContent     []byte
	browseDirFn       func() (string, error)
	redundancyCalcFn  func(RedundancyCalcRequest) (RedundancyCalcResponse, error)
	auditLogsFn       func() (AuditLogsResponse, error)
	diagnosticsFn     func(fdtID *uint8) (DiagnosticsResponse, error)
	getSecurityCfgFn  func() (SecurityConfig, error)
	setSecurityCfgFn  func(SecurityConfigUpdate) (SecurityConfig, error)

	mu                  sync.RWMutex
	recvReady           bool
	saveDir             string
	sendRedundancyRatio float64
	securityCfg         SecurityConfig
}

// New creates a new Server with the given port and mode ("sender"|"receiver").
func New(port int, mode string) *Server {
	hub := NewHub()
	return &Server{
		port:     port,
		mode:     mode,
		filePort: 3400, // default unified port; override with WithFilePort
		hub:      hub,
		state:    newStateStore(hub),
		securityCfg: SecurityConfig{
			SM2VerifyMode: "optional",
		},
	}
}

// WithDestIP sets the destination IP address returned by /api/status.
func (s *Server) WithDestIP(ip string) *Server {
	s.destIP = ip
	return s
}

// WithFilePort sets the base file port returned by /api/status.
func (s *Server) WithFilePort(port int) *Server {
	s.filePort = port
	return s
}

// SetSendFunc registers the function called by POST /api/send.
func (s *Server) SetSendFunc(fn func(string, io.Reader, string, float64) (uint8, error)) *Server {
	s.sendFn = fn
	return s
}

// SetSendExFunc registers the extended function called by POST /api/send.
// If set, /api/send calls it instead of sendFn.
func (s *Server) SetSendExFunc(fn func(SendRequest) (uint8, error)) *Server {
	s.sendExFn = fn
	return s
}

// SetRedundancyCalcFunc registers a custom redundancy calculator for POST /api/redundancy/calc.
func (s *Server) SetRedundancyCalcFunc(fn func(RedundancyCalcRequest) (RedundancyCalcResponse, error)) *Server {
	s.redundancyCalcFn = fn
	return s
}

// SetAuditLogsFunc registers the provider for GET /api/audit.
func (s *Server) SetAuditLogsFunc(fn func() (AuditLogsResponse, error)) *Server {
	s.auditLogsFn = fn
	return s
}

// SetDiagnosticsFunc registers the provider for GET /api/diagnostics.
func (s *Server) SetDiagnosticsFunc(fn func(fdtID *uint8) (DiagnosticsResponse, error)) *Server {
	s.diagnosticsFn = fn
	return s
}

// SetSecurityConfigFunc registers get/set hooks for GET/POST /api/security.
func (s *Server) SetSecurityConfigFunc(
	getFn func() (SecurityConfig, error),
	setFn func(SecurityConfigUpdate) (SecurityConfig, error),
) *Server {
	s.getSecurityCfgFn = getFn
	s.setSecurityCfgFn = setFn
	return s
}

// WithUploadDir sets the server-side directory for uploaded files.
func (s *Server) WithUploadDir(dir string) *Server {
	s.uploadDir = dir
	return s
}

// SetSaveDirFunc registers the function called by POST /api/receive/set-dir.
func (s *Server) SetSaveDirFunc(fn func(string) error) *Server {
	s.setSaveDirFn = fn
	return s
}

// SetDestFunc registers the function called by POST /api/sender/set-dest.
func (s *Server) SetDestFunc(fn func(string) error) *Server {
	s.setDestFn = fn
	return s
}

// WithStaticContent sets the HTML content served at GET /.
func (s *Server) WithStaticContent(content []byte) *Server {
	s.staticContent = content
	return s
}

// SetBrowseDirFunc registers the function called by POST /api/receiver/browse-dir.
func (s *Server) SetBrowseDirFunc(fn func() (string, error)) *Server {
	s.browseDirFn = fn
	return s
}

// SetReceiverReady sets whether the receiver subsystem is ready.
func (s *Server) SetReceiverReady(v bool) {
	s.mu.Lock()
	s.recvReady = v
	s.mu.Unlock()
}

// WithSaveDir sets the initial save directory shown in /api/status.
func (s *Server) WithSaveDir(dir string) *Server {
	s.mu.Lock()
	s.saveDir = dir
	s.mu.Unlock()
	return s
}

// WithSendRedundancyRatio sets the default redundancy ratio returned by /api/status.
func (s *Server) WithSendRedundancyRatio(ratio float64) *Server {
	s.mu.Lock()
	s.sendRedundancyRatio = ratio
	s.mu.Unlock()
	return s
}

// State returns the StateStore used to register and update transfer records.
func (s *Server) State() *StateStore {
	return s.state
}

// withCORS wraps an HTTP handler to add CORS headers for file:// and cross-origin access.
func withCORS(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
	}
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	if len(s.staticContent) > 0 {
		mux.HandleFunc("/", s.handleStatic)
	}
	mux.HandleFunc("/api/status",              withCORS(s.handleStatus))
	mux.HandleFunc("/api/transfers",           withCORS(s.handleTransfers))
	mux.HandleFunc("/api/send",                withCORS(s.handleSend))
	mux.HandleFunc("/api/receive/set-dir",     withCORS(s.handleSetDir))
	mux.HandleFunc("/api/sender/set-dest",     withCORS(s.handleSetDest))
	mux.HandleFunc("/api/receiver/browse-dir", withCORS(s.handleBrowseDir))
	mux.HandleFunc("/api/redundancy/calc",     withCORS(s.handleRedundancyCalc))
	mux.HandleFunc("/api/audit",               withCORS(s.handleAudit))
	mux.HandleFunc("/api/diagnostics",         withCORS(s.handleDiagnostics))
	mux.HandleFunc("/api/security",            withCORS(s.handleSecurity))
	mux.HandleFunc("/ws", s.handleWS) // WS does not need CORS header
	return mux
}

// Start registers HTTP routes and serves until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	go s.hub.Run()

	srv := &http.Server{
		Addr:    fmt.Sprintf(":%d", s.port),
		Handler: s.handler(),
	}

	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background()) //nolint:errcheck
	}()

	log.Printf("[apiserver] listening on :%d (mode=%s)", s.port, s.mode)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.RLock()
	recvReady := s.recvReady
	saveDir := s.saveDir
	ratio := s.sendRedundancyRatio
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
		"mode":                s.mode,
		"destIP":              s.destIP,
		"filePort":            s.filePort,
		"apiVersion":          "1",
		"receiverReady":       recvReady,
		"saveDir":             saveDir,
		"sendRedundancyRatio": ratio,
	})
}

func (s *Server) handleTransfers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.state.Snapshot()) //nolint:errcheck
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sendExFn == nil && s.sendFn == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		w.Write([]byte(`{"error":"send not available in this mode"}`)) //nolint:errcheck
		return
	}

	if err := r.ParseMultipartForm(512 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing file field: "+err.Error())
		return
	}
	defer file.Close()

	fecType := r.FormValue("fecType")
	if fecType == "" {
		fecType = "RaptorQ" // 默认使用 RaptorQ，抗丢包能力更强
	}

	// 读取前端传入的冗余率，若未提供则使用默认值
	redundancyRatio := 1.15
	if v := r.FormValue("redundancyRatio"); v != "" {
		if parsed, err := strconv.ParseFloat(v, 64); err == nil && parsed > 0 {
			redundancyRatio = parsed
		}
	}

	priority := strings.ToLower(strings.TrimSpace(r.FormValue("priority")))
	switch priority {
	case "high", "medium", "low":
	default:
		priority = "medium"
	}

	encVal := strings.TrimSpace(r.FormValue("encrypt"))
	encrypt := strings.EqualFold(encVal, "true") || encVal == "1" || strings.EqualFold(encVal, "on")

	sm4KeyHex := strings.TrimSpace(r.FormValue("sm4Key"))
	if sm4KeyHex == "" {
		sm4KeyHex = strings.TrimSpace(r.FormValue("sm4KeyHex"))
	}

	var fdtID uint8
	if s.sendExFn != nil {
		fdtID, err = s.sendExFn(SendRequest{
			FileName:        header.Filename,
			Data:            file,
			FECType:         fecType,
			RedundancyRatio: redundancyRatio,
			Priority:        priority,
			Encrypt:         encrypt,
			SM4KeyHex:       sm4KeyHex,
		})
	} else {
		fdtID, err = s.sendFn(header.Filename, file, fecType, redundancyRatio)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"fdtId":     fdtID,
		"fileName":  header.Filename,
		"priority":  priority,
		"encrypted": encrypt,
	})
}

func (s *Server) handleSetDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.setSaveDirFn == nil {
		http.Error(w, `{"error":"set-dir not available in this mode"}`, http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		SaveDir string `json:"saveDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON: " + err.Error()}) //nolint:errcheck
		return
	}
	if body.SaveDir == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "saveDir is required"}) //nolint:errcheck
		return
	}

	// Ensure saveDir ends with a slash
	saveDir := body.SaveDir
	if saveDir != "" && saveDir[len(saveDir)-1] != '/' {
		saveDir += "/"
	}

	if err := s.setSaveDirFn(saveDir); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}) //nolint:errcheck
		return
	}

	// Update the cached saveDir for /api/status
	s.mu.Lock()
	s.saveDir = saveDir
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"saveDir": saveDir}) //nolint:errcheck
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(s.staticContent) //nolint:errcheck
}

func (s *Server) handleBrowseDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.browseDirFn == nil {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	dir, err := s.browseDirFn()
	if err != nil {
		// zenity.ErrCanceled or any error → 204 (no selection)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"dir": dir}) //nolint:errcheck
}

func (s *Server) handleSetDest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.setDestFn == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(map[string]string{"error": "set-dest not available in this mode"}) //nolint:errcheck
		return
	}

	var body struct {
		DestIP string `json:"destIP"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON: " + err.Error()}) //nolint:errcheck
		return
	}
	if body.DestIP == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "destIP is required"}) //nolint:errcheck
		return
	}

	if err := s.setDestFn(body.DestIP); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}) //nolint:errcheck
		return
	}

	// Update the cached destIP for /api/status
	s.mu.Lock()
	s.destIP = body.DestIP
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"destIP": body.DestIP}) //nolint:errcheck
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[apiserver] ws upgrade failed: %v", err)
		return
	}

	client := &Client{
		hub:  s.hub,
		conn: conn,
		send: make(chan []byte, 256),
	}
	s.hub.register <- client

	// Send full snapshot immediately on connect.
	if msg := encodeWSMsg("snapshot", s.state.Snapshot()); msg != nil {
		client.send <- msg
	}

	go client.writePump()

	// Read loop: drain incoming frames and detect disconnection.
	go func() {
		defer func() {
			s.hub.unregister <- client
			conn.Close()
		}()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload) //nolint:errcheck
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleRedundancyCalc(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req RedundancyCalcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.LossRate < 0 || req.LossRate >= 1 {
		writeJSONError(w, http.StatusBadRequest, "lossRate must be in [0, 1)")
		return
	}
	if req.FileSize <= 0 {
		writeJSONError(w, http.StatusBadRequest, "fileSize must be > 0")
		return
	}
	if req.TargetFailProb <= 0 || req.TargetFailProb >= 1 {
		req.TargetFailProb = 1e-6
	}
	if req.SymbolSize <= 0 {
		req.SymbolSize = 1400
	}
	if req.ChunkSymbols <= 0 {
		req.ChunkSymbols = 1000
	}
	if req.ActualRatio <= 0 {
		s.mu.RLock()
		ratio := s.sendRedundancyRatio
		s.mu.RUnlock()
		if ratio > 0 {
			req.ActualRatio = ratio
		} else {
			req.ActualRatio = 1.15
		}
	}

	var resp RedundancyCalcResponse
	var err error
	if s.redundancyCalcFn != nil {
		resp, err = s.redundancyCalcFn(req)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		resp = defaultRedundancyCalc(req)
	}
	writeJSON(w, http.StatusOK, resp)
}

// defaultRedundancyCalc provides a self-contained binomial tail solver when
// no external pkg/redundancy hook is wired.
func defaultRedundancyCalc(req RedundancyCalcRequest) RedundancyCalcResponse {
	totalSymbols := int(math.Ceil(float64(req.FileSize) / float64(req.SymbolSize)))
	if totalSymbols < 1 {
		totalSymbols = 1
	}
	numChunks := (totalSymbols + req.ChunkSymbols - 1) / req.ChunkSymbols
	if numChunks < 1 {
		numChunks = 1
	}
	k := totalSymbols
	if k > req.ChunkSymbols {
		k = req.ChunkSymbols
	}

	pChunk := req.TargetFailProb / float64(numChunks)
	if pChunk < 1e-15 {
		pChunk = 1e-15
	}

	n := k
	achievedChunkProb := 0.0
	if req.LossRate > 0 {
		// Upper bound: generous margin above k / (1 - lossRate)
		maxN := int(math.Ceil(float64(k)/(1.0-req.LossRate)*2.0)) + 256
		if maxN < k+256 {
			maxN = k + 256
		}
		lo, hi := k, maxN
		for lo < hi {
			mid := lo + (hi-lo)/2
			if binomFailProb(mid, k, req.LossRate) <= pChunk {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		n = lo
		achievedChunkProb = binomFailProb(n, k, req.LossRate)
	}

	achievedFailProb := 1.0 - math.Pow(1.0-achievedChunkProb, float64(numChunks))
	if achievedFailProb < 0 {
		achievedFailProb = 0
	}

	recRatio := float64(n) / float64(k)
	recRatio = math.Round(recRatio*10000) / 10000
	recPct := math.Round((recRatio-1.0)*10000) / 100

	wasteRatio := req.ActualRatio - recRatio
	wastePct := math.Round(wasteRatio*10000) / 100
	wasteBytes := int64(math.Round(float64(req.FileSize) * wasteRatio))

	return RedundancyCalcResponse{
		RecommendedRatio: recRatio,
		RecommendedPct:   recPct,
		SourceSymbols:    k,
		MinSymbols:       n,
		RepairSymbols:    n - k,
		AchievedFailProb: achievedFailProb,
		ActualRatio:      req.ActualRatio,
		WasteRatio:       math.Round(wasteRatio*10000) / 10000,
		WastePct:         wastePct,
		WasteBytes:       wasteBytes,
		UnderProvisioned: req.ActualRatio < recRatio,
		Notes:            fmt.Sprintf("chunks=%d, k=%d symbols/chunk, symbolSize=%dB", numChunks, k, req.SymbolSize),
	}
}

// binomFailProb returns P(X < k) where X ~ Binomial(n, 1-lossRate).
func binomFailProb(n, k int, lossRate float64) float64 {
	if k <= 0 {
		return 0
	}
	if n < k {
		return 1
	}
	if lossRate <= 0 {
		return 0
	}
	if lossRate >= 1 {
		return 1
	}

	logQ := math.Log(1.0 - lossRate)
	logP := math.Log(lossRate)
	lgN1, _ := math.Lgamma(float64(n + 1))

	sum := 0.0
	for i := k - 1; i >= 0; i-- {
		lgI1, _ := math.Lgamma(float64(i + 1))
		lgNI1, _ := math.Lgamma(float64(n - i + 1))
		logPMF := lgN1 - lgI1 - lgNI1 + float64(i)*logQ + float64(n-i)*logP
		term := math.Exp(logPMF)
		sum += term
		if term < 1e-18 && term < sum*1e-15 {
			break
		}
	}
	if sum > 1 {
		return 1
	}
	return sum
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auditLogsFn == nil {
		writeJSON(w, http.StatusOK, AuditLogsResponse{
			ChainValid:    true,
			TotalEntries:  0,
			TamperedIndex: -1,
			Entries:       []AuditEntry{},
		})
		return
	}
	resp, err := s.auditLogsFn()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if resp.Entries == nil {
		resp.Entries = []AuditEntry{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var fdtIDPtr *uint8
	if raw := strings.TrimSpace(r.URL.Query().Get("fdtId")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 8)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid fdtId: "+err.Error())
			return
		}
		v := uint8(parsed)
		fdtIDPtr = &v
	}

	if s.diagnosticsFn != nil {
		resp, err := s.diagnosticsFn(fdtIDPtr)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if resp.Transfers == nil {
			resp.Transfers = []TransferDiagnostics{}
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Fallback: derive from StateStore snapshot.
	snap := s.state.Snapshot()
	transfers := make([]TransferDiagnostics, 0, len(snap))
	for _, rec := range snap {
		if fdtIDPtr != nil && rec.FdtID != *fdtIDPtr {
			continue
		}
		transfers = append(transfers, TransferDiagnostics{
			FdtID:           rec.FdtID,
			FileName:        rec.FileName,
			Status:          rec.Status,
			ChunksDone:      rec.ChunksDone,
			ChunksTotal:     rec.ChunksTotal,
			ChunksRecovered: rec.ChunksRecovered,
			LastPacketTime:  rec.LastPacketTime,
			SigVerified:     rec.SigVerified,
			SM3:             rec.SM3,
			Encrypted:       rec.Encrypted,
			Chunks:          []ChunkDiagnostic{},
		})
	}
	writeJSON(w, http.StatusOK, DiagnosticsResponse{Transfers: transfers})
}

func (s *Server) handleSecurity(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if s.getSecurityCfgFn != nil {
			cfg, err := s.getSecurityCfgFn()
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, cfg)
			return
		}
		s.mu.RLock()
		cfg := s.securityCfg
		s.mu.RUnlock()
		writeJSON(w, http.StatusOK, cfg)

	case http.MethodPost:
		var upd SecurityConfigUpdate
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if upd.SM2VerifyMode != nil {
			mode := strings.ToLower(strings.TrimSpace(*upd.SM2VerifyMode))
			switch mode {
			case "off", "optional", "strict":
				upd.SM2VerifyMode = &mode
			default:
				writeJSONError(w, http.StatusBadRequest, "sm2VerifyMode must be off, optional, or strict")
				return
			}
		}
		if s.setSecurityCfgFn != nil {
			cfg, err := s.setSecurityCfgFn(upd)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, cfg)
			return
		}

		s.mu.Lock()
		if upd.SM4Enabled != nil {
			s.securityCfg.SM4Enabled = *upd.SM4Enabled
		}
		if upd.SM4KeyHex != nil {
			trimmed := strings.TrimSpace(*upd.SM4KeyHex)
			if trimmed == "" {
				s.securityCfg.SM4KeyMask = ""
				s.securityCfg.SM4KeySet = false
			} else {
				s.securityCfg.SM4KeyMask = maskHexKey(trimmed)
				s.securityCfg.SM4KeySet = true
			}
		}
		if upd.SM2SignEnabled != nil {
			s.securityCfg.SM2SignEnabled = *upd.SM2SignEnabled
		}
		if upd.SM2VerifyMode != nil {
			s.securityCfg.SM2VerifyMode = *upd.SM2VerifyMode
		}
		cfg := s.securityCfg
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, cfg)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func maskHexKey(key string) string {
	if len(key) <= 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}
