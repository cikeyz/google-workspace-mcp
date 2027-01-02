package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultDaemonAddress = "127.0.0.1:8765"
const defaultShimConcurrency = 64
const defaultShimHTTPTimeout = 10 * time.Minute
const defaultDaemonRequestTimeout = 2 * time.Minute
const defaultDaemonConcurrency = 32

var daemonShutdownTimeout = 5 * time.Second

// HTTPHandler exposes one server instance through the MCP Streamable HTTP
// transport. Stateless mode is intentional. The process owns the staged-write
// manager and OAuth client, while each request remains independently usable by
// a thin stdio shim.
func (s *Server) HTTPHandler() http.Handler {
	if s == nil || s.InitError != nil {
		message := "MCP server initialization failed"
		if s != nil && s.InitError != nil {
			message = s.InitError.Error()
		}
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, message, http.StatusInternalServerError)
		})
	}
	s.daemonTelemetry()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return s.MCP
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          32 << 20,
	})
	return http.NewCrossOriginProtection().Handler(handler)
}

// RunDaemon serves the shared per-user server on a loopback listener. The
// listener is never exposed on a non-loopback interface unless the caller
// explicitly supplies one.
func (s *Server) RunDaemon(ctx context.Context, address string) error {
	if s == nil || s.MCP == nil {
		return errors.New("MCP server is required")
	}
	if s.InitError != nil {
		return s.InitError
	}
	if strings.TrimSpace(address) == "" {
		address = defaultDaemonAddress
	}
	token := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN"))
	if token == "" && !(strings.EqualFold(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_ALLOW_INSECURE_LOOPBACK")), "true") && !daemonAddressRequiresAuth(address)) {
		return errors.New("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN is required for daemon mode unless GOOGLE_WORKSPACE_MCP_ALLOW_INSECURE_LOOPBACK=true on a loopback bind")
	}
	if s.Dispatcher != nil {
		s.Dispatcher.RequireUploadRoot = true
	}
	s.daemonMode = true
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen for Google Workspace daemon: %w", err)
	}
	mcpHandler := withLoopbackHostCheck(withDaemonControls(s.HTTPHandler()))
	if telemetry := s.daemonTelemetry(); telemetry != nil {
		mcpHandler = telemetry.wrapHTTP(mcpHandler)
	}
	fileHandler := s.FileHTTPHandler()
	authedMux := http.NewServeMux()
	authedMux.Handle("/files/", fileHandler)
	authedMux.Handle("/", mcpHandler)
	outerMux := http.NewServeMux()
	outerMux.Handle("/favicon.ico", withLoopbackHostCheck(s.FaviconHTTPHandler()))
	outerMux.Handle("/", daemonAuthHandler(authedMux, token))
	server := &http.Server{
		Handler:           outerMux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	return serveDaemon(ctx, server, listener)
}

// withDaemonControls applies process-level resource bounds after
// authentication. Streamable HTTP remains stateless while each request gets a
// deadline and a bounded execution slot. A busy daemon returns a retryable
// status instead of accumulating unbounded work in memory.
func withDaemonControls(next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	sem := make(chan struct{}, daemonConcurrencyLimit())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-r.Context().Done():
			return
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Google Workspace MCP daemon is at its concurrency limit", http.StatusTooManyRequests)
			return
		}
		ctx := r.Context()
		cancel := func() {}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			ctx, cancel = context.WithTimeout(ctx, daemonRequestTimeout())
		}
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func daemonConcurrencyLimit() int {
	value := positiveEnvInt("GOOGLE_WORKSPACE_MCP_MAX_CONCURRENCY", defaultDaemonConcurrency)
	if value > 128 {
		return 128
	}
	return value
}

func daemonRequestTimeout() time.Duration {
	value := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_REQUEST_TIMEOUT"))
	if value == "" {
		return defaultDaemonRequestTimeout
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return defaultDaemonRequestTimeout
	}
	if duration > 15*time.Minute {
		return 15 * time.Minute
	}
	return duration
}

