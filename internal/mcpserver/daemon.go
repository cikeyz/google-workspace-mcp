package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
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
	mcpProtocolVersion   = "2026-07-28"
)

// HTTPHandler exposes one server instance through the MCP Streamable HTTP
// transport. Stateless mode is intentional. The process owns the staged-write
// manager and OAuth client, while each request remains independently usable by
// a thin stdio shim.
func (s *Server) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return s.MCP
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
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
	if daemonAddressRequiresAuth(address) && token == "" {
		return errors.New("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN is required when the daemon is not loopback-bound")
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
	scanner.Buffer(make([]byte, 4096), 8<<20)
	var sessionID string
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
		if token := strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN")); token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		if sessionID != "" {
			request.Header.Set("MCP-Session-Id", sessionID)
		}
		response, err := httpClient.Do(request)
		if err != nil {
			return err
		}
		if value := response.Header.Get("MCP-Session-Id"); value != "" {
			sessionID = value
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 8<<20))
		_ = response.Body.Close()
		if readErr != nil {
			return readErr
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return fmt.Errorf("daemon HTTP status %s: %s", response.Status, strings.TrimSpace(string(body)))
		}
		body = decodeShimResponse(body)
		if len(body) == 0 {
			continue
		}
		if !json.Valid(body) {
			return fmt.Errorf("daemon returned invalid JSON")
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

func decodeShimResponse(body []byte) []byte {
	text := string(body)
	if !strings.Contains(text, "data:") {
		return body
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			return []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return body
}
