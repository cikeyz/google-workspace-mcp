package tunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFileBridgeDownloadResumeAndUploadAndStage(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	var downloadCalls atomic.Int32
	var receivedUploadBody []byte
	var receivedStageHeader map[string]any
	var mcpPassThroughCalled atomic.Bool

	const bearer = "Bearer secret-bridge-token"

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != bearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/files/auth-check":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"file_bridge":true,"authenticated":true}`))
		case "/files/download":
			call := downloadCalls.Add(1)
			meta := bridgeDownloadMeta{
				Tool:              "google_drive_download",
				FileID:            "file-1",
				Name:              "deck.pdf",
				SuggestedFilename: "file-1-deck.pdf",
				MIMEType:          "application/pdf",
				Size:              int64(len(payload)),
				ContentLength:     int64(len(payload)),
				StatusCode:        http.StatusOK,
				ExpectedSHA256:    shaHex,
				SupportsRange:     true,
				MaxBytes:          1 << 20,
			}
			rangeHdr := r.Header.Get("Range")
			if call == 1 && rangeHdr == "" {
				// Simulate mid-stream disconnect after first 4 KiB by hijacking & closing.
				metaBytes, _ := json.Marshal(meta)
				w.Header().Set(bridgeHeaderFileMeta, base64.RawURLEncoding.EncodeToString(metaBytes))
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload[:4096])
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			if rangeHdr == "bytes=4096-" {
				meta.StatusCode = http.StatusPartialContent
				meta.ContentLength = int64(len(payload) - 4096)
				meta.ContentRange = fmt.Sprintf("bytes 4096-%d/%d", len(payload)-1, len(payload))
				metaBytes, _ := json.Marshal(meta)
				w.Header().Set(bridgeHeaderFileMeta, base64.RawURLEncoding.EncodeToString(metaBytes))
				w.Header().Set("Content-Range", meta.ContentRange)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)-4096))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[4096:])
				return
			}
			http.Error(w, "unexpected range", http.StatusBadRequest)
		case "/files/upload-and-stage":
			hdrRaw, err := base64.RawURLEncoding.DecodeString(r.Header.Get(bridgeHeaderStageRequest))
			if err != nil {
				http.Error(w, "bad stage header", http.StatusBadRequest)
				return
			}
			_ = json.Unmarshal(hdrRaw, &receivedStageHeader)
			receivedUploadBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"staged":       true,
				"operation_id": "op-bridge-1",
				"tool":         "google_drive_upload",
				"state":        "staged",
			})
		case "/mcp":
			mcpPassThroughCalled.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":{"tools":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()

	downloadDir := t.TempDir()
	uploadRoot := t.TempDir()
	outsideDir := t.TempDir()

	localUpload := filepath.Join(uploadRoot, "brief.txt")
	uploadContent := []byte("laptop-local-file-body")
	if err := os.WriteFile(localUpload, uploadContent, 0o600); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	lane := newMockLane("workspace", strings.TrimPrefix(daemon.URL, "http://"), 10*time.Second)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proxy, err := StartHTTPProxyWithOptions(ctx, "workspace", 0, func() []ProxyLane {
		return []ProxyLane{lane}
	}, ProxyOptions{
		FileBridge: &FileBridgeConfig{
			Enabled:     true,
			DownloadDir: downloadDir,
			UploadRoots: []string{uploadRoot},
		},
		BlockedPaths: []string{outsideFile},
	}, NewFileLogger(filepath.Join(t.TempDir(), "tunnel.log")))
	if err != nil {
		t.Fatalf("StartHTTPProxyWithOptions failed: %v", err)
	}
	defer func() {
		cancel()
		proxy.Wait()
	}()

	proxyURL := "http://" + proxy.Listener.Addr().String() + "/mcp"

	// 1. Download via MCP JSON-RPC -> auto-resumes after 4 KiB drop and saves to downloadDir.
	dlBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"google_drive_download","arguments":{"file_id":"file-1"}}}`
	dlReq, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(dlBody))
	dlReq.Header.Set("Authorization", bearer)
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatalf("bridge download call failed: %v", err)
	}
	dlRespBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", dlResp.StatusCode, string(dlRespBytes))
	}
	var dlRPC struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(dlRespBytes, &dlRPC); err != nil {
		t.Fatalf("decode download rpc: %v", err)
	}
	if dlRPC.Result.IsError {
		t.Fatalf("unexpected download tool error: %s", string(dlRespBytes))
	}
	savedPath, _ := dlRPC.Result.StructuredContent["path"].(string)
	if !strings.HasPrefix(savedPath, downloadDir) {
		t.Fatalf("expected saved path inside %s, got %q", downloadDir, savedPath)
	}
	savedData, err := os.ReadFile(savedPath)
	if err != nil || !bytes.Equal(savedData, payload) {
		t.Fatalf("saved file mismatch: err=%v len=%d", err, len(savedData))
	}
	if downloadCalls.Load() != 2 {
		t.Fatalf("expected 2 download calls (initial + Range resume), got %d", downloadCalls.Load())
	}

	// 2. Unauthenticated upload fails BEFORE reading local file (401).
	unauthUpBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "google_drive_upload", "arguments": map[string]any{"source": outsideFile}},
	})
	unauthReq, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(unauthUpBody))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth upload failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before touching file, got %d", unauthResp.StatusCode)
	}

	// 3. Authenticated upload outside uploadRoots is blocked locally.
	outReq, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(unauthUpBody))
	outReq.Header.Set("Authorization", bearer)
	outResp, err := http.DefaultClient.Do(outReq)
	if err != nil {
		t.Fatalf("outside upload request failed: %v", err)
	}
	outBytes, _ := io.ReadAll(outResp.Body)
	_ = outResp.Body.Close()
	if !strings.Contains(string(outBytes), "isError") {
		t.Fatalf("expected tool error for outside upload root, got %s", string(outBytes))
	}

	// 4. Authenticated upload inside uploadRoots succeeds in 1 RTT and strips laptop path.
	okUpBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "google_drive_upload", "arguments": map[string]any{"source": localUpload}},
	})
	okReq, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(okUpBody))
	okReq.Header.Set("Authorization", bearer)
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatalf("upload call failed: %v", err)
	}
	okRespBytes, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if !bytes.Equal(receivedUploadBody, uploadContent) {
		t.Fatalf("daemon received wrong upload bytes: %q", string(receivedUploadBody))
	}
	argsMap, _ := receivedStageHeader["arguments"].(map[string]any)
	if _, leaked := argsMap["source"]; leaked {
		t.Fatalf("laptop path leaked into stage request arguments: %+v", argsMap)
	}
	if argsMap["name"] != "brief.txt" {
		t.Fatalf("expected basename brief.txt, got %+v", argsMap["name"])
	}
	if !strings.Contains(string(okRespBytes), "op-bridge-1") {
		t.Fatalf("expected staged envelope in JSON-RPC reply, got %s", string(okRespBytes))
	}

	// 5. Ordinary MCP calls pass through untouched.
	listReq, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{}}`))
	listReq.Header.Set("Authorization", bearer)
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatalf("passthrough failed: %v", err)
	}
	_ = listResp.Body.Close()
	if !mcpPassThroughCalled.Load() {
		t.Fatal("expected tools/list to pass through directly to /mcp")
	}

	// 6. Non-loopback Host header is rejected locally (DNS rebinding guard).
	rebindReq, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(dlBody))
	rebindReq.Host = "evil.example:8765"
	rebindReq.Header.Set("Authorization", bearer)
	rebindResp, err := http.DefaultClient.Do(rebindReq)
	if err != nil {
		t.Fatalf("rebind request failed: %v", err)
	}
	_ = rebindResp.Body.Close()
	if rebindResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host, got %d", rebindResp.StatusCode)
	}

	// 7. UNC path is rejected before touching filesystem or network.
	uncBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{"name": "google_drive_upload", "arguments": map[string]any{"source": `\\127.0.0.1\share\secret.txt`}},
	})
	uncReq, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(uncBody))
	uncReq.Header.Set("Authorization", bearer)
	uncResp, err := http.DefaultClient.Do(uncReq)
	if err != nil {
		t.Fatalf("unc request failed: %v", err)
	}
	uncRespBytes, _ := io.ReadAll(uncResp.Body)
	_ = uncResp.Body.Close()
	if !strings.Contains(string(uncRespBytes), "UNC") || !strings.Contains(string(uncRespBytes), "isError") {
		t.Fatalf("expected UNC rejection error, got %s", string(uncRespBytes))
	}

	// 8. Conflicting idempotency_key in arguments vs _meta is rejected before ingestion.
	idempBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name":      "google_drive_upload",
			"arguments": map[string]any{"source": localUpload, "idempotency_key": "key-a"},
			"_meta":     map[string]any{"idempotency_key": "key-b"},
		},
	})
	idempReq, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(idempBody))
	idempReq.Header.Set("Authorization", bearer)
	idempResp, err := http.DefaultClient.Do(idempReq)
	if err != nil {
		t.Fatalf("idempotency conflict request failed: %v", err)
	}
	idempRespBytes, _ := io.ReadAll(idempResp.Body)
	_ = idempResp.Body.Close()
	if !strings.Contains(string(idempRespBytes), "must match") || !strings.Contains(string(idempRespBytes), "isError") {
		t.Fatalf("expected idempotency mismatch error, got %s", string(idempRespBytes))
	}
}

