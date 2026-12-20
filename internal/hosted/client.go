package hosted

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/version"
)

const (
	JSONRPCVersion           = "2.0"
	DefaultProtocolVersion   = "2026-07-28"
	maxHostedResponseBytes   = 32 << 20
	maxHostedErrorBytes      = 16 << 10
	defaultHostedCallTimeout = 2 * time.Minute
	ProtocolVersionHeader    = "MCP-Protocol-Version"
	SessionIDHeader          = "MCP-Session-Id"
)

type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type Capabilities struct {
	Roots        *RootsCapability `json:"roots,omitempty"`
	Sampling     map[string]any   `json:"sampling,omitempty"`
	Elicitation  map[string]any   `json:"elicitation,omitempty"`
	Experimental map[string]any   `json:"experimental,omitempty"`
}

type RootsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

type RequestMetadata struct {
	ProtocolVersion string        `json:"protocolVersion,omitempty"`
	ClientInfo      *ClientInfo   `json:"clientInfo,omitempty"`
	Capabilities    *Capabilities `json:"capabilities,omitempty"`
	RequestID       string        `json:"requestId,omitempty"`
	TraceID         string        `json:"traceId,omitempty"`
	SessionID       string        `json:"sessionId,omitempty"`
}

type Request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type ErrorObject struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type Response struct {
	JSONRPC    string          `json:"jsonrpc"`
	ID         any             `json:"id,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *ErrorObject    `json:"error,omitempty"`
	Provenance Provenance      `json:"provenance"`
}

// ToolSchema is the subset of the MCP tools/list descriptor used by the
// compatibility layer. The schema is kept as an untyped object because hosted
// products may add annotation fields between protocol revisions.
type ToolSchema struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

type Provenance struct {
	Backend        string `json:"backend"`
	UpstreamTool   string `json:"upstream_tool,omitempty"`
	EndpointMode   string `json:"endpoint_mode"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

type HTTPError struct {
	StatusCode int
	Status     string
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	if e == nil {
		return "hosted MCP HTTP error"
	}
	if e.Body == "" {
		return fmt.Sprintf("hosted MCP HTTP %s", e.Status)
	}
	return fmt.Sprintf("hosted MCP HTTP %s: %s", e.Status, e.Body)
}
func (e *HTTPError) HTTPStatusCode() int               { return e.StatusCode }
func (e *HTTPError) StatusCodeValue() int              { return e.StatusCode }
func (e *HTTPError) RetryAfterDuration() time.Duration { return e.RetryAfter }

type RPCError struct{ ErrorObject }

func (e *RPCError) Error() string      { return fmt.Sprintf("hosted MCP RPC %d: %s", e.Code, e.Message) }
func (e *RPCError) RPCCode() int       { return e.Code }
func (e *RPCError) RPCMessage() string { return e.Message }

type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "hosted MCP transport: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

type ElicitationError struct{ Err error }

func (e *ElicitationError) Error() string              { return "hosted MCP elicitation: " + e.Err.Error() }
func (e *ElicitationError) Unwrap() error              { return e.Err }
func (e *ElicitationError) ElicitationMessage() string { return e.Error() }

type Client struct {
	Endpoint        string
	HTTPClient      *http.Client
	ProtocolVersion string
	ClientInfo      ClientInfo
	Capabilities    Capabilities
	SessionID       string
	nextID          uint64
	mu              sync.Mutex
}

type Option func(*Client)

func WithProtocolVersion(v string) Option {
	return func(c *Client) {
		if strings.TrimSpace(v) != "" {
			c.ProtocolVersion = v
		}
	}
}
func WithClientInfo(info ClientInfo) Option { return func(c *Client) { c.ClientInfo = info } }
func WithCapabilities(capabilities Capabilities) Option {
	return func(c *Client) { c.Capabilities = capabilities }
}
func WithSessionID(id string) Option { return func(c *Client) { c.SessionID = id } }
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.HTTPClient = hc
		}
	}
}