func positiveEnvInt(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func serveDaemon(ctx context.Context, server *http.Server, listener net.Listener) error {
	shutdownDone := make(chan error, 1)
	shutdownStopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-shutdownStopped:
			shutdownDone <- nil
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), daemonShutdownTimeout)
		defer cancel()
		shutdownErr := server.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			if closeErr := server.Close(); closeErr != nil {
				shutdownErr = fmt.Errorf("graceful shutdown: %w; force close: %v", shutdownErr, closeErr)
			}
		}
		shutdownDone <- shutdownErr
	}()
	err := server.Serve(listener)
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		if ctx.Err() != nil {
			return <-shutdownDone
		}
		close(shutdownStopped)
		return nil
	}
	close(shutdownStopped)
	_ = server.Close()
	return err
}

func daemonAddressRequiresAuth(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		if parsed, parseErr := url.Parse("http://" + address); parseErr == nil {
			host = parsed.Hostname()
		} else {
			return true
		}
	}
	host = strings.Trim(host, "[]")
	if host == "" || strings.EqualFold(host, "localhost") {
		return host == ""
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func daemonAuthHandler(next http.Handler, token string) http.Handler {
	if strings.TrimSpace(token) == "" {
		return next
	}
	// Use the SDK middleware so authenticated stateless calls carry a
	// RequestExtra.TokenInfo into tool handlers. The daemon is intentionally
	// single-user, so the principal is a non-reversible hash of the bearer
	// credential. Rotation therefore invalidates access to the prior caller's
	// staged operations without logging or exposing the credential itself.
	principal := daemonTokenPrincipal(token)
	verifier := func(_ context.Context, provided string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		if len(provided) != len(token) || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			return nil, sdkauth.ErrInvalidToken
		}
		return &sdkauth.TokenInfo{UserID: principal}, nil
	}
	return sdkauth.RequireBearerToken(verifier, &sdkauth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
	})(next)
}

func daemonTokenPrincipal(token string) string {
	digest := sha256.Sum256([]byte(token))
	return "daemon:" + hex.EncodeToString(digest[:])
}

// RunStdioShim forwards newline-delimited JSON-RPC messages to a running
// daemon. It keeps the normal MCP stdio contract for clients while allowing a
// single daemon process to own tokens, HTTP pools, hosted sessions, and staged
// writes.
func RunStdioShim(ctx context.Context, endpoint string, input io.Reader, output io.Writer) error {
	return runStdioShim(ctx, endpoint, input, output, defaultShimConcurrency)
}

