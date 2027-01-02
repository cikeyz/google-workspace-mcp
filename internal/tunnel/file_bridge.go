package tunnel

import (
	"bytes"
	"context"
	"crypto/md5"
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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultBridgeMaxDownloadMiB = int64(512)
	defaultBridgeMaxUploadMiB   = int64(64)
	maxBridgeMaxDownloadMiB     = int64(2048)
	maxBridgeMaxUploadMiB       = int64(512)
	bridgeAuthCacheTTL          = 60 * time.Second
	maxBridgeJSONRPCBytes       = 1 << 20
	maxDownloadResumeRetries    = 2
)

const (
	bridgeHeaderFileMeta     = "X-Workspace-File-Meta"
	bridgeHeaderUploadName   = "X-Workspace-Upload-Name"
	bridgeHeaderUploadSHA256 = "X-Workspace-Upload-SHA256"
	bridgeHeaderStageRequest = "X-Workspace-Stage-Request"
)

var (
	bridgeUnsafeName   = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	bridgeReservedName = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])(?:\..*)?$`)
)

// FileBridgeConfig configures optional transparent local file bridging for a
// Google Workspace MCP forward. When enabled, download and upload tool calls
// stream binary bytes directly between the daemon and local disk without
// leaving files stranded on the remote host.
type FileBridgeConfig struct {
	Enabled        bool     `json:"enabled"`
	DownloadDir    string   `json:"downloadDir"`
	UploadRoots    []string `json:"uploadRoots,omitempty"`
	MaxDownloadMiB int64    `json:"maxDownloadMiB,omitempty"`
	MaxUploadMiB   int64    `json:"maxUploadMiB,omitempty"`
}

func (c *FileBridgeConfig) maxDownloadBytes() int64 {
	if c != nil && c.MaxDownloadMiB > 0 {
		return c.MaxDownloadMiB << 20
	}
	return defaultBridgeMaxDownloadMiB << 20
}

func (c *FileBridgeConfig) maxUploadBytes() int64 {
	if c != nil && c.MaxUploadMiB > 0 {
		return c.MaxUploadMiB << 20
	}
	return defaultBridgeMaxUploadMiB << 20
}

type bridgeDownloadMeta struct {
	Tool              string `json:"tool"`
	FileID            string `json:"file_id,omitempty"`
	RevisionID        string `json:"revision_id,omitempty"`
	Name              string `json:"name"`
	SuggestedFilename string `json:"suggested_filename"`
	MIMEType          string `json:"mimeType"`
	Size              int64  `json:"size"`
	ContentLength     int64  `json:"content_length"`
	ContentRange      string `json:"content_range,omitempty"`
	StatusCode        int    `json:"status_code"`
	Exported          bool   `json:"exported,omitempty"`
	KeepForever       bool   `json:"keepForever,omitempty"`
	ExpectedSHA256    string `json:"expected_sha256,omitempty"`
	ExpectedMD5       string `json:"expected_md5,omitempty"`
	SupportsRange     bool   `json:"supports_range,omitempty"`
	MaxBytes          int64  `json:"max_bytes"`
}

type fileBridgeHandler struct {
	name         string
	next         http.Handler
	rt           http.RoundTripper
	cfg          FileBridgeConfig
	blockedPaths []string
	crossOrigin  *http.CrossOriginProtection
	log          *FileLogger
	authMu       sync.Mutex
	authCache    map[string]time.Time
	now          func() time.Time
}

func newFileBridgeHandler(
	name string,
	next http.Handler,
	rt http.RoundTripper,
	cfg FileBridgeConfig,
	blockedPaths []string,
	log *FileLogger,
) http.Handler {
	resolvedBlocked := make([]string, 0, len(blockedPaths))
	for _, p := range blockedPaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			if eval, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
				resolvedBlocked = append(resolvedBlocked, eval)
			} else {
				resolvedBlocked = append(resolvedBlocked, abs)
			}
		}
	}
	return &fileBridgeHandler{
		name:         name,
		next:         next,
		rt:           rt,
		cfg:          cfg,
		blockedPaths: resolvedBlocked,
		crossOrigin:  http.NewCrossOriginProtection(),
		log:          log,
		authCache:    make(map[string]time.Time),
		now:          time.Now,
	}
}

type jsonRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type toolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

func (h *fileBridgeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Reject non-loopback Host headers locally before forwarding or handling
	// any bridged request so DNS rebinding cannot bypass daemon Host checks.
	if !isBridgeLoopbackHost(r.Host) {
		http.Error(w, "non-loopback Host header rejected on loopback proxy", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/mcp" && r.URL.Path != "/") {
		h.next.ServeHTTP(w, r)
		return
	}
	if r.ContentLength > maxBridgeJSONRPCBytes {
		h.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBridgeJSONRPCBytes+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxBridgeJSONRPCBytes {
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		h.next.ServeHTTP(w, r)
		return
	}

	var rpc jsonRPCEnvelope
	if err := json.Unmarshal(body, &rpc); err != nil || rpc.Method != "tools/call" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		h.next.ServeHTTP(w, r)
		return
	}
	var params toolCallParams
	if err := json.Unmarshal(rpc.Params, &params); err != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		h.next.ServeHTTP(w, r)
		return
	}

	switch params.Name {
	case "google_drive_download", "google_drive_revision_download", "google_gmail_attachment_download":
		if err := h.crossOrigin.Check(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		h.handleDownload(w, r, rpc.ID, params)
	case "google_drive_upload", "google_drive_replace_content":
		if err := h.crossOrigin.Check(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if h.shouldPassThroughUpload(params.Arguments) {
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			h.next.ServeHTTP(w, r)
			return
		}
		h.handleUploadAndStage(w, r, rpc.ID, params)
	default:
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		h.next.ServeHTTP(w, r)
	}
}

func (h *fileBridgeHandler) shouldPassThroughUpload(args map[string]any) bool {
	if args == nil {
		return false
	}
	src, _ := args["source"].(string)
	if strings.TrimSpace(src) == "" {
		src, _ = args["local_path"].(string)
	}
	return strings.HasPrefix(strings.TrimSpace(src), "upload://")
}

func (h *fileBridgeHandler) handleDownload(w http.ResponseWriter, r *http.Request, rpcID json.RawMessage, params toolCallParams) {
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"tool":      params.Name,
		"arguments": params.Arguments,
	})
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}

	resp, err := h.sendBridgeRequest(r.Context(), http.MethodPost, "/files/download", payload, r.Host, r.Header, "")
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("file bridge download request failed: %w", err))
		return
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		copyUpstreamErrorResponse(w, resp)
		return
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotAcceptable {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, errors.New("remote daemon does not support file bridge (/files/download); upgrade the daemon or disable fileBridge"))
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		errMsg := readUpstreamErrorMessage(resp)
		writeBridgeToolError(w, rpcID, params.Name, errors.New(errMsg))
		return
	}

	meta, err := decodeDownloadMeta(resp.Header.Get(bridgeHeaderFileMeta))
	if err != nil {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("invalid daemon file metadata: %w", err))
		return
	}

	maxBytes := h.cfg.maxDownloadBytes()
	if meta.MaxBytes > 0 && meta.MaxBytes < maxBytes {
		maxBytes = meta.MaxBytes
	}
	if meta.ContentLength > maxBytes {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("download exceeds local fileBridge maxDownloadMiB (%d bytes)", maxBytes))
		return
	}
	if err := os.MkdirAll(h.cfg.DownloadDir, 0o700); err != nil {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("create local downloadDir: %w", err))
		return
	}

	tmp, err := os.CreateTemp(h.cfg.DownloadDir, ".google-workspace-download-*.part")
	if err != nil {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("create local download temp file: %w", err))
		return
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	_ = tmp.Chmod(0o600)

	shaHasher := sha256.New()
	md5Hasher := md5.New()
	writer := io.MultiWriter(tmp, shaHasher, md5Hasher)

	written, streamErr := copyBoundedStream(writer, resp.Body, maxBytes+1)
	_ = resp.Body.Close()

	// Resume interrupted binary Drive downloads via Range header when supported.
	expectedTotal := meta.Size
	if expectedTotal < 0 && meta.ContentLength >= 0 {
		expectedTotal = meta.ContentLength
	}
	for attempt := 0; streamErr != nil && meta.SupportsRange && written > 0 && written <= maxBytes && attempt < maxDownloadResumeRetries; attempt++ {
		if r.Context().Err() != nil {
			break
		}
		rangeHdr := fmt.Sprintf("bytes=%d-", written)
		resumeResp, resumeErr := h.sendBridgeRequest(r.Context(), http.MethodPost, "/files/download", payload, r.Host, r.Header, rangeHdr)
		if resumeErr != nil {
			streamErr = resumeErr
			continue
		}
		rangeEnd, rangeTotal, rangeOK := parseResumeContentRange(resumeResp.Header.Get("Content-Range"), written, expectedTotal)
		if resumeResp.StatusCode != http.StatusPartialContent || !rangeOK {
			_ = resumeResp.Body.Close()
			break
		}
		if expectedTotal < 0 {
			expectedTotal = rangeTotal
		}
		rangeLen := rangeEnd - written + 1
		if written+rangeLen > maxBytes {
			_ = resumeResp.Body.Close()
			streamErr = fmt.Errorf("download exceeds maxDownloadMiB (%d bytes)", maxBytes)
			break
		}
		n, copyErr := copyBoundedStream(writer, resumeResp.Body, rangeLen+1)
		_ = resumeResp.Body.Close()
		if n > rangeLen {
			streamErr = fmt.Errorf("resumed range exceeded declared Content-Range length (%d > %d)", n, rangeLen)
			break
		}
		written += n
		if copyErr == nil && n != rangeLen {
			streamErr = fmt.Errorf("resumed range ended at %d bytes, expected %d", written, rangeEnd+1)
			continue
		}
		streamErr = copyErr
	}

	if closeErr := tmp.Close(); streamErr == nil {
		streamErr = closeErr
	}
	if streamErr != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("stream downloaded file to laptop: %w", streamErr))
		return
	}
	if written > maxBytes {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("download exceeds maxDownloadMiB (%d bytes)", maxBytes))
		return
	}
	if expectedTotal >= 0 && !meta.Exported && params.Name != "google_gmail_attachment_download" && written != expectedTotal {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("downloaded file truncated: expected %d bytes, got %d", expectedTotal, written))
		return
	}
	if meta.Exported && meta.ContentLength >= 0 && written != meta.ContentLength {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("exported file truncated: expected %d bytes, got %d", meta.ContentLength, written))
		return
	}

	shaHex := hex.EncodeToString(shaHasher.Sum(nil))
	md5Hex := hex.EncodeToString(md5Hasher.Sum(nil))
	if params.Name == "google_drive_download" && !meta.Exported && meta.ExpectedSHA256 != "" && !strings.EqualFold(meta.ExpectedSHA256, shaHex) {
		writeBridgeToolError(w, rpcID, params.Name, errors.New("downloaded bytes do not match Drive's SHA-256 checksum"))
		return
	}
	if params.Name == "google_drive_revision_download" && meta.ExpectedMD5 != "" && !strings.EqualFold(meta.ExpectedMD5, md5Hex) {
		writeBridgeToolError(w, rpcID, params.Name, errors.New("downloaded revision does not match the revision MD5 checksum"))
		return
	}

	suggested := bridgeSafeLeaf(meta.SuggestedFilename)
	if suggested == "" {
		suggested = bridgeSafeLeaf(meta.Name)
	}
	if suggested == "" {
		suggested = "download"
	}
	outPath, err := bridgePublishDownload(tmpPath, filepath.Join(h.cfg.DownloadDir, suggested))
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}

	var result map[string]any
	switch params.Name {
	case "google_drive_download":
		result = map[string]any{
			"path":     outPath,
			"name":     meta.Name,
			"mimeType": meta.MIMEType,
			"size":     written,
			"exported": meta.Exported,
		}
		if meta.Exported {
			result["sha256_verified"] = nil
		} else {
			result["sha256"] = shaHex
			result["sha256_verified"] = meta.ExpectedSHA256 != ""
		}
	case "google_drive_revision_download":
		result = map[string]any{
			"file_id":      meta.FileID,
			"revision_id":  meta.RevisionID,
			"path":         outPath,
			"name":         meta.Name,
			"mimeType":     meta.MIMEType,
			"size":         written,
			"keepForever":  meta.KeepForever,
			"md5_verified": meta.ExpectedMD5 != "",
		}
	case "google_gmail_attachment_download":
		result = map[string]any{
			"path":     outPath,
			"name":     filepath.Base(outPath),
			"mimeType": meta.MIMEType,
			"size":     written,
		}
	}
	writeBridgeToolResult(w, rpcID, result)
}

func (h *fileBridgeHandler) handleUploadAndStage(w http.ResponseWriter, r *http.Request, rpcID json.RawMessage, params toolCallParams) {
	// Authenticate caller BEFORE touching any local laptop file so an
	// unauthenticated local process cannot probe or read files through the bridge.
	if status, body, contentType, ok := h.verifyBearerBeforeFileRead(r.Context(), r.Host, r.Header); !ok {
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotAcceptable {
			writeBridgeToolError(w, rpcID, params.Name, errors.New("remote daemon does not support file bridge (/files/auth-check); upgrade the daemon or disable fileBridge"))
			return
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}

	args := params.Arguments
	if args == nil {
		args = map[string]any{}
	}
	idempotencyKey, idempErr := resolveBridgeIdempotencyKey(args, params.Meta)
	if idempErr != nil {
		writeBridgeToolError(w, rpcID, params.Name, idempErr)
		return
	}
	srcPath, err := extractBridgeSourcePath(args)
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}
	file, info, baseName, err := h.openLocalUploadFile(srcPath)
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}
	defer file.Close()

	hasher := sha256.New()
	size, err := io.Copy(hasher, io.LimitReader(file, h.cfg.maxUploadBytes()+1))
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("hash local file: %w", err))
		return
	}
	if size > h.cfg.maxUploadBytes() {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("local file exceeds fileBridge maxUploadMiB (%d bytes)", h.cfg.maxUploadBytes()))
		return
	}
	if size != info.Size() {
		writeBridgeToolError(w, rpcID, params.Name, errors.New("local file changed while reading for upload; try again"))
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("rewind local file: %w", err))
		return
	}
	shaHex := hex.EncodeToString(hasher.Sum(nil))

	// Strip absolute laptop paths before sending stage arguments to the VPS.
	cleanArgs := make(map[string]any, len(args))
	for k, v := range args {
		if k == "source" || k == "local_path" {
			continue
		}
		cleanArgs[k] = v
	}
	if params.Name == "google_drive_upload" {
		if existingName, _ := cleanArgs["name"].(string); strings.TrimSpace(existingName) == "" {
			cleanArgs["name"] = baseName
		}
	}

	stageHeaderPayload, err := json.Marshal(map[string]any{
		"tool":            params.Name,
		"arguments":       cleanArgs,
		"idempotency_key": idempotencyKey,
	})
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://127.0.0.1/files/upload-and-stage", file)
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, err)
		return
	}
	upReq.ContentLength = size
	upReq.Host = r.Host
	upReq.Header.Set("Content-Type", "application/octet-stream")
	if authHdr := r.Header.Get("Authorization"); authHdr != "" {
		upReq.Header.Set("Authorization", authHdr)
	}
	upReq.Header.Set(bridgeHeaderUploadName, "base64:"+base64.RawURLEncoding.EncodeToString([]byte(baseName)))
	upReq.Header.Set(bridgeHeaderUploadSHA256, shaHex)
	upReq.Header.Set(bridgeHeaderStageRequest, base64.RawURLEncoding.EncodeToString(stageHeaderPayload))

	resp, err := h.rt.RoundTrip(upReq)
	if err != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("file bridge upload request failed: %w", err))
		return
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		copyUpstreamErrorResponse(w, resp)
		return
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotAcceptable {
		_ = resp.Body.Close()
		writeBridgeToolError(w, rpcID, params.Name, errors.New("remote daemon does not support file bridge (/files/upload-and-stage); upgrade the daemon or disable fileBridge"))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := readUpstreamErrorMessage(resp)
		writeBridgeToolError(w, rpcID, params.Name, errors.New(errMsg))
		return
	}
	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("read upload-and-stage response: %w", readErr))
		return
	}
	var envelope map[string]any
	if err := json.Unmarshal(bodyBytes, &envelope); err != nil {
		writeBridgeToolError(w, rpcID, params.Name, fmt.Errorf("decode upload-and-stage response: %w", err))
		return
	}
	writeBridgeToolResult(w, rpcID, envelope)
}

func (h *fileBridgeHandler) verifyBearerBeforeFileRead(ctx context.Context, host string, headers http.Header) (int, []byte, string, bool) {
	authHdr := strings.TrimSpace(headers.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(authHdr), "bearer ") || strings.TrimSpace(authHdr[7:]) == "" {
		return http.StatusUnauthorized, []byte("bearer authentication is required before local file access"), "text/plain; charset=utf-8", false
	}
	sum := sha256.Sum256([]byte(authHdr))
	cacheKey := hex.EncodeToString(sum[:])
	h.authMu.Lock()
	if exp, ok := h.authCache[cacheKey]; ok && h.now().Before(exp) {
		h.authMu.Unlock()
		return http.StatusOK, nil, "", true
	}
	h.authMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/files/auth-check", nil)
	if err != nil {
		return http.StatusInternalServerError, []byte(err.Error()), "text/plain; charset=utf-8", false
	}
	req.Host = host
	req.Header.Set("Authorization", authHdr)
	resp, err := h.rt.RoundTrip(req)
	if err != nil {
		return http.StatusBadGateway, []byte(fmt.Sprintf("%s: auth check failed (%v)", h.name, err)), "text/plain; charset=utf-8", false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, body, resp.Header.Get("Content-Type"), false
	}
	var authStatus struct {
		OK            bool `json:"ok"`
		FileBridge    bool `json:"file_bridge"`
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(body, &authStatus); err != nil || !authStatus.OK || !authStatus.FileBridge {
		return http.StatusNotFound, []byte("remote daemon does not support file bridge (/files/auth-check)"), "text/plain; charset=utf-8", false
	}
	if !authStatus.Authenticated {
		return http.StatusUnauthorized, []byte("remote daemon did not confirm bearer authentication; refusing local file read"), "text/plain; charset=utf-8", false
	}
	h.authMu.Lock()
	h.authCache[cacheKey] = h.now().Add(bridgeAuthCacheTTL)
	h.authMu.Unlock()
	return http.StatusOK, nil, "", true
}

func (h *fileBridgeHandler) openLocalUploadFile(rawPath string) (*os.File, os.FileInfo, string, error) {
	if len(h.cfg.UploadRoots) == 0 {
		return nil, nil, "", errors.New("fileBridge.uploadRoots is empty; configure at least one allowed laptop upload root to upload local files")
	}
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return nil, nil, "", errors.New("source or local_path is required")
	}
	// Reject UNC and Windows device paths BEFORE touching the filesystem so
	// prompt-injected paths cannot trigger outbound SMB authentication.
	if isBridgeUNCOrDevicePath(rawPath) {
		return nil, nil, "", errors.New("UNC and device paths are not allowed for local uploads")
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve local source path: %w", err)
	}
	if isBridgeUNCOrDevicePath(absPath) {
		return nil, nil, "", errors.New("UNC and device paths are not allowed for local uploads")
	}

	// Lexical root containment check BEFORE calling EvalSymlinks on target.
	var matchedRoot string
	for _, root := range h.cfg.UploadRoots {
		absRoot, absErr := filepath.Abs(root)
		if absErr != nil {
			continue
		}
		if pathWithinRoot(absRoot, absPath) {
			matchedRoot = absRoot
			break
		}
	}
	if matchedRoot == "" {
		return nil, nil, "", errors.New("local source path must be inside one of fileBridge.uploadRoots")
	}

	resolvedRoot, err := filepath.EvalSymlinks(matchedRoot)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve fileBridge upload root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve local source symlinks: %w", err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, nil, "", errors.New("local source path escapes fileBridge.uploadRoots")
	}

	// Open through os.OpenRoot to enforce kernel-level traversal/symlink safety.
	rootDir, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, nil, "", fmt.Errorf("open fileBridge upload root: %w", err)
	}
	file, openErr := rootDir.Open(rel)
	_ = rootDir.Close()
	if openErr != nil {
		return nil, nil, "", fmt.Errorf("open local source path: %w", openErr)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, "", fmt.Errorf("stat local source path: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, "", errors.New("local source path must reference a regular file")
	}
	if info.Size() > h.cfg.maxUploadBytes() {
		_ = file.Close()
		return nil, nil, "", fmt.Errorf("local source file exceeds fileBridge maxUploadMiB (%d bytes)", h.cfg.maxUploadBytes())
	}
	for _, blocked := range h.blockedPaths {
		if pathWithinRoot(blocked, resolved) || samePath(blocked, resolved) {
			_ = file.Close()
			return nil, nil, "", errors.New("local source path points to a protected tunnel file")
		}
		if blockedInfo, statErr := os.Stat(blocked); statErr == nil && os.SameFile(info, blockedInfo) {
			_ = file.Close()
			return nil, nil, "", errors.New("local source path points to a protected tunnel file")
		}
	}
	return file, info, filepath.Base(resolved), nil
}

func (h *fileBridgeHandler) sendBridgeRequest(ctx context.Context, method, path string, body []byte, host string, incomingHeaders http.Header, rangeHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Host = host
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	if authHdr := incomingHeaders.Get("Authorization"); authHdr != "" {
		req.Header.Set("Authorization", authHdr)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	return h.rt.RoundTrip(req)
}

func isBridgeLoopbackHost(hostHeader string) bool {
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

func resolveBridgeIdempotencyKey(args, meta map[string]any) (string, error) {
	metaKey := ""
	if meta != nil {
		if raw, exists := meta["idempotency_key"]; exists && raw != nil {
			text, ok := raw.(string)
			if !ok {
				return "", errors.New("idempotency_key metadata must be a string")
			}
			metaKey = strings.TrimSpace(text)
		}
	}
	argKey := ""
	if raw, exists := args["idempotency_key"]; exists {
		text, ok := raw.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return "", errors.New("idempotency_key must be a non-empty string")
		}
		argKey = strings.TrimSpace(text)
	}
	if metaKey != "" && argKey != "" && metaKey != argKey {
		return "", errors.New("idempotency_key argument and request metadata must match")
	}
	if argKey != "" {
		return argKey, nil
	}
	return metaKey, nil
}

func extractBridgeSourcePath(args map[string]any) (string, error) {
	srcRaw, hasSrc := args["source"]
	legRaw, hasLeg := args["local_path"]
	src, _ := srcRaw.(string)
	leg, _ := legRaw.(string)
	src = strings.TrimSpace(src)
	leg = strings.TrimSpace(leg)
	if hasSrc && hasLeg && src != "" && leg != "" && src != leg {
		return "", errors.New("source and local_path must match when both are supplied")
	}
	if src != "" {
		return src, nil
	}
	if leg != "" {
		return leg, nil
	}
	return "", errors.New("source or local_path is required")
}

func decodeDownloadMeta(encoded string) (bridgeDownloadMeta, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return bridgeDownloadMeta{}, errors.New("missing " + bridgeHeaderFileMeta + " header")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return bridgeDownloadMeta{}, err
	}
	var meta bridgeDownloadMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return bridgeDownloadMeta{}, err
	}
	return meta, nil
}

func isBridgeUNCOrDevicePath(path string) bool {
	if len(path) < 2 {
		return false
	}
	return (path[0] == '\\' || path[0] == '/') && (path[1] == '\\' || path[1] == '/')
}

func parseResumeContentRange(header string, expectedStart, expectedTotal int64) (int64, int64, bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(header, "bytes ")
	slash := strings.IndexByte(spec, '/')
	if slash <= 0 {
		return 0, 0, false
	}
	rangePart := strings.TrimSpace(spec[:slash])
	totalPart := strings.TrimSpace(spec[slash+1:])
	if totalPart == "" || totalPart == "*" {
		return 0, 0, false
	}
	total, err := strconv.ParseInt(totalPart, 10, 64)
	if err != nil || total <= 0 {
		return 0, 0, false
	}
	if expectedTotal >= 0 && total != expectedTotal {
		return 0, 0, false
	}
	dash := strings.IndexByte(rangePart, '-')
	if dash <= 0 {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(rangePart[:dash]), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(rangePart[dash+1:]), 10, 64)
	if err1 != nil || err2 != nil || start != expectedStart || end < start || end >= total {
		return 0, 0, false
	}
	return end, total, true
}

func copyBoundedStream(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	return io.Copy(dst, io.LimitReader(src, limit))
}

func copyUpstreamErrorResponse(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	for _, hdr := range []string{"Content-Type", "WWW-Authenticate"} {
		if val := resp.Header.Get(hdr); val != "" {
			w.Header().Set(hdr, val)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 64<<10))
}

func readUpstreamErrorMessage(resp *http.Response) string {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Error) != "" {
		return parsed.Error
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return fmt.Sprintf("daemon returned HTTP %s", resp.Status)
	}
	return text
}

func writeBridgeToolResult(w http.ResponseWriter, rpcID json.RawMessage, result map[string]any) {
	textBytes, err := json.Marshal(result)
	if err != nil {
		writeBridgeToolError(w, rpcID, "", err)
		return
	}
	writeBridgeJSONRPC(w, rpcID, map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(textBytes)}},
		"structuredContent": result,
	})
}

func writeBridgeToolError(w http.ResponseWriter, rpcID json.RawMessage, tool string, err error) {
	msg := err.Error()
	if tool != "" && !strings.HasPrefix(msg, tool+":") {
		msg = tool + ": " + msg
	}
	writeBridgeJSONRPC(w, rpcID, map[string]any{
		"isError": true,
		"content": []map[string]any{{"type": "text", "text": msg}},
	})
}

func writeBridgeJSONRPC(w http.ResponseWriter, rpcID json.RawMessage, result any) {
	id := rpcID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, "encode JSON-RPC response failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func bridgeSafeLeaf(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	name = strings.TrimSpace(bridgeUnsafeName.ReplaceAllString(name, "_"))
	name = strings.Trim(name, " .")
	if name == "" || name == "." || name == ".." || bridgeReservedName.MatchString(name) {
		return "download"
	}
	return name
}

func bridgeRandomSuffix() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func bridgePublishDownload(tempName, desired string) (string, error) {
	for attempt := 0; attempt < 10; attempt++ {
		candidate := desired
		if attempt > 0 {
			ext := filepath.Ext(desired)
			stem := strings.TrimSuffix(filepath.Base(desired), ext)
			candidate = filepath.Join(filepath.Dir(desired), stem+"-"+bridgeRandomSuffix()+ext)
		}
		if err := os.Link(tempName, candidate); err == nil {
			if err := os.Remove(tempName); err != nil {
				return candidate, fmt.Errorf("download published at %s but temporary cleanup failed: %w", candidate, err)
			}
			return candidate, nil
		} else if !errors.Is(err, os.ErrExist) {
			dst, openErr := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if openErr != nil {
				if errors.Is(openErr, os.ErrExist) {
					continue
				}
				return "", openErr
			}
			src, srcErr := os.Open(tempName)
			if srcErr != nil {
				_ = dst.Close()
				_ = os.Remove(candidate)
				return "", srcErr
			}
			_, copyErr := io.Copy(dst, src)
			_ = src.Close()
			if closeErr := dst.Close(); copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(candidate)
				return "", copyErr
			}
			if rmErr := os.Remove(tempName); rmErr != nil {
				return candidate, fmt.Errorf("download published at %s but temporary cleanup failed: %w", candidate, rmErr)
			}
			return candidate, nil
		}
	}
	return "", errors.New("could not allocate a unique download filename")
}
