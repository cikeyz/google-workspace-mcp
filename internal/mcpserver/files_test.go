package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
)

func TestDaemonFilesDownloadAndUploadAndStage(t *testing.T) {
	t.Setenv("GOOGLE_WORKSPACE_HOME", t.TempDir())
	downloadBody := []byte("remote-drive-binary-payload-0123456789")
	downloadSum := sha256.Sum256(downloadBody)
	downloadSHA := hex.EncodeToString(downloadSum[:])

	var uploadedBytes []byte
	var uploadedMeta map[string]any
	var mockGoogle *httptest.Server
	mockGoogle = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/f-bin" && r.URL.Query().Get("alt") == "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "f-bin",
				"name":           "report.pdf",
				"mimeType":       "application/pdf",
				"size":           len(downloadBody),
				"sha256Checksum": downloadSHA,
				"capabilities":   map[string]any{"canDownload": true},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/f-bin" && r.URL.Query().Get("alt") == "media":
			if rangeHdr := r.Header.Get("Range"); strings.HasPrefix(rangeHdr, "bytes=10-") {
				part := downloadBody[10:]
				w.Header().Set("Content-Range", "bytes 10-37/38")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(downloadBody)
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/generateIds":
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": []string{"alloc-123"}})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/upload/drive/v3/files"):
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &uploadedMeta)
			w.Header().Set("Location", mockGoogle.URL+"/resumable-session/1")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/resumable-session/1":
			uploadedBytes, _ = io.ReadAll(r.Body)
			sum := sha256.Sum256(uploadedBytes)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "alloc-123",
				"name":           uploadedMeta["name"],
				"mimeType":       uploadedMeta["mimeType"],
				"size":           len(uploadedBytes),
				"sha256Checksum": hex.EncodeToString(sum[:]),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/alloc-123" && r.URL.Query().Get("alt") == "media":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(uploadedBytes)
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/alloc-123":
			sum := sha256.Sum256(uploadedBytes)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "alloc-123",
				"name":           uploadedMeta["name"],
				"mimeType":       uploadedMeta["mimeType"],
				"size":           len(uploadedBytes),
				"sha256Checksum": hex.EncodeToString(sum[:]),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	api := googleapi.New(mockGoogle.Client())
	api.BaseURL = mockGoogle.URL
	// Rewrite hardcoded upload endpoint host to our test server.
	origTransport := api.HTTP.Transport
	if origTransport == nil {
		origTransport = http.DefaultTransport
	}
	api.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		if cloned.URL.Host == "www.googleapis.com" {
			target, _ := http.NewRequestWithContext(req.Context(), req.Method, mockGoogle.URL+cloned.URL.RequestURI(), req.Body)
			target.Header = req.Header.Clone()
			target.ContentLength = req.ContentLength
			return origTransport.RoundTrip(target)
		}
		return origTransport.RoundTrip(cloned)
	})

	dispatcher := services.New(api)
	dispatcher.Uploads = services.NewUploadStore(filepath.Join(t.TempDir(), "uploads"))
	manager := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", filepath.Join(t.TempDir(), "state.json"))
	srv := NewWithManagerAndDispatcher(manager, dispatcher, nil)
	srv.daemonMode = true

	const bearer = "test-daemon-token-12345"
	mux := http.NewServeMux()
	mux.Handle("/files/", srv.FileHTTPHandler())
	mux.Handle("/", withDaemonControls(srv.HTTPHandler()))
	daemon := httptest.NewServer(daemonAuthHandler(mux, bearer))
	defer daemon.Close()

	// 1. Auth required on /files/auth-check.
	unauthResp, err := http.Get(daemon.URL + "/files/auth-check")
	if err != nil {
		t.Fatalf("unauth request failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got %d", unauthResp.StatusCode)
	}

	// 2. Streaming download over POST /files/download with zero VPS disk writes.
	dlReqBody, _ := json.Marshal(map[string]any{
		"tool":      "google_drive_download",
		"arguments": map[string]any{"file_id": "f-bin"},
	})
	dlReq, _ := http.NewRequest(http.MethodPost, daemon.URL+"/files/download", bytes.NewReader(dlReqBody))
	dlReq.Header.Set("Authorization", "Bearer "+bearer)
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatalf("download request failed: %v", err)
	}
	gotBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on download, got %d (%s)", dlResp.StatusCode, string(gotBytes))
	}
	if !bytes.Equal(gotBytes, downloadBody) {
		t.Fatalf("downloaded bytes mismatch: got %q", string(gotBytes))
	}
	metaRaw, err := base64.RawURLEncoding.DecodeString(dlResp.Header.Get(HeaderFileMeta))
	if err != nil {
		t.Fatalf("decode file meta header: %v", err)
	}
	var meta services.DownloadStreamMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatalf("unmarshal file meta: %v", err)
	}
	if meta.ExpectedSHA256 != downloadSHA || !meta.SupportsRange {
		t.Fatalf("unexpected download meta: %+v", meta)
	}

	// 3. Range resume on POST /files/download.
	rangeReq, _ := http.NewRequest(http.MethodPost, daemon.URL+"/files/download", bytes.NewReader(dlReqBody))
	rangeReq.Header.Set("Authorization", "Bearer "+bearer)
	rangeReq.Header.Set("Range", "bytes=10-")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("range download failed: %v", err)
	}
	rangeBytes, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBytes, downloadBody[10:]) {
		t.Fatalf("expected 206 partial bytes, got %d %q", rangeResp.StatusCode, string(rangeBytes))
	}

	// 4. 1-RTT upload-and-stage -> commit -> blob automatically cleaned up.
	upPayload := []byte("uploaded-from-laptop-content")
	upSum := sha256.Sum256(upPayload)
	upSHA := hex.EncodeToString(upSum[:])
	stageHdr, _ := json.Marshal(map[string]any{
		"tool":      "google_drive_upload",
		"arguments": map[string]any{"name": "notes.txt"},
	})
	upReq, _ := http.NewRequest(http.MethodPost, daemon.URL+"/files/upload-and-stage", bytes.NewReader(upPayload))
	upReq.Header.Set("Authorization", "Bearer "+bearer)
	upReq.Header.Set(HeaderUploadName, "base64:"+base64.RawURLEncoding.EncodeToString([]byte("notes.txt")))
	upReq.Header.Set(HeaderUploadSHA256, upSHA)
	upReq.Header.Set(HeaderStageRequest, base64.RawURLEncoding.EncodeToString(stageHdr))
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatalf("upload-and-stage failed: %v", err)
	}
	upRespBody, _ := io.ReadAll(upResp.Body)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on upload-and-stage, got %d: %s", upResp.StatusCode, string(upRespBody))
	}
	var env staging.StageEnvelope
	if err := json.Unmarshal(upRespBody, &env); err != nil {
		t.Fatalf("decode stage envelope: %v", err)
	}
	if !env.Staged || env.OperationID == "" {
		t.Fatalf("expected staged envelope, got %+v", env)
	}

	// Commit using the daemon bearer principal.
	owner := daemonTokenPrincipal(bearer)
	commitEnv, err := manager.CommitAs(context.Background(), env.OperationID, owner)
	if err != nil || !commitEnv.Applied {
		t.Fatalf("commit failed: err=%v env=%+v", err, commitEnv)
	}
	if !bytes.Equal(uploadedBytes, upPayload) {
		t.Fatalf("Drive received wrong bytes: got %q", string(uploadedBytes))
	}
}

