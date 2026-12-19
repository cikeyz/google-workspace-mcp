package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultDaemonAddress = "127.0.0.1:8765"
)

// HTTPHandler exposes one server instance through the MCP Streamable HTTP
// transport. Stateless mode is intentional. The process owns the staged-write
// manager and OAuth client, while each request remains independently usable by
// a thin stdio shim.
func (s *Server) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return s.MCP
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          32 << 20,
	})
}

// RunDaemon serves the shared per-user server on a loopback listener. The
// listener is never exposed on a non-loopback interface unless the caller
// explicitly supplies one.
func (s *Server) RunDaemon(ctx context.Context, address string) error {
	if s == nil || s.MCP == nil {
		return errors.New("MCP server is required")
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
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen for Google Workspace daemon: %w", err)
	}
	server := &http.Server{
		Handler:           daemonAuthHandler(s.HTTPHandler(), token),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := strings.TrimSpace(r.Header.Get("Authorization"))
		provided := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		if !strings.HasPrefix(authorization, "Bearer ") || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="google-workspace-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RunStdioShim forwards newline-delimited JSON-RPC messages to a running
// daemon. It keeps the normal MCP stdio contract for clients while allowing a
// single daemon process to own tokens, HTTP pools, hosted sessions, and staged
// writes.
func RunStdioShim(ctx context.Context, endpoint string, input io.Reader, output io.Writer) error {
	if strings.TrimSpace(endpoint) == "" {
		return errors.New("daemon endpoint is required")
	}
	if input == nil || output == nil {
		return errors.New("stdio input and output are required")
	}
	httpClient := &http.Client{}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 32<<20)
	var sessionID string
	var negotiatedVersion string
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			if writeErr := writeShimError(output, line, err.Error()); writeErr != nil {
				return writeErr
			}
			continue
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if version := shimProtocolVersion(line, negotiatedVersion); version != "" {
			request.Header.Set("MCP-Protocol-Version", version)
			setShimStandardHeaders(request.Header, version, line)
		}
		if token := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN")); token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		if sessionID != "" {
			request.Header.Set("MCP-Session-Id", sessionID)
		}
		response, err := httpClient.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if writeErr := writeShimError(output, line, err.Error()); writeErr != nil {
				return writeErr
			}
			continue
		}
		if value := response.Header.Get("MCP-Session-Id"); value != "" {
			sessionID = value
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 32<<20))
		_ = response.Body.Close()
		if readErr != nil {
			if writeErr := writeShimError(output, line, readErr.Error()); writeErr != nil {
				return writeErr
			}
			continue
		}
		body = decodeShimResponse(body)
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			if !json.Valid(body) {
				body = shimErrorResponse(line, fmt.Sprintf("daemon HTTP status %s: %s", response.Status, strings.TrimSpace(string(body))))
			}
			if _, err := output.Write(append(body, '\n')); err != nil {
				return err
			}
			continue
		}
		if len(body) == 0 {
			continue
		}
		if !json.Valid(body) {
			body = shimErrorResponse(line, "daemon returned invalid JSON")
		}
		if version := shimResponseProtocolVersion(body); version != "" {
			negotiatedVersion = version
		}
		if _, err := output.Write(append(body, '\n')); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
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
