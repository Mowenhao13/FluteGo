package apiserver

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStatusDefaultsAndLegacyCompatibility(t *testing.T) {
	srv := New(0, "sender").
		WithDestIP("192.168.1.50").
		WithSaveDir("/tmp/recv").
		WithSendRedundancyRatio(1.20).
		WithStaticContent([]byte("<html>ok</html>"))
	srv.SetReceiverReady(true)

	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var status map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status["mode"] != "sender" {
		t.Errorf("mode = %v, want sender", status["mode"])
	}
	if status["destIP"] != "192.168.1.50" {
		t.Errorf("destIP = %v, want 192.168.1.50", status["destIP"])
	}
	if int(status["filePort"].(float64)) != 3400 {
		t.Errorf("filePort = %v, want 3400", status["filePort"])
	}
	if status["receiverReady"] != true {
		t.Errorf("receiverReady = %v, want true", status["receiverReady"])
	}
}

func TestSendExAndLegacyFallback(t *testing.T) {
	t.Run("uses SetSendExFunc when set", func(t *testing.T) {
		var got SendRequest
		var gotBody string
		srv := New(0, "sender").SetSendExFunc(func(req SendRequest) (uint8, error) {
			got = req
			b, _ := io.ReadAll(req.Data)
			gotBody = string(b)
			return 7, nil
		})

		ts := httptest.NewServer(srv.handler())
		defer ts.Close()

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "payload.bin")
		fw.Write([]byte("hello-flute"))
		mw.WriteField("fecType", "RaptorQ")
		mw.WriteField("redundancyRatio", "1.25")
		mw.WriteField("priority", "high")
		mw.WriteField("encrypt", "true")
		mw.WriteField("sm4Key", "0123456789abcdef0123456789abcdef")
		mw.Close()

		resp, err := http.Post(ts.URL+"/api/send", mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatalf("POST /api/send failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		var out map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&out)
		if int(out["fdtId"].(float64)) != 7 {
			t.Errorf("fdtId = %v, want 7", out["fdtId"])
		}
		if got.FileName != "payload.bin" || gotBody != "hello-flute" {
			t.Errorf("unexpected file: %q / %q", got.FileName, gotBody)
		}
		if got.FECType != "RaptorQ" || got.RedundancyRatio != 1.25 {
			t.Errorf("unexpected fec/ratio: %s / %v", got.FECType, got.RedundancyRatio)
		}
		if got.Priority != "high" || !got.Encrypt || got.SM4KeyHex != "0123456789abcdef0123456789abcdef" {
			t.Errorf("unexpected extended fields: %+v", got)
		}
	})

	t.Run("falls back to SetSendFunc", func(t *testing.T) {
		var called bool
		srv := New(0, "sender").SetSendFunc(func(name string, r io.Reader, fec string, ratio float64) (uint8, error) {
			called = true
			if name != "legacy.txt" || fec != "NoCode" || ratio != 1.0 {
				t.Errorf("unexpected args: %s %s %v", name, fec, ratio)
			}
			return 3, nil
		})
		ts := httptest.NewServer(srv.handler())
		defer ts.Close()

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "legacy.txt")
		fw.Write([]byte("abc"))
		mw.WriteField("fecType", "NoCode")
		mw.WriteField("redundancyRatio", "1.00")
		mw.Close()

		resp, err := http.Post(ts.URL+"/api/send", mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatalf("POST /api/send failed: %v", err)
		}
		resp.Body.Close()
		if !called {
			t.Fatal("expected legacy sendFn to be called")
		}
	})
}

func TestRedundancyCalcFallbackAndHook(t *testing.T) {
	srv := New(0, "sender").WithSendRedundancyRatio(1.30)
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	// Fallback pure-Go calculation for 10% loss, 1e-6 target fail prob, 10MB file
	reqBody := `{"fileSize":10485760,"lossRate":0.10,"targetFailProb":1e-6,"actualRatio":1.30}`
	resp, err := http.Post(ts.URL+"/api/redundancy/calc", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST /api/redundancy/calc failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var out RedundancyCalcResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode calc response: %v", err)
	}
	if out.RecommendedRatio <= 1.10 || out.RecommendedRatio >= 1.30 {
		t.Errorf("RecommendedRatio = %v, expected between 1.10 and 1.30 for 10%% loss", out.RecommendedRatio)
	}
	if out.AchievedFailProb > 1e-6 {
		t.Errorf("AchievedFailProb = %e, want <= 1e-6", out.AchievedFailProb)
	}
	if out.UnderProvisioned {
		t.Errorf("expected UnderProvisioned=false when actualRatio=1.30 > recommended %v", out.RecommendedRatio)
	}
	if out.WasteBytes <= 0 || out.WastePct <= 0 {
		t.Errorf("expected positive waste when overprovisioned, got wastePct=%v wasteBytes=%d", out.WastePct, out.WasteBytes)
	}

	// Zero loss rate should recommend 1.0 (0%)
	respZero, err := http.Post(ts.URL+"/api/redundancy/calc", "application/json", strings.NewReader(`{"fileSize":140000,"lossRate":0,"targetFailProb":1e-6,"actualRatio":1.15}`))
	if err != nil {
		t.Fatalf("POST zero loss failed: %v", err)
	}
	defer respZero.Body.Close()
	var outZero RedundancyCalcResponse
	json.NewDecoder(respZero.Body).Decode(&outZero)
	if outZero.RecommendedRatio != 1.0 || outZero.RecommendedPct != 0 {
		t.Errorf("zero loss should give 1.0 / 0%%, got %v / %v", outZero.RecommendedRatio, outZero.RecommendedPct)
	}

	// Invalid lossRate >= 1
	respBad, _ := http.Post(ts.URL+"/api/redundancy/calc", "application/json", strings.NewReader(`{"fileSize":1000,"lossRate":1.0}`))
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for lossRate=1.0, got %d", respBad.StatusCode)
	}

	// Custom hook overrides fallback
	srv.SetRedundancyCalcFunc(func(req RedundancyCalcRequest) (RedundancyCalcResponse, error) {
		return RedundancyCalcResponse{RecommendedRatio: 1.42, RecommendedPct: 42}, nil
	})
	respHook, _ := http.Post(ts.URL+"/api/redundancy/calc", "application/json", strings.NewReader(`{"fileSize":1000,"lossRate":0.1}`))
	defer respHook.Body.Close()
	var outHook RedundancyCalcResponse
	json.NewDecoder(respHook.Body).Decode(&outHook)
	if outHook.RecommendedRatio != 1.42 {
		t.Errorf("expected hook ratio 1.42, got %v", outHook.RecommendedRatio)
	}
}