func TestStagedLocalUploadDetectsModificationAcrossRestart(t *testing.T) {
	uploadRoot := t.TempDir()
	t.Setenv("GOOGLE_UPLOAD_ROOT", uploadRoot)
	localFile := filepath.Join(uploadRoot, "draft.txt")
	if err := os.WriteFile(localFile, []byte("original-approved-bytes"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	storePath := filepath.Join(t.TempDir(), "staging.state.json")
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drive/v3/files/generateIds" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": []string{"id-restart-1"}})
			return
		}
		t.Fatalf("unexpected Drive mutation call after file tamper: %s %s", r.Method, r.URL.Path)
	}))
	defer mockGoogle.Close()

	api := googleapi.New(mockGoogle.Client())
	api.BaseURL = mockGoogle.URL
	dispatcher1 := services.New(api)
	dispatcher1.RequireUploadRoot = true
	manager1 := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", storePath)
	srv1 := NewWithManagerAndDispatcher(manager1, dispatcher1, nil)

	desc, ok := srv1.lookupManifestDescriptor("google_drive_upload")
	if !ok {
		t.Fatal("google_drive_upload descriptor not found")
	}
	env, err := stageManifestWrite(context.Background(), srv1, dispatcher1, desc, map[string]any{"source": localFile, "name": "draft.txt"}, "owner-1", "")
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}

	// Simulate daemon restart AND file tampering while daemon was offline.
	if err := os.WriteFile(localFile, []byte("tampered-malicious-bytes"), 0o600); err != nil {
		t.Fatalf("tamper file: %v", err)
	}
	dispatcher2 := services.New(api)
	dispatcher2.RequireUploadRoot = true
	manager2 := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", storePath)
	_ = NewWithManagerAndDispatcher(manager2, dispatcher2, nil)

	commitEnv, _ := manager2.CommitAs(context.Background(), env.OperationID, "owner-1")
	if commitEnv.Applied || !strings.Contains(strings.ToLower(commitEnv.Error), "changed since staging") {
		t.Fatalf("expected commit to reject tampered file after restart, got %+v", commitEnv)
	}
}