func NewClient(endpoint string, options ...Option) *Client {
	c := &Client{Endpoint: endpoint, HTTPClient: &http.Client{}, ProtocolVersion: DefaultProtocolVersion, ClientInfo: ClientInfo{Name: "google-workspace-mcp", Version: version.Value}}
	for _, option := range options {
		option(c)
	}
	return c
}

func (c *Client) Call(ctx context.Context, method string, params any, metadata RequestMetadata) (Response, error) {
	if c == nil || strings.TrimSpace(c.Endpoint) == "" {
		return Response{}, errors.New("hosted MCP endpoint is required")
	}
	if strings.TrimSpace(method) == "" {
		return Response{}, errors.New("hosted MCP method is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCancel := func() {}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		ctx, callCancel = context.WithTimeout(ctx, defaultHostedCallTimeout)
	}
	defer callCancel()
	if metadata.ProtocolVersion == "" {
		metadata.ProtocolVersion = c.ProtocolVersion
	}
	if metadata.ClientInfo == nil {
		metadata.ClientInfo = &c.ClientInfo
	}
	if metadata.Capabilities == nil {
		metadata.Capabilities = &c.Capabilities
	}
	if metadata.SessionID == "" && legacySessionProtocol(metadata.ProtocolVersion) {
		c.mu.Lock()
		metadata.SessionID = c.SessionID
		c.mu.Unlock()
	}
	requestParams := withMetadata(method, params, metadata)
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	payload, err := json.Marshal(Request{JSONRPC: JSONRPCVersion, ID: id, Method: method, Params: requestParams})
	if err != nil {
		return Response{}, fmt.Errorf("marshal hosted MCP request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return Response{}, &TransportError{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(ProtocolVersionHeader, metadata.ProtocolVersion)
	setStandardHeaders(req.Header, metadata.ProtocolVersion, method, requestParams)
	if metadata.SessionID != "" {
		req.Header.Set(SessionIDHeader, metadata.SessionID)
	}
	if metadata.RequestID != "" {
		req.Header.Set("X-Request-Id", metadata.RequestID)
	}
	response, err := c.HTTPClient.Do(req)
	if err != nil {
		return Response{}, &TransportError{Err: err}
	}
	defer response.Body.Close()
	maxBodyBytes := int64(maxHostedResponseBytes)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		maxBodyBytes = maxHostedErrorBytes
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return Response{}, &TransportError{Err: err}
	}
	if len(body) > maxHostedResponseBytes {
		return Response{}, &TransportError{Err: fmt.Errorf("hosted MCP response exceeds %d bytes", maxHostedResponseBytes)}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if len(body) > maxHostedErrorBytes {
			body = append(body[:maxHostedErrorBytes], []byte("... (truncated)")...)
		}
		return Response{}, &HTTPError{StatusCode: response.StatusCode, Status: response.Status, Body: strings.TrimSpace(string(body)), RetryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}
	}
	body, err = decodeSSE(body, id, response.Header.Get("Content-Type"))
	if err != nil {
		return Response{}, &TransportError{Err: err}
	}
	var result Response
	if err := json.Unmarshal(body, &result); err != nil {
		return Response{}, &TransportError{Err: fmt.Errorf("decode hosted MCP response: %w", err)}
	}
	if legacySessionProtocol(metadata.ProtocolVersion) {
		if sessionID := strings.TrimSpace(response.Header.Get(SessionIDHeader)); sessionID != "" {
			c.mu.Lock()
			c.SessionID = sessionID
			c.mu.Unlock()
		}
	}
	upstreamTool := method
	if object, ok := requestParams.(map[string]any); ok {
		if name, ok := object["name"].(string); ok && name != "" {
			upstreamTool = name
		}
	}
	result.Provenance = Provenance{Backend: "hosted_mcp", UpstreamTool: upstreamTool, EndpointMode: "stateless"}
	if result.Error != nil {
		return result, &RPCError{ErrorObject: *result.Error}
	}
	return result, nil
}

func legacySessionProtocol(version string) bool {
	version = strings.TrimSpace(version)
	return version != "" && version < DefaultProtocolVersion
}

// setStandardHeaders mirrors the JSON-RPC request into the standard MCP HTTP
// headers introduced by the 2026-07-28 protocol. Servers may use these headers
// for routing and validation, so they must agree with the request body.
func setStandardHeaders(header http.Header, protocolVersion, method string, params any) {
	if strings.Compare(protocolVersion, DefaultProtocolVersion) < 0 {
		return
	}
	header.Set("Mcp-Method", method)
	var name string
	if object, ok := params.(map[string]any); ok {
		switch method {
		case "tools/call", "prompts/get":
			name, _ = object["name"].(string)
		case "resources/read":
			name, _ = object["uri"].(string)
		}
	}
	if method == "tools/call" || method == "prompts/get" || method == "resources/read" {
		header.Set("Mcp-Name", encodeHeaderString(name))
	}
}

func encodeHeaderString(value string) string {
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=") {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e || (i == 0 || i == len(value)-1) && (value[i] == ' ' || value[i] == '\t') {
			return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
		}
	}
	return value
}

