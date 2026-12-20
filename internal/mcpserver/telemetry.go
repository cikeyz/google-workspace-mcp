package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const daemonTelemetryEnv = "GOOGLE_WORKSPACE_MCP_TELEMETRY"

const telemetryBodySampleLimit = 64 << 10

// daemonTelemetry records protocol and timing metadata only. It deliberately
// never logs URLs, authorization headers, tool names, arguments, or results.
type daemonTelemetry struct {
	logger *slog.Logger
}

func newDaemonTelemetryFromEnv() *daemonTelemetry {
	if !telemetryEnabled() {
		return nil
	}
	return &daemonTelemetry{
		logger: slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
}

func telemetryEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(daemonTelemetryEnv))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (t *daemonTelemetry) install(server *mcp.Server) {
	if t == nil || t.logger == nil || server == nil {
		return
	}
	server.AddReceivingMiddleware(t.methodMiddleware())
}

func (t *daemonTelemetry) methodMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			started := time.Now()
			result, err := next(ctx, method, request)

			version, source := protocolVersionFromParams(request.GetParams(), method)
			toolCount := -1
			if method == "tools/list" {
				if listed, ok := result.(*mcp.ListToolsResult); ok {
					toolCount = len(listed.Tools)
				}
			}
			sessionPresent := request.GetSession() != nil && request.GetSession().ID() != ""
			t.log(ctx, "mcp_method", methodCategory(method), version, source, lifecycle(method, version), time.Since(started), "", 0, err == nil, sessionPresent, toolCount, 0, 0)
			return result, err
		}
	}
}

// wrapHTTP observes the daemon ingress and response boundary. It sits outside
// the MCP SDK handler so it includes JSON decoding, dispatch, and response
// encoding while keeping authentication and transport behavior unchanged.
func (t *daemonTelemetry) wrapHTTP(next http.Handler) http.Handler {
	if t == nil || t.logger == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		body := newTelemetryBody(request.Body)
		if body != nil {
			request = request.Clone(request.Context())
			request.Body = body
		}
		response := &telemetryResponseWriter{ResponseWriter: writer}
		next.ServeHTTP(response, request)

		method, version, source := summarizeTelemetryBody(body, request.Header.Get("Mcp-Protocol-Version"))
		if request.Method == http.MethodGet && method == "unknown" {
			method = "transport_probe"
		}
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		t.log(request.Context(), "mcp_http", method, version, source, lifecycle(method, version), time.Since(started), request.Method, status, status < 400, false, -1, bodyBytes(body), response.bytes)
	})
}

func (t *daemonTelemetry) log(ctx context.Context, event, method, version, source, lifecycle string, duration time.Duration, httpMethod string, status int, success, sessionPresent bool, toolCount int, requestBytes, responseBytes int64) {
	if t == nil || t.logger == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", event),
		slog.String("transport", "streamable_http"),
		slog.String("method", method),
		slog.String("protocol_version", version),
		slog.String("protocol_source", source),
		slog.String("lifecycle", lifecycle),
		slog.Int64("duration_us", durationMicroseconds(duration)),
		slog.Bool("success", success),
		slog.Bool("session_present", sessionPresent),
	}
	if httpMethod != "" {
		attrs = append(attrs, slog.String("http_method", httpMethod))
	}
	if status > 0 {
		attrs = append(attrs, slog.Int("status", status))
	}
	if toolCount >= 0 {
		attrs = append(attrs, slog.Int("tool_count", toolCount))
	}
	if requestBytes > 0 {
		attrs = append(attrs, slog.Int64("request_bytes", requestBytes))
	}
	if responseBytes > 0 {
		attrs = append(attrs, slog.Int64("response_bytes", responseBytes))
	}
	t.logger.LogAttrs(ctx, slog.LevelInfo, "Google Workspace MCP telemetry", attrs...)
}

func durationMicroseconds(duration time.Duration) int64 {
	microseconds := duration.Microseconds()
	if microseconds < 1 {
		return 1
	}
	return microseconds
}

