package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/version"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCallBuildsStatelessMCPEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(ProtocolVersionHeader); got != "2026-07-28" {
			t.Errorf("protocol header = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json, text/event-stream" {
			t.Errorf("accept = %q", got)
		}
		var request Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		params, ok := request.Params.(map[string]any)
		if !ok {
			t.Fatalf("params type = %T", request.Params)
		}
		if params["protocolVersion"] != DefaultProtocolVersion {
			t.Errorf("protocolVersion = %#v", params["protocolVersion"])
		}
		clientInfo, ok := params["clientInfo"].(map[string]any)
		if !ok {
			t.Errorf("clientInfo missing: %#v", params["clientInfo"])
		} else if clientInfo["version"] != version.Value {
			t.Errorf("clientInfo version = %#v, want %q", clientInfo["version"], version.Value)
		}
		if _, ok := params["capabilities"].(map[string]any); !ok {
			t.Errorf("capabilities missing: %#v", params["capabilities"])
		}
		meta, ok := params["_meta"].(map[string]any)
		if !ok {
			t.Errorf("_meta missing: %#v", params["_meta"])
		}
		if meta["io.modelcontextprotocol/protocolVersion"] != DefaultProtocolVersion {
			t.Errorf("_meta protocol version = %#v", meta["io.modelcontextprotocol/protocolVersion"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, WithCapabilities(Capabilities{Roots: &RootsCapability{ListChanged: true}}))
	result, err := client.Call(context.Background(), "initialize", map[string]any{}, RequestMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Provenance.Backend != "hosted_mcp" || result.Provenance.EndpointMode != "stateless" {
		t.Fatalf("provenance = %#v", result.Provenance)
	}
}

func TestCallReturnsTypedRPCError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}`))
	}))
	defer server.Close()
	_, err := NewClient(server.URL).Call(context.Background(), "initialize", nil, RequestMetadata{})
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		t.Fatalf("error = %T %v", err, err)
	}
	if rpc.Code != -32601 {
		t.Fatalf("code = %d", rpc.Code)
	}
}

func TestCallPreservesSessionIDFromResponse(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set(SessionIDHeader, "session-1")
		} else if got := r.Header.Get(SessionIDHeader); got != "session-1" {
			t.Errorf("session header = %q, want session-1", got)
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, WithProtocolVersion("2025-11-25"))
	if _, err := client.Call(context.Background(), "initialize", nil, RequestMetadata{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(context.Background(), "tools/list", nil, RequestMetadata{}); err != nil {
		t.Fatal(err)
	}
}

func TestCallCapsHostedErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(make([]byte, maxHostedErrorBytes+1024))
	}))
	defer server.Close()
	_, err := NewClient(server.URL).Call(context.Background(), "tools/list", nil, RequestMetadata{})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v", err, err)
	}
	if len(httpErr.Body) > maxHostedErrorBytes+len("... (truncated)") {
		t.Fatalf("hosted error body length = %d", len(httpErr.Body))
	}
}

func TestListToolsDecodesSchemas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.Method != "tools/list" {
			t.Fatalf("method = %q", request.Method)
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"search","description":"live","inputSchema":{"type":"object","properties":{"q":{"type":"string"}}}}]}}`))
	}))
	defer server.Close()
	tools, err := NewClient(server.URL).ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Name != "search" || tools[0].InputSchema["type"] != "object" {
		t.Fatalf("tools = %#v", tools)
	}
}

func TestCallNegotiatesWithGoSDKStreamableHandler(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "hosted-fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	defer httpServer.Close()
	client := NewClient(httpServer.URL)
	result, err := client.Call(context.Background(), "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{}}, RequestMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Error != nil {
		t.Fatalf("result error = %#v", result.Error)
	}
}

func TestCallDecodesCRLFSSEByRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{}}\r\n\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\r\n\r\n"))
	}))
	defer server.Close()
	result, err := NewClient(server.URL).Call(context.Background(), "tools/list", nil, RequestMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Result) != `{"ok":true}` {
		t.Fatalf("result = %s", result.Result)
	}
}

func TestCallRejectsSSEWithoutMatchingRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{}}\n\n"))
	}))
	defer server.Close()
	if _, err := NewClient(server.URL).Call(context.Background(), "tools/list", nil, RequestMetadata{}); err == nil {
		t.Fatal("expected mismatched SSE ID error")
	}
}

func TestCallKeepsPlainJSONContainingDataText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"text":"data:image/png;base64,AAAA"}}`))
	}))
	defer server.Close()
	result, err := NewClient(server.URL).Call(context.Background(), "tools/list", nil, RequestMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Result) != `{"text":"data:image/png;base64,AAAA"}` {
		t.Fatalf("result = %s", result.Result)
	}
}

func TestCallMatchesLargeNumericSSEID(t *testing.T) {
	client := NewClient("")
	client.nextID = 1_000_000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":1000001,\"result\":{\"ok\":true}}\n\n"))
	}))
	defer server.Close()
	client.Endpoint = server.URL
	result, err := client.Call(context.Background(), "tools/list", nil, RequestMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Result) != `{"ok":true}` {
		t.Fatalf("result = %s", result.Result)
	}
}