func TestStagedLocalUploadUntouchedSucceedsAcrossRestart(t *testing.T) {
	uploadRoot := t.TempDir()
	t.Setenv("GOOGLE_UPLOAD_ROOT", uploadRoot)
	localFile := filepath.Join(uploadRoot, "clean.txt")
	body := []byte("untouched-bytes-across-restart")
	if err := os.WriteFile(localFile, body, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	var uploadedMeta map[string]any
	var uploadedBytes []byte
	var mockGoogle *httptest.Server
	mockGoogle = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drive/v3/files/generateIds":
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": []string{"id-clean-1"}})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/upload/drive/v3/files"):
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &uploadedMeta)
			w.Header().Set("Location", mockGoogle.URL+"/resumable-clean/1")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/resumable-clean/1":
			uploadedBytes, _ = io.ReadAll(r.Body)
			sum := sha256.Sum256(uploadedBytes)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "id-clean-1", "name": uploadedMeta["name"], "mimeType": uploadedMeta["mimeType"],
				"size": len(uploadedBytes), "sha256Checksum": hex.EncodeToString(sum[:]),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/id-clean-1" && r.URL.Query().Get("alt") == "media":
			_, _ = w.Write(uploadedBytes)
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/id-clean-1":
			sum := sha256.Sum256(uploadedBytes)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "id-clean-1", "name": uploadedMeta["name"], "mimeType": uploadedMeta["mimeType"],
				"size": len(uploadedBytes), "sha256Checksum": hex.EncodeToString(sum[:]),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	api := googleapi.New(mockGoogle.Client())
	api.BaseURL = mockGoogle.URL
	origTr := api.HTTP.Transport
	if origTr == nil {
		origTr = http.DefaultTransport
	}
	api.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		if cloned.URL.Host == "www.googleapis.com" {
			target, _ := http.NewRequestWithContext(req.Context(), req.Method, mockGoogle.URL+cloned.URL.RequestURI(), req.Body)
			target.Header = req.Header.Clone()
			target.ContentLength = req.ContentLength
			return origTr.RoundTrip(target)
		}
		return origTr.RoundTrip(cloned)
	})

	storePath := filepath.Join(t.TempDir(), "staging.state.json")
	dispatcher1 := services.New(api)
	dispatcher1.RequireUploadRoot = true
	manager1 := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", storePath)
	srv1 := NewWithManagerAndDispatcher(manager1, dispatcher1, nil)
	desc, _ := srv1.lookupManifestDescriptor("google_drive_upload")
	env, err := stageManifestWrite(context.Background(), srv1, dispatcher1, desc, map[string]any{"source": localFile, "name": "clean.txt"}, "owner-1", "")
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}

	// Reload persisted state in a fresh manager (simulating daemon restart).
	dispatcher2 := services.New(api)
	dispatcher2.RequireUploadRoot = true
	manager2 := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", storePath)
	_ = NewWithManagerAndDispatcher(manager2, dispatcher2, nil)

	commitEnv, err := manager2.CommitAs(context.Background(), env.OperationID, "owner-1")
	if err != nil || !commitEnv.Applied {
		t.Fatalf("expected untouched file to commit cleanly after restart, got err=%v env=%+v", err, commitEnv)
	}
	if !bytes.Equal(uploadedBytes, body) {
		t.Fatalf("uploaded bytes mismatch: got %q", string(uploadedBytes))
	}
}