func protocolVersionFromParams(params mcp.Params, method string) (string, string) {
	if params == nil {
		return "unknown", "unknown"
	}
	if method == "initialize" {
		if initialized, ok := params.(*mcp.InitializeParams); ok {
			if version := normalizeProtocolVersion(initialized.ProtocolVersion); version != "" {
				return version, "initialize_params"
			}
		}
	}
	if meta := params.GetMeta(); meta != nil {
		if raw, ok := meta[mcp.MetaKeyProtocolVersion].(string); ok {
			if version := normalizeProtocolVersion(raw); version != "" {
				return version, "meta"
			}
		}
	}
	return "unknown", "unknown"
}

func normalizeProtocolVersion(version string) string {
	version = strings.TrimSpace(version)
	if len(version) != len("2000-01-01") || version[4] != '-' || version[7] != '-' {
		return ""
	}
	for index, character := range version {
		if index == 4 || index == 7 {
			continue
		}
		if character < '0' || character > '9' {
			return ""
		}
	}
	return version
}

func methodCategory(method string) string {
	switch method {
	case "initialize", "server/discover", "tools/list", "tools/call", "prompts/list", "prompts/get", "resources/list", "resources/read", "ping", "notifications/initialized":
		return method
	default:
		if strings.HasPrefix(method, "notifications/") {
			return "notification"
		}
		return "other"
	}
}

func lifecycle(method, version string) string {
	switch method {
	case "initialize":
		return "legacy_initialize"
	case "server/discover":
		return "modern_discover"
	}
	if version == "unknown" {
		return "unknown"
	}
	if version >= "2026-07-28" {
		return "modern_stateless"
	}
	return "legacy"
}

type telemetryBody struct {
	io.ReadCloser
	sample []byte
	total  int64
}

func newTelemetryBody(body io.ReadCloser) *telemetryBody {
	if body == nil {
		return nil
	}
	return &telemetryBody{ReadCloser: body}
}

func (b *telemetryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.total += int64(n)
	if len(b.sample) < telemetryBodySampleLimit && n > 0 {
		remaining := telemetryBodySampleLimit - len(b.sample)
		if n < remaining {
			remaining = n
		}
		b.sample = append(b.sample, p[:remaining]...)
	}
	return n, err
}

func bodyBytes(body *telemetryBody) int64 {
	if body == nil {
		return 0
	}
	return body.total
}

func summarizeTelemetryBody(body *telemetryBody, headerVersion string) (string, string, string) {
	version := normalizeProtocolVersion(headerVersion)
	source := "header"
	if version == "" {
		version = "unknown"
		source = "unknown"
	}
	if body == nil || len(bytes.TrimSpace(body.sample)) == 0 {
		return "unknown", version, source
	}
	trimmed := bytes.TrimSpace(body.sample)
	if bytes.HasPrefix(trimmed, []byte("[")) {
		return "batch", version, source
	}
	var envelope struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return "unknown", version, source
	}
	method := methodCategory(envelope.Method)
	var params struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Meta            map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(envelope.Params, &params); err == nil {
		if version == "unknown" && params.ProtocolVersion != "" {
			if normalized := normalizeProtocolVersion(params.ProtocolVersion); normalized != "" {
				version = normalized
				source = "initialize_params"
			}
		}
		if version == "unknown" {
			if raw, ok := params.Meta[mcp.MetaKeyProtocolVersion]; ok {
				var metaVersion string
				if json.Unmarshal(raw, &metaVersion) == nil {
					if normalized := normalizeProtocolVersion(metaVersion); normalized != "" {
						version = normalized
						source = "meta"
					}
				}
			}
		}
	}
	if version == "" {
		version = "unknown"
	}
	return method, version, source
}

type telemetryResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *telemetryResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *telemetryResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	count, err := w.ResponseWriter.Write(data)
	w.bytes += int64(count)
	return count, err
}

func (w *telemetryResponseWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *telemetryResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *telemetryResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if from, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		count, err := from.ReadFrom(reader)
		w.bytes += count
		return count, err
	}
	count, err := io.Copy(w.ResponseWriter, reader)
	w.bytes += count
	return count, err
}

func (w *telemetryResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (w *telemetryResponseWriter) Push(target string, options *http.PushOptions) error {
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}