// ListTools discovers the hosted server's current tool schemas. A failed
// discovery is returned to the caller so the compatibility layer can retain
// its checked-in static schemas instead of exposing an incomplete surface.
func (c *Client) ListTools(ctx context.Context) ([]ToolSchema, error) {
	response, err := c.Call(ctx, "tools/list", nil, RequestMetadata{})
	if err != nil {
		return nil, err
	}
	var result struct {
		Tools []ToolSchema `json:"tools"`
	}
	if len(response.Result) == 0 {
		return nil, errors.New("hosted MCP tools/list returned an empty result")
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return nil, fmt.Errorf("decode hosted MCP tools/list: %w", err)
	}
	return result.Tools, nil
}

func withMetadata(method string, params any, metadata RequestMetadata) any {
	input, ok := params.(map[string]any)
	object := make(map[string]any, len(input)+1)
	if ok {
		for key, value := range input {
			object[key] = value
		}
	}
	if method == "initialize" {
		object["protocolVersion"] = metadata.ProtocolVersion
		object["clientInfo"] = metadata.ClientInfo
		object["capabilities"] = metadata.Capabilities
	}
	object["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    metadata.ProtocolVersion,
		"io.modelcontextprotocol/clientInfo":         metadata.ClientInfo,
		"io.modelcontextprotocol/clientCapabilities": metadata.Capabilities,
	}
	return object
}

func parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := time.ParseDuration(strings.TrimSpace(value) + "s"); err == nil && seconds >= 0 {
		return capRetryAfter(seconds)
	}
	if at, err := http.ParseTime(value); err == nil {
		if d := time.Until(at); d > 0 {
			return capRetryAfter(d)
		}
	}
	return 0
}

func capRetryAfter(delay time.Duration) time.Duration {
	if delay > 30*time.Second {
		return 30 * time.Second
	}
	return delay
}

func decodeSSE(body []byte, requestID any, contentType string) ([]byte, error) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0])), "text/event-stream") {
		return body, nil
	}
	text := string(body)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	for _, event := range strings.Split(text, "\n\n") {
		var dataLines []string
		for _, line := range strings.Split(event, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		if len(dataLines) == 0 {
			continue
		}
		candidate := []byte(strings.Join(dataLines, "\n"))
		var envelope struct {
			ID any `json:"id"`
		}
		decoder := json.NewDecoder(bytes.NewReader(candidate))
		decoder.UseNumber()
		if decoder.Decode(&envelope) == nil && envelope.ID != nil && fmt.Sprint(envelope.ID) == fmt.Sprint(requestID) {
			return candidate, nil
		}
	}
	return nil, fmt.Errorf("hosted MCP SSE response ID %v not found", requestID)
}