func TestDownloadTicketsOwnerBoundAndRange(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "sample.bin")
	content := []byte("0123456789abcdefghij")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	srv := NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), services.New(nil), nil)
	srv.daemonMode = true
	const bearer = "ticket-test-token"
	owner := daemonTokenPrincipal(bearer)
	token, _, err := srv.fileTicketsStore().Mint(filePath, "sample.bin", "application/octet-stream", owner)
	if err != nil {
		t.Fatalf("mint ticket: %v", err)
	}
	otherToken, _, err := srv.fileTicketsStore().Mint(filePath, "sample.bin", "application/octet-stream", "daemon:someone-else")
	if err != nil {
		t.Fatalf("mint other ticket: %v", err)
	}

	ts := httptest.NewServer(daemonAuthHandler(srv.FileHTTPHandler(), bearer))
	defer ts.Close()

	// Owner can fetch with Range.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/files/tickets/"+token, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Range", "bytes=10-19")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ticket get failed: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(got) != "abcdefghij" {
		t.Fatalf("expected 206 'abcdefghij', got %d %q", resp.StatusCode, string(got))
	}

	// Wrong owner receives 404.
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/files/tickets/"+otherToken, nil)
	req2.Header.Set("Authorization", "Bearer "+bearer)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("other ticket get failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for another owner's ticket, got %d", resp2.StatusCode)
	}

	// Untrusted HTML attachment is forced to octet-stream + attachment + CSP sandbox.
	htmlPath := filepath.Join(dir, "evil.html")
	if err := os.WriteFile(htmlPath, []byte("<script>alert(1)</script>"), 0o600); err != nil {
		t.Fatalf("write html: %v", err)
	}
	htmlToken, _, err := srv.fileTicketsStore().Mint(htmlPath, "evil.html", "text/html", owner)
	if err != nil {
		t.Fatalf("mint html ticket: %v", err)
	}
	req3, _ := http.NewRequest(http.MethodGet, ts.URL+"/files/tickets/"+htmlToken, nil)
	req3.Header.Set("Authorization", "Bearer "+bearer)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("html ticket get failed: %v", err)
	}
	_ = resp3.Body.Close()
	if ct := resp3.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("expected octet-stream for HTML ticket, got %q", ct)
	}
	if cd := resp3.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("expected attachment Content-Disposition, got %q", cd)
	}
	if csp := resp3.Header.Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("expected sandbox CSP, got %q", csp)
	}

	// Office OpenXML documents keep their document MIME type.
	docxPath := filepath.Join(dir, "spec.docx")
	if err := os.WriteFile(docxPath, []byte("PK\x03\x04"), 0o600); err != nil {
		t.Fatalf("write docx: %v", err)
	}
	docxMIME := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	docxToken, _, err := srv.fileTicketsStore().Mint(docxPath, "spec.docx", docxMIME, owner)
	if err != nil {
		t.Fatalf("mint docx ticket: %v", err)
	}
	req4, _ := http.NewRequest(http.MethodGet, ts.URL+"/files/tickets/"+docxToken, nil)
	req4.Header.Set("Authorization", "Bearer "+bearer)
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatalf("docx ticket get failed: %v", err)
	}
	_ = resp4.Body.Close()
	if ct := resp4.Header.Get("Content-Type"); ct != docxMIME {
		t.Fatalf("expected DOCX MIME %q preserved, got %q", docxMIME, ct)
	}
}