func runStdioShim(ctx context.Context, endpoint string, input io.Reader, output io.Writer, concurrencyLimit int) error {
	if strings.TrimSpace(endpoint) == "" {
		return errors.New("daemon endpoint is required")
	}
	if input == nil || output == nil {
		return errors.New("stdio input and output are required")
	}
	if concurrencyLimit <= 0 {
		return errors.New("stdio shim concurrency limit must be positive")
	}
	// Keep a hung daemon from blocking the stdio client forever when the caller
	// does not attach a request deadline. MCP cancellation still aborts requests
	// earlier through the request context.
	httpClient := &http.Client{Timeout: defaultShimHTTPTimeout}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 32<<20)
	var sessionID string
	var negotiatedVersion string
	var sessionMu sync.Mutex
	var pendingMu sync.Mutex
	pending := make(map[string]context.CancelFunc)
	var outputMu sync.Mutex
	var outputErr error
	var requests sync.WaitGroup
	requestSlots := make(chan struct{}, concurrencyLimit)
	initialized := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if requestID, ok := shimCancelRequestID(line); ok {
			pendingMu.Lock()
			cancel := pending[requestID]
			pendingMu.Unlock()
			if cancel != nil {
				cancel()
			}
			continue
		}
		lineCopy := append([]byte(nil), line...)
		requestCtx, requestCancel := context.WithCancel(ctx)
		requestID, hasRequestID := shimRequestID(lineCopy)
		handle := func() {
			defer func() {
				if hasRequestID {
					pendingMu.Lock()
					delete(pending, requestID)
					pendingMu.Unlock()
				}
				requestCancel()
			}()
			requestLine := lineCopy
			request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(requestLine))
			if err != nil {
				outputMu.Lock()
				defer outputMu.Unlock()
				if writeErr := writeShimError(output, requestLine, err.Error()); writeErr != nil && outputErr == nil {
					outputErr = writeErr
				}
				return
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			sessionMu.Lock()
			currentSession := sessionID
			currentVersion := negotiatedVersion
			sessionMu.Unlock()
			if version := shimProtocolVersion(requestLine, currentVersion); version != "" {
				request.Header.Set("MCP-Protocol-Version", version)
				setShimStandardHeaders(request.Header, version, requestLine)
			}
			if token := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN")); token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			if currentSession != "" {
				request.Header.Set("MCP-Session-Id", currentSession)
			}
			response, err := httpClient.Do(request)
			if err != nil {
				if ctx.Err() != nil || requestCtx.Err() != nil {
					return
				}
				outputMu.Lock()
				defer outputMu.Unlock()
				if writeErr := writeShimError(output, requestLine, err.Error()); writeErr != nil && outputErr == nil {
					outputErr = writeErr
				}
				return
			}
			if value := response.Header.Get("MCP-Session-Id"); value != "" {
				sessionMu.Lock()
				sessionID = value
				sessionMu.Unlock()
			}
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 32<<20))
			_ = response.Body.Close()
			if readErr != nil {
				if ctx.Err() != nil || requestCtx.Err() != nil {
					return
				}
				outputMu.Lock()
				defer outputMu.Unlock()
				if writeErr := writeShimError(output, requestLine, readErr.Error()); writeErr != nil && outputErr == nil {
					outputErr = writeErr
				}
				return
			}
			body = decodeShimResponse(body)
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				if ctx.Err() != nil || requestCtx.Err() != nil {
					return
				}
				if !json.Valid(body) {
					body = shimErrorResponse(requestLine, fmt.Sprintf("daemon HTTP status %s: %s", response.Status, strings.TrimSpace(string(body))))
				}
				outputMu.Lock()
				defer outputMu.Unlock()
				if _, writeErr := output.Write(append(body, '\n')); writeErr != nil && outputErr == nil {
					outputErr = writeErr
				}
				return
			}
			if len(body) == 0 {
				return
			}
			if ctx.Err() != nil || requestCtx.Err() != nil {
				return
			}
			if !json.Valid(body) {
				body = shimErrorResponse(requestLine, "daemon returned invalid JSON")
			}
			if version := shimResponseProtocolVersion(body); version != "" {
				sessionMu.Lock()
				negotiatedVersion = version
				sessionMu.Unlock()
			}
			outputMu.Lock()
			defer outputMu.Unlock()
			if _, writeErr := output.Write(append(body, '\n')); writeErr != nil && outputErr == nil {
				outputErr = writeErr
			}
		}
		// MCP negotiation must complete before later calls inherit the
		// negotiated protocol version and session ID. Once initialized, calls
		// run concurrently so cancellation and pings do not queue behind a
		// long-running tool request.
		if !initialized {
			initialized = true
			if hasRequestID {
				pendingMu.Lock()
				pending[requestID] = requestCancel
				pendingMu.Unlock()
			}
			handle()
		} else {
			select {
			case requestSlots <- struct{}{}:
				if hasRequestID {
					pendingMu.Lock()
					pending[requestID] = requestCancel
					pendingMu.Unlock()
				}
				requests.Add(1)
				go func() {
					defer requests.Done()
					defer func() { <-requestSlots }()
					handle()
				}()
			default:
				requestCancel()
				outputMu.Lock()
				if writeErr := writeShimError(output, lineCopy, fmt.Sprintf("stdio shim concurrency limit reached (%d)", concurrencyLimit)); writeErr != nil && outputErr == nil {
					outputErr = writeErr
				}
				outputMu.Unlock()
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	requests.Wait()
	outputMu.Lock()
	defer outputMu.Unlock()
	if outputErr != nil {
		return outputErr
	}
	return nil
}

func shimRequestID(line []byte) (string, bool) {
	var message map[string]any
	if err := json.Unmarshal(line, &message); err != nil {
		return "", false
	}
	id, ok := message["id"]
	if !ok || id == nil {
		return "", false
	}
	encoded, err := json.Marshal(id)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func shimCancelRequestID(line []byte) (string, bool) {
	var message struct {
		Method string `json:"method"`
		Params struct {
			RequestID json.RawMessage `json:"requestId"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &message); err != nil ||
		(message.Method != "$/cancelRequest" && message.Method != "notifications/cancelled") ||
		len(message.Params.RequestID) == 0 {
		return "", false
	}
	var id any
	if err := json.Unmarshal(message.Params.RequestID, &id); err != nil || id == nil {
		return "", false
	}
	encoded, err := json.Marshal(id)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func shimProtocolVersion(line []byte, negotiated string) string {
	var message map[string]any
	if err := json.Unmarshal(line, &message); err != nil {
		return negotiated
	}
	params, _ := message["params"].(map[string]any)
	meta, _ := params["_meta"].(map[string]any)
	if value, _ := meta["io.modelcontextprotocol/protocolVersion"].(string); value != "" {
		return value
	}
	if value, _ := params["protocolVersion"].(string); value != "" {
		if method, _ := message["method"].(string); method == "initialize" && strings.Compare(value, "2026-07-28") >= 0 {
			return ""
		}
		return value
	}
	return negotiated
}

func shimResponseProtocolVersion(body []byte) string {
	var message map[string]any
	if err := json.Unmarshal(body, &message); err != nil {
		return ""
	}
	result, _ := message["result"].(map[string]any)
	value, _ := result["protocolVersion"].(string)
	return value
}

func shimErrorResponse(request []byte, message string) []byte {
	var input map[string]any
	_ = json.Unmarshal(request, &input)
	response := map[string]any{
		"jsonrpc": "2.0",
		"error": map[string]any{
			"code":    -32000,
			"message": message,
		},
	}
	if id, ok := input["id"]; ok {
		response["id"] = id
	} else {
		response["id"] = nil
	}
	data, _ := json.Marshal(response)
	return data
}

func writeShimError(output io.Writer, request []byte, message string) error {
	var input map[string]any
	if err := json.Unmarshal(request, &input); err == nil {
		if _, ok := input["id"]; !ok {
			return nil
		}
	}
	_, err := output.Write(append(shimErrorResponse(request, message), '\n'))
	return err
}

func decodeShimResponse(body []byte) []byte {
	text := string(body)
	if !strings.Contains(text, "data:") {
		return body
	}
	var dataLines []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			continue
		}
		if line == "" && len(dataLines) > 0 {
			return []byte(strings.Join(dataLines, "\n"))
		}
	}
	if len(dataLines) > 0 {
		return []byte(strings.Join(dataLines, "\n"))
	}
	return body
}

func setShimStandardHeaders(header http.Header, protocolVersion string, line []byte) {
	if strings.Compare(protocolVersion, "2026-07-28") < 0 {
		return
	}
	var message struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &message); err != nil || message.Method == "" {
		return
	}
	header.Set("Mcp-Method", message.Method)
	if message.Method == "tools/call" || message.Method == "prompts/get" {
		header.Set("Mcp-Name", encodeShimHeaderValue(message.Params.Name))
	} else if message.Method == "resources/read" {
		header.Set("Mcp-Name", encodeShimHeaderValue(message.Params.URI))
	}
}

func encodeShimHeaderValue(value string) string {
	if value == "" {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e || (i == 0 || i == len(value)-1) && (value[i] == ' ' || value[i] == '\t') {
			return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
		}
	}
	if strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=") {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
	}
	return value
}
