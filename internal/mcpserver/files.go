package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
)

const (
	defaultDaemonFileConcurrency = 8
	defaultDaemonFileTimeout     = 15 * time.Minute
	defaultDownloadTicketTTL     = 15 * time.Minute
	maxDownloadTickets           = 256
)

const (
	HeaderFileMeta     = "X-Workspace-File-Meta"
	HeaderUploadName   = "X-Workspace-Upload-Name"
	HeaderUploadSHA256 = "X-Workspace-Upload-SHA256"
	HeaderStageRequest = "X-Workspace-Stage-Request"
)

type downloadTicket struct {
	Path      string
	Name      string
	MIMEType  string
	Owner     string
	ExpiresAt time.Time
}

type fileTicketStore struct {
	mu      sync.Mutex
	tickets map[string]downloadTicket
	ttl     time.Duration
	now     func() time.Time
}

func newFileTicketStore(ttl time.Duration) *fileTicketStore {
	if ttl <= 0 {
		ttl = defaultDownloadTicketTTL
	}
	return &fileTicketStore{
		tickets: make(map[string]downloadTicket),
		ttl:     ttl,
		now:     time.Now,
	}
}

func (s *fileTicketStore) Mint(path, name, mimeType, owner string) (string, time.Time, error) {
	if s == nil || strings.TrimSpace(path) == "" {
		return "", time.Time{}, errors.New("download ticket path is required")
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	key := ticketHash(token)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowTime().UTC()
	s.purgeLocked(now)
	if len(s.tickets) >= maxDownloadTickets {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range s.tickets {
			if oldestKey == "" || entry.ExpiresAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(s.tickets, oldestKey)
		}
	}
	expiresAt := now.Add(s.ttl)
	s.tickets[key] = downloadTicket{
		Path:      path,
		Name:      name,
		MIMEType:  mimeType,
		Owner:     strings.TrimSpace(owner),
		ExpiresAt: expiresAt,
	}
	return token, expiresAt, nil
}

func (s *fileTicketStore) Lookup(token, owner string) (downloadTicket, bool) {
	if s == nil || strings.TrimSpace(token) == "" {
		return downloadTicket{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowTime().UTC()
	s.purgeLocked(now)
	entry, ok := s.tickets[ticketHash(token)]
	if !ok {
		return downloadTicket{}, false
	}
	if strings.TrimSpace(entry.Owner) != strings.TrimSpace(owner) {
		return downloadTicket{}, false
	}
	return entry, true
}

func (s *fileTicketStore) purgeLocked(now time.Time) {
	for k, entry := range s.tickets {
		if !now.Before(entry.ExpiresAt) {
			delete(s.tickets, k)
		}
	}
}

func (s *fileTicketStore) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func ticketHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) fileTicketsStore() *fileTicketStore {
	s.fileTicketsOnce.Do(func() {
		s.fileTickets = newFileTicketStore(defaultDownloadTicketTTL)
	})
	return s.fileTickets
}

// FileHTTPHandler exposes authenticated streaming binary file transfer routes
// under /files/ alongside the Streamable HTTP MCP handler. It uses a separate
// concurrency budget and transfer deadline so large files do not starve MCP
// JSON-RPC traffic or trip the 32 MiB MCP body limit.
func (s *Server) FileHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/files/auth-check", s.handleFileAuthCheck)
	mux.HandleFunc("/files/download", s.handleFileDownload)
	mux.HandleFunc("/files/upload", s.handleFileUpload)
	mux.HandleFunc("/files/upload-and-stage", s.handleFileUploadAndStage)
	mux.HandleFunc("/files/tickets/", s.handleFileTicketDownload)

	crossOrigin := http.NewCrossOriginProtection()
	return withLoopbackHostCheck(crossOrigin.Handler(withFileTransferControls(mux)))
}

// withLoopbackHostCheck prevents DNS rebinding attacks against /files/* when
// the daemon listens on loopback without a bearer token.
func withLoopbackHostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && localAddr != nil {
			if localHost, _, err := net.SplitHostPort(localAddr.String()); err == nil {
				if ip := net.ParseIP(strings.Trim(localHost, "[]")); ip != nil && ip.IsLoopback() {
					if !isLoopbackRequestHost(r.Host) {
						writeFileJSONError(w, http.StatusForbidden, "non-loopback Host header rejected on loopback listener")
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackRequestHost(hostHeader string) bool {
	host := strings.TrimSpace(hostHeader)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func withFileTransferControls(next http.Handler) http.Handler {
	sem := make(chan struct{}, daemonFileConcurrencyLimit())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Lightweight auth check should not queue behind large streaming transfers.
		if r.URL.Path == "/files/auth-check" {
			next.ServeHTTP(w, r)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-r.Context().Done():
			return
		default:
			w.Header().Set("Retry-After", "1")
			writeFileJSONError(w, http.StatusTooManyRequests, "Google Workspace file transfer concurrency limit reached")
			return
		}
		ctx := r.Context()
		cancel := func() {}
		deadline, hasDeadline := ctx.Deadline()
		if !hasDeadline {
			timeout := daemonFileTimeout()
			deadline = time.Now().Add(timeout)
			ctx, cancel = context.WithDeadline(ctx, deadline)
		}
		defer cancel()
		// Enforce socket-level read/write deadlines so stalled clients cannot
		// hold a file-transfer slot or keep-alive handler goroutine past timeout.
		// Do not clear ReadDeadline on return: net/http resets read deadlines
		// before the next keep-alive request, whereas clearing it early causes
		// finishRequest() body draining to block forever on stalled uploads.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline.Add(2 * time.Second))
		defer func() {
			if ctx.Err() == nil {
				_ = rc.SetWriteDeadline(time.Time{})
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func daemonFileConcurrencyLimit() int {
	value := positiveEnvInt("GOOGLE_WORKSPACE_MCP_MAX_FILE_CONCURRENCY", defaultDaemonFileConcurrency)
	if value > 32 {
		return 32
	}
	return value
}

func daemonFileTimeout() time.Duration {
	value := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_FILE_TIMEOUT"))
	if value == "" {
		return defaultDaemonFileTimeout
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return defaultDaemonFileTimeout
	}
	if d > 60*time.Minute {
		return 60 * time.Minute
	}
	return d
}

func httpPrincipal(r *http.Request) string {
	if r == nil {
		return ""
	}
	if info := sdkauth.TokenInfoFromContext(r.Context()); info != nil {
		return strings.TrimSpace(info.UserID)
	}
	return ""
}

func (s *Server) handleFileAuthCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeFileJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"file_bridge":   true,
			"authenticated": httpPrincipal(r) != "",
		})
	}
}

type fileDownloadRequest struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFileJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s == nil || s.Dispatcher == nil {
		writeFileJSONError(w, http.StatusServiceUnavailable, services.ErrUnavailable.Error())
		return
	}
	var req fileDownloadRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("decode download request: %v", err))
		return
	}
	req.Tool = strings.TrimSpace(req.Tool)
	if req.Arguments == nil {
		req.Arguments = map[string]any{}
	}
	descriptor, ok := s.lookupDownloadDescriptor(req.Tool)
	if !ok {
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported download tool %q", req.Tool))
		return
	}
	inputSchema := registry.InputSchema(descriptor)
	if err := registry.ValidateInputForTool(descriptor, inputSchema, req.Arguments); err != nil {
		s.Staged.AuditToolCall(req.Tool, "file_bridge", "invalid_arguments", false)
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("%s: invalid arguments: %v", req.Tool, err))
		return
	}

	stream, err := s.Dispatcher.OpenDownloadStream(r.Context(), req.Tool, req.Arguments, r.Header.Get("Range"))
	if err != nil {
		s.Staged.AuditToolCall(req.Tool, "file_bridge", "call_failed", false)
		writeFileJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer stream.Body.Close()

	metaBytes, err := json.Marshal(stream.Meta)
	if err != nil {
		writeFileJSONError(w, http.StatusInternalServerError, "encode download metadata")
		return
	}
	contentType := stream.Meta.ExportMIMEType
	if contentType == "" {
		contentType = stream.Meta.MIMEType
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(HeaderFileMeta, base64.RawURLEncoding.EncodeToString(metaBytes))
	if stream.Meta.SupportsRange {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if stream.Meta.ContentRange != "" {
		w.Header().Set("Content-Range", stream.Meta.ContentRange)
	}
	if stream.Meta.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(stream.Meta.ContentLength, 10))
	}
	status := stream.Meta.StatusCode
	if status != http.StatusPartialContent {
		status = http.StatusOK
	}
	w.WriteHeader(status)

	written, copyErr := io.Copy(w, io.LimitReader(stream.Body, stream.Meta.MaxBytes+1))
	if copyErr != nil || written > stream.Meta.MaxBytes || (stream.Meta.ContentLength >= 0 && written != stream.Meta.ContentLength) {
		s.Staged.AuditToolCall(req.Tool, "file_bridge", "stream_failed", false)
		// Abort the HTTP response stream after headers have been committed so
		// chunked/unknown-length clients never observe a clean EOF on truncated data.
		panic(http.ErrAbortHandler)
	}
	s.Staged.AuditToolCall(req.Tool, "file_bridge", "streamed", true)
}

func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeFileJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s == nil || s.Dispatcher == nil || s.Dispatcher.Uploads == nil {
		writeFileJSONError(w, http.StatusServiceUnavailable, "upload store is not configured")
		return
	}
	name := decodeHeaderName(r.Header.Get(HeaderUploadName))
	if name == "" {
		name = strings.TrimSpace(r.URL.Query().Get("name"))
	}
	if name == "" {
		name = "upload.bin"
	}
	owner := httpPrincipal(r)
	expectedSHA := strings.TrimSpace(r.Header.Get(HeaderUploadSHA256))
	meta, err := s.Dispatcher.Uploads.Ingest(r.Context(), owner, name, expectedSHA, r.ContentLength, r.Body)
	if err != nil {
		s.Staged.AuditToolCall("files_upload", "file_bridge", "upload_failed", false)
		writeFileJSONError(w, uploadErrorStatus(err), err.Error())
		return
	}
	s.Staged.AuditToolCall("files_upload", "file_bridge", "uploaded", true)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"upload_id":  services.FormatUploadURI(meta.ID),
		"name":       meta.Name,
		"size":       meta.Size,
		"sha256":     meta.SHA256,
		"expires_at": meta.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

type uploadAndStageHeader struct {
	Tool           string         `json:"tool"`
	Arguments      map[string]any `json:"arguments"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

func (s *Server) handleFileUploadAndStage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFileJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s == nil || s.Dispatcher == nil || s.Dispatcher.Uploads == nil {
		writeFileJSONError(w, http.StatusServiceUnavailable, "upload store is not configured")
		return
	}
	rawHeader := strings.TrimSpace(r.Header.Get(HeaderStageRequest))
	if rawHeader == "" {
		writeFileJSONError(w, http.StatusBadRequest, HeaderStageRequest+" header is required")
		return
	}
	decodedHeader, err := base64.RawURLEncoding.DecodeString(rawHeader)
	if err != nil {
		writeFileJSONError(w, http.StatusBadRequest, "invalid "+HeaderStageRequest+" encoding")
		return
	}
	var stageReq uploadAndStageHeader
	if err := json.Unmarshal(decodedHeader, &stageReq); err != nil {
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("decode stage request: %v", err))
		return
	}
	stageReq.Tool = strings.TrimSpace(stageReq.Tool)
	if stageReq.Tool != "google_drive_upload" && stageReq.Tool != "google_drive_replace_content" {
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported upload-and-stage tool %q", stageReq.Tool))
		return
	}
	descriptor, ok := s.lookupManifestDescriptor(stageReq.Tool)
	if !ok {
		writeFileJSONError(w, http.StatusNotFound, fmt.Sprintf("tool %q is not enabled", stageReq.Tool))
		return
	}
	args := stageReq.Arguments
	if args == nil {
		args = map[string]any{}
	}
	args, err = normalizeCompatibilityArguments(descriptor, args)
	if err != nil {
		writeFileJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Strip internal keys and any raw source before preliminary argument checks.
	cleanArgs := stripInternalKeys(args)
	delete(cleanArgs, "source")
	delete(cleanArgs, "local_path")

	uploadName := decodeHeaderName(r.Header.Get(HeaderUploadName))
	if uploadName == "" {
		if n, ok := cleanArgs["name"].(string); ok {
			uploadName = strings.TrimSpace(n)
		}
	}
	if uploadName == "" {
		uploadName = "upload.bin"
	}
	if stageReq.Tool == "google_drive_upload" {
		if n, ok := cleanArgs["name"].(string); !ok || strings.TrimSpace(n) == "" {
			cleanArgs["name"] = uploadName
		}
	}

	// Validate non-source mutation arguments BEFORE streaming the upload bytes
	// so invalid calls (e.g. missing replace_acknowledged) fail fast.
	probeArgs := make(map[string]any, len(cleanArgs)+1)
	for k, v := range cleanArgs {
		probeArgs[k] = v
	}
	probeArgs["source"] = services.UploadURIPrefix + "00000000000000000000000000000000"
	inputSchema := registry.InputSchema(descriptor)
	if err := registry.ValidateInputForTool(descriptor, inputSchema, probeArgs); err != nil {
		s.Staged.AuditToolCall(stageReq.Tool, "file_bridge", "invalid_arguments", false)
		writeFileJSONError(w, http.StatusBadRequest, fmt.Sprintf("%s: invalid arguments: %v", stageReq.Tool, err))
		return
	}
	if err := s.Dispatcher.ValidateMutationArguments(stageReq.Tool, probeArgs); err != nil {
		s.Staged.AuditToolCall(stageReq.Tool, "file_bridge", "invalid_arguments", false)
		writeFileJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	owner := httpPrincipal(r)
	expectedSHA := strings.TrimSpace(r.Header.Get(HeaderUploadSHA256))
	meta, err := s.Dispatcher.Uploads.Ingest(r.Context(), owner, uploadName, expectedSHA, r.ContentLength, r.Body)
	if err != nil {
		s.Staged.AuditToolCall(stageReq.Tool, "file_bridge", "upload_failed", false)
		writeFileJSONError(w, uploadErrorStatus(err), err.Error())
		return
	}

	cleanArgs["source"] = services.FormatUploadURI(meta.ID)
	if stageReq.IdempotencyKey != "" {
		cleanArgs["idempotency_key"] = stageReq.IdempotencyKey
	}
	idempotencyKey := strings.TrimSpace(stageReq.IdempotencyKey)
	if idempotencyKey == "" {
		if rawKey, exists := cleanArgs["idempotency_key"]; exists {
			if text, ok := rawKey.(string); ok {
				idempotencyKey = strings.TrimSpace(text)
			}
		}
	}

	envelope, stageErr := stageManifestWrite(r.Context(), s, s.Dispatcher, descriptor, cleanArgs, owner, idempotencyKey)
	if stageErr != nil {
		s.Dispatcher.Uploads.Delete(meta.ID)
		writeFileJSONError(w, http.StatusBadRequest, stageErr.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(envelope)
}

func (s *Server) handleFileTicketDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeFileJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/files/tickets/")
	if token == "" || strings.Contains(token, "/") {
		writeFileJSONError(w, http.StatusNotFound, "download ticket not found")
		return
	}
	owner := httpPrincipal(r)
	entry, ok := s.fileTicketsStore().Lookup(token, owner)
	if !ok {
		writeFileJSONError(w, http.StatusNotFound, "download ticket not found or expired")
		return
	}
	file, err := os.Open(entry.Path)
	if err != nil {
		writeFileJSONError(w, http.StatusNotFound, "downloaded file no longer exists")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeFileJSONError(w, http.StatusNotFound, "downloaded file unavailable")
		return
	}
	name := filepath.Base(entry.Path)
	if entry.Name != "" {
		name = filepath.Base(entry.Name)
	}
	safeDispositionName := strings.NewReplacer(`"`, "_", `\`, "_", "\r", "_", "\n", "_").Replace(name)
	w.Header().Set("Content-Type", safeTicketContentType(entry.MIMEType))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeDispositionName))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func safeTicketContentType(mimeType string) string {
	lower := strings.ToLower(strings.TrimSpace(mimeType))
	if semi := strings.IndexByte(lower, ';'); semi >= 0 {
		lower = strings.TrimSpace(lower[:semi])
	}
	if lower == "" {
		return "application/octet-stream"
	}
	// Never serve active web documents (HTML, SVG, raw XML, scripts) inline
	// under the daemon origin, while preserving Office openxml formats.
	if strings.Contains(lower, "html") ||
		strings.Contains(lower, "svg") ||
		strings.Contains(lower, "javascript") ||
		strings.Contains(lower, "ecmascript") ||
		lower == "text/xml" ||
		lower == "application/xml" ||
		strings.HasSuffix(lower, "+xml") {
		return "application/octet-stream"
	}
	return mimeType
}

func (s *Server) lookupDownloadDescriptor(name string) (registry.LegacyTool, bool) {
	if name != "google_drive_download" && name != "google_drive_revision_download" && name != "google_gmail_attachment_download" {
		return registry.LegacyTool{}, false
	}
	return s.lookupManifestDescriptor(name)
}

func (s *Server) lookupManifestDescriptor(name string) (registry.LegacyTool, bool) {
	if !toolAllowedByProfile(s.Exposure, name) {
		return registry.LegacyTool{}, false
	}
	manifest, err := registry.Load()
	if err != nil {
		return registry.LegacyTool{}, false
	}
	for _, descriptor := range manifest.LegacyTools {
		if descriptor.Name == name {
			return descriptor, true
		}
	}
	return registry.LegacyTool{}, false
}

func decodeHeaderName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "base64:") {
		if decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, "base64:")); err == nil && len(decoded) > 0 {
			return string(decoded)
		}
	}
	return raw
}

func uploadErrorStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "exceeds"), strings.Contains(msg, "quota"):
		return http.StatusRequestEntityTooLarge
	case strings.Contains(msg, "mismatch"), strings.Contains(msg, "invalid"), strings.Contains(msg, "required"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func writeFileJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message})
}

func stripInternalKeys(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		if strings.HasPrefix(key, "__") {
			continue
		}
		out[key] = value
	}
	return out
}

func attachDownloadTicket(server *Server, owner string, value any) {
	if server == nil || !server.daemonMode {
		return
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return
	}
	path, _ := obj["path"].(string)
	if strings.TrimSpace(path) == "" {
		return
	}
	name := filepath.Base(path)
	mimeType, _ := obj["export_mime"].(string)
	if strings.TrimSpace(mimeType) == "" {
		mimeType, _ = obj["mimeType"].(string)
	}
	token, expiresAt, err := server.fileTicketsStore().Mint(path, name, mimeType, owner)
	if err != nil {
		return
	}
	obj["download_path"] = "/files/tickets/" + token
	obj["download_expires_at"] = expiresAt.UTC().Format(time.RFC3339)
}

func cleanupStagedUploadBlob(dispatcher *services.Dispatcher, op staging.Operation) {
	if dispatcher == nil || dispatcher.Uploads == nil {
		return
	}
	if op.Tool != "google_drive_upload" && op.Tool != "google_drive_replace_content" {
		return
	}
	raw, _ := op.Args["source"].(string)
	if raw == "" {
		raw, _ = op.Args["local_path"].(string)
	}
	if !services.IsUploadURI(raw) {
		return
	}
	if id, err := services.ParseUploadID(raw); err == nil {
		dispatcher.Uploads.DeleteForOperation(id, op.ID)
	}
}