func TestAuditDiagnosticsAndSecurityEndpoints(t *testing.T) {
	srv := New(0, "receiver")
	srv.State().RegisterFileEx(TransferRecord{
		FdtID:           2,
		Role:            "receiver",
		FileName:        "archive.tar.gz",
		FileSize:        4096,
		FECType:         "RaptorQ",
		Status:          "completed",
		Priority:        "high",
		Encrypted:       true,
		SM3:             "deadbeef12345678",
		SigVerified:     "verified",
		ChunksDone:      4,
		ChunksTotal:     4,
		ChunksRecovered: 1,
		LastPacketTime:  "2026-12-16T05:00:00Z",
	})

	srv.SetAuditLogsFunc(func() (AuditLogsResponse, error) {
		return AuditLogsResponse{
			ChainValid:    true,
			TotalEntries:  1,
			TamperedIndex: -1,
			Entries: []AuditEntry{
				{
					Index:     0,
					Timestamp: "2026-12-16T05:00:00Z",
					Event:     "RECV_COMPLETE",
					FdtID:     2,
					FileName:  "archive.tar.gz",
					Detail:    "SM2 verified",
					PrevHash:  "0000",
					Hash:      "abcd",
				},
			},
		}, nil
	})

	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	// Audit
	auditResp, err := http.Get(ts.URL + "/api/audit")
	if err != nil {
		t.Fatalf("GET /api/audit failed: %v", err)
	}
	defer auditResp.Body.Close()
	var audit AuditLogsResponse
	json.NewDecoder(auditResp.Body).Decode(&audit)
	if !audit.ChainValid || audit.TotalEntries != 1 || len(audit.Entries) != 1 {
		t.Errorf("unexpected audit response: %+v", audit)
	}

	// Diagnostics fallback from StateStore filtered by fdtId=2
	diagResp, err := http.Get(ts.URL + "/api/diagnostics?fdtId=2")
	if err != nil {
		t.Fatalf("GET /api/diagnostics failed: %v", err)
	}
	defer diagResp.Body.Close()
	var diag DiagnosticsResponse
	json.NewDecoder(diagResp.Body).Decode(&diag)
	if len(diag.Transfers) != 1 || diag.Transfers[0].ChunksRecovered != 1 || diag.Transfers[0].SigVerified != "verified" {
		t.Errorf("unexpected diagnostics response: %+v", diag)
	}

	// Invalid fdtId
	badDiag, _ := http.Get(ts.URL + "/api/diagnostics?fdtId=abc")
	badDiag.Body.Close()
	if badDiag.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid fdtId, got %d", badDiag.StatusCode)
	}

	// Security POST masks key and never returns raw key
	secPost, err := http.Post(ts.URL+"/api/security", "application/json", strings.NewReader(`{"sm4Enabled":true,"sm4KeyHex":"00112233445566778899aabbccddeeff","sm2SignEnabled":true,"sm2VerifyMode":"strict"}`))
	if err != nil {
		t.Fatalf("POST /api/security failed: %v", err)
	}
	defer secPost.Body.Close()
	rawBody, _ := io.ReadAll(secPost.Body)
	if strings.Contains(string(rawBody), "00112233445566778899aabbccddeeff") {
		t.Fatalf("raw SM4 key leaked in /api/security response: %s", string(rawBody))
	}
	var secCfg SecurityConfig
	json.Unmarshal(rawBody, &secCfg)
	if !secCfg.SM4Enabled || !secCfg.SM4KeySet || secCfg.SM4KeyMask != "****eeff" || secCfg.SM2VerifyMode != "strict" {
		t.Errorf("unexpected security config: %+v", secCfg)
	}
}

func TestWebSocketBroadcastsExtendedFields(t *testing.T) {
	srv := New(0, "sender")
	go srv.hub.Run()

	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial failed: %v", err)
	}
	defer conn.Close()

	// Initial snapshot
	_, snapBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if !strings.Contains(string(snapBytes), `"snapshot"`) {
		t.Fatalf("expected snapshot msg, got %s", string(snapBytes))
	}

	// Register extended transfer and expect WS update
	srv.State().RegisterFileEx(TransferRecord{
		FdtID:       9,
		Role:        "sender",
		FileName:    "secret.bin",
		FileSize:    2048,
		FECType:     "RaptorQ",
		Priority:    "high",
		Encrypted:   true,
		SM3:         "cafebabe",
		SigVerified: "verified",
	})

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, updBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read update: %v", err)
	}
	var env struct {
		Type string         `json:"type"`
		Data TransferRecord `json:"data"`
	}
	if err := json.Unmarshal(updBytes, &env); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if env.Type != "update" || env.Data.Priority != "high" || !env.Data.Encrypted || env.Data.SM3 != "cafebabe" {
		t.Errorf("unexpected WS update: %+v", env)
	}
}