func TestFileBridgeRefusesUnauthenticatedDaemonForLocalFileRead(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files/auth-check" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"file_bridge":true,"authenticated":false}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer daemon.Close()

	uploadRoot := t.TempDir()
	localFile := filepath.Join(uploadRoot, "note.txt")
	if err := os.WriteFile(localFile, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	lane := newMockLane("workspace", strings.TrimPrefix(daemon.URL, "http://"), 5*time.Second)
	defer lane.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proxy, err := StartHTTPProxyWithOptions(ctx, "workspace", 0, func() []ProxyLane {
		return []ProxyLane{lane}
	}, ProxyOptions{
		FileBridge: &FileBridgeConfig{
			Enabled:     true,
			DownloadDir: t.TempDir(),
			UploadRoots: []string{uploadRoot},
		},
	}, NewFileLogger(filepath.Join(t.TempDir(), "tunnel.log")))
	if err != nil {
		t.Fatalf("StartHTTPProxyWithOptions failed: %v", err)
	}
	defer func() {
		cancel()
		proxy.Wait()
	}()

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "google_drive_upload", "arguments": map[string]any{"source": localFile}},
	})
	req, _ := http.NewRequest(http.MethodPost, "http://"+proxy.Listener.Addr().String()+"/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer some-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when daemon did not confirm bearer auth, got %d", resp.StatusCode)
	}
}

func TestParseResumeContentRangeStrict(t *testing.T) {
	if end, total, ok := parseResumeContentRange("bytes 100-199/200", 100, 200); !ok || end != 199 || total != 200 {
		t.Fatalf("expected valid range, got end=%d total=%d ok=%v", end, total, ok)
	}
	for _, bad := range []string{
		"bytes 100-199/*",
		"bytes 100-199",
		"bytes 100-99/200",
		"bytes 100-200/200",
		"bytes 101-199/200",
		"bytes 100-199/250",
	} {
		if _, _, ok := parseResumeContentRange(bad, 100, 200); ok {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}