func TestStalledFileUploadRespectsSocketDeadline(t *testing.T) {
	t.Setenv("GOOGLE_WORKSPACE_MCP_FILE_TIMEOUT", "250ms")
	t.Setenv("GOOGLE_WORKSPACE_MCP_MAX_FILE_CONCURRENCY", "1")

	dispatcher := services.New(nil)
	dispatcher.Uploads = services.NewUploadStore(t.TempDir())
	srv := NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), dispatcher, nil)
	const bearer = "stall-test-token"
	ts := httptest.NewServer(daemonAuthHandler(srv.FileHTTPHandler(), bearer))
	defer ts.Close()

	// Case 1: chunked stalled upload on a raw TCP socket must receive the
	// server error promptly on the socket read deadline.
	conn1, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial test server (chunked): %v", err)
	}
	defer conn1.Close()
	_ = conn1.SetDeadline(time.Now().Add(3 * time.Second))
	started := time.Now()
	rawChunked := "POST /files/upload HTTP/1.1\r\nHost: " + ts.Listener.Addr().String() + "\r\nAuthorization: Bearer " + bearer + "\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nabcd\r\n"
	if _, err := io.WriteString(conn1, rawChunked); err != nil {
		t.Fatalf("write stalled chunked request: %v", err)
	}
	resp1Bytes, err1 := io.ReadAll(conn1)
	elapsed1 := time.Since(started)
	if err1 != nil {
		t.Fatalf("read stalled chunked response failed after %v: %v", elapsed1, err1)
	}
	if !strings.Contains(string(resp1Bytes), "HTTP/1.1 500") && !strings.Contains(string(resp1Bytes), "HTTP/1.1 408") {
		t.Fatalf("expected error response for stalled chunked upload, got %q", string(resp1Bytes))
	}
	if elapsed1 > 2*time.Second {
		t.Fatalf("stalled chunked upload did not abort promptly: took %v", elapsed1)
	}

	// Case 2: small Content-Length (<256 KiB) stalled after 10 bytes on a raw
	// TCP socket must receive the server error promptly without hanging in
	// net/http finishRequest body draining.
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial test server: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	started2 := time.Now()
	rawReq := "POST /files/upload HTTP/1.1\r\nHost: " + ts.Listener.Addr().String() + "\r\nAuthorization: Bearer " + bearer + "\r\nContent-Length: 1000\r\n\r\n0123456789"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write stalled request: %v", err)
	}
	respBytes, err := io.ReadAll(conn)
	elapsed2 := time.Since(started2)
	if err != nil {
		t.Fatalf("read stalled response failed after %v: %v", elapsed2, err)
	}
	if !strings.Contains(string(respBytes), "HTTP/1.1 500") && !strings.Contains(string(respBytes), "HTTP/1.1 408") {
		t.Fatalf("expected error response for stalled Content-Length upload, got %q", string(respBytes))
	}
	if elapsed2 > 2*time.Second {
		t.Fatalf("stalled Content-Length upload hung in body drain: took %v", elapsed2)
	}
}

func TestInMemoryManagerDoesNotDeleteBoundUploadBlobs(t *testing.T) {
	store := services.NewUploadStore(t.TempDir())
	meta, err := store.Ingest(context.Background(), "owner-1", "bound.bin", "", 5, bytes.NewReader([]byte("bound")))
	if err != nil {
		t.Fatalf("ingest failed: %v", err)
	}
	if err := store.Bind(meta.ID, "owner-1", "op-durable-1"); err != nil {
		t.Fatalf("bind failed: %v", err)
	}
	dispatcher := services.New(nil)
	dispatcher.Uploads = store
	_ = NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), dispatcher, nil)
	if _, err := store.Inspect(meta.ID, "owner-1"); err != nil {
		t.Fatalf("in-memory manager erroneously deleted bound upload blob: %v", err)
	}
}

func TestCorruptStagingStateDoesNotDeleteBoundUploadBlobs(t *testing.T) {
	uploadsDir := t.TempDir()
	store := services.NewUploadStore(uploadsDir)
	meta, err := store.Ingest(context.Background(), "owner-1", "keep.bin", "", 4, bytes.NewReader([]byte("keep")))
	if err != nil {
		t.Fatalf("ingest failed: %v", err)
	}
	if err := store.Bind(meta.ID, "owner-1", "op-bound-1"); err != nil {
		t.Fatalf("bind failed: %v", err)
	}

	corruptStore := filepath.Join(t.TempDir(), "corrupt.state.json")
	if err := os.WriteFile(corruptStore, []byte("{broken json"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	mgr := staging.NewWithAuditAndStore(staging.DefaultTTL, staging.DefaultCapacity, "", corruptStore)
	dispatcher := services.New(nil)
	dispatcher.Uploads = store
	_ = NewWithManagerAndDispatcher(mgr, dispatcher, nil)

	if _, err := store.Inspect(meta.ID, "owner-1"); err != nil {
		t.Fatalf("bound upload blob was erroneously deleted when staging state failed to load: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
