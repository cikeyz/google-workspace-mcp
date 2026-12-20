package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDaemonAddressRequiresAuthOutsideLoopback(t *testing.T) {
	for _, test := range []struct {
		address string
		require bool
	}{
		{address: "127.0.0.1:8765", require: false},
		{address: "localhost:8765", require: false},
		{address: "[::1]:8765", require: false},
		{address: ":8765", require: true},
		{address: "0.0.0.0:8765", require: true},
		{address: "10.0.0.4:8765", require: true},
	} {
		if got := daemonAddressRequiresAuth(test.address); got != test.require {
			t.Errorf("daemonAddressRequiresAuth(%q) = %v, want %v", test.address, got, test.require)
		}
	}
}

func TestDaemonAuthHandler(t *testing.T) {
	handler := daemonAuthHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), "secret-token")
	for _, test := range []struct {
		name   string
		header string
		status int
	}{
		{name: "missing", status: http.StatusUnauthorized},
		{name: "wrong", header: "Bearer wrong", status: http.StatusUnauthorized},
		{name: "valid", header: "Bearer secret-token", status: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
			if test.header != "" {
				request.Header.Set("Authorization", test.header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
		})
	}
}

func TestDaemonAuthHandlerAttachesStablePrincipal(t *testing.T) {
	var first, second string
	handler := daemonAuthHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := sdkauth.TokenInfoFromContext(r.Context())
		if info == nil || info.UserID == "" {
			t.Fatal("authenticated request did not carry a principal")
		}
		if first == "" {
			first = info.UserID
		} else {
			second = info.UserID
		}
		w.WriteHeader(http.StatusNoContent)
	}), "secret-token")
	for index := 0; index < 2; index++ {
		request := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", nil)
		request.Header.Set("Authorization", "Bearer secret-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
		}
	}
	if first == "" || first != second || strings.Contains(first, "secret-token") {
		t.Fatalf("principal = %q and %q, want stable non-secret identity", first, second)
	}
}

func TestServeDaemonWaitsForInflightRequestDuringShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- serveDaemon(ctx, server, listener) }()

	responseDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		responseDone <- requestErr
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-result:
		t.Fatalf("daemon returned before in-flight request completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("serveDaemon = %v", err)
	}
	if err := <-responseDone; err != nil {
		t.Fatalf("request = %v", err)
	}
}

func TestServeDaemonCanceledClosedListenerDoesNotBlock(t *testing.T) {
	for iteration := 0; iteration < 20; iteration++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		server := &http.Server{}
		result := make(chan error, 1)
		go func() { result <- serveDaemon(ctx, server, listener) }()
		select {
		case <-result:
		case <-time.After(2 * time.Second):
			t.Fatal("serveDaemon blocked after canceled context and closed listener")
		}
	}
}

func TestServeDaemonForceClosesInflightRequestAfterShutdownTimeout(t *testing.T) {
	previousTimeout := daemonShutdownTimeout
	daemonShutdownTimeout = 25 * time.Millisecond
	defer func() { daemonShutdownTimeout = previousTimeout }()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	requestCanceled := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(requestCanceled)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- serveDaemon(ctx, server, listener) }()
	responseDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		responseDone <- requestErr
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case <-requestCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("force close did not cancel the in-flight request")
	}
	select {
	case <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("serveDaemon did not return after force close")
	}
	select {
	case <-responseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP client did not observe the closed response")
	}
}

func TestStreamableHTTPHandlerAdvertisesTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server := NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), services.New(nil), nil)
	httpServer := httptest.NewServer(server.HTTPHandler())
	defer httpServer.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "streamable-test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("streamable HTTP server advertised no tools")
	}
}

func TestStreamableHTTPHandlerRejectsCrossOriginRequests(t *testing.T) {
	server := NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), services.New(nil), nil)
	httpServer := httptest.NewServer(server.HTTPHandler())
	defer httpServer.Close()
	requestBody := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"origin-test","version":"1"}}}`)
	request, err := http.NewRequest(http.MethodPost, httpServer.URL, requestBody)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Origin", "https://malicious.example")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want %d", response.StatusCode, http.StatusForbidden)
	}
}

func TestStdioShimUsesNegotiatedVersionInsteadOfForcingLatest(t *testing.T) {
	var headers []string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("MCP-Protocol-Version"))
		var message map[string]any
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		result := map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{"protocolVersion": "2025-11-25"}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer httpServer.Close()

	input := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-11-25\"}}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\",\"params\":{}}\n")
	var output bytes.Buffer
	if err := RunStdioShim(context.Background(), httpServer.URL, input, &output); err != nil {
		t.Fatal(err)
	}
	if len(headers) != 2 || headers[0] != "2025-11-25" || headers[1] != "2025-11-25" {
		t.Fatalf("protocol headers = %#v", headers)
	}
	lines := 0
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	if lines != 2 {
		t.Fatalf("shim output = %q", output.String())
	}
}

func TestShimProtocolVersionDoesNotInventOne(t *testing.T) {
	if got := shimProtocolVersion([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), ""); got != "" {
		t.Fatalf("version = %q, want empty", got)
	}
	if got := shimProtocolVersion([]byte(`{"jsonrpc":"2.0","method":"tools/list"}`), "2025-11-25"); got != "2025-11-25" {
		t.Fatalf("version = %q, want negotiated version", got)
	}
}

func TestStdioShimCancellationClosesInFlightRequest(t *testing.T) {
	canceled := make(chan struct{})
	started := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message map[string]any
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		if message["method"] == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{"protocolVersion": "2025-11-25"}})
			return
		}
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer httpServer.Close()

	reader, writer := io.Pipe()
	var output bytes.Buffer
	result := make(chan error, 1)
	go func() { result <- RunStdioShim(context.Background(), httpServer.URL, reader, &output) }()
	if _, err := io.WriteString(writer, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-11-25\"}}\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{}}\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("shim request did not start")
	}
	if _, err := io.WriteString(writer, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/cancelled\",\"params\":{\"requestId\":2}}\n"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("shim cancellation did not close the in-flight HTTP request")
	}
	if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("shim = %v", err)
	}
	if strings.Contains(output.String(), `"id":2`) {
		t.Fatalf("shim returned a response for the canceled request: %q", output.String())
	}
}

func TestStdioShimRejectsRequestsWhenConcurrencyIsFull(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message map[string]any
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		if message["method"] == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{"protocolVersion": "2025-11-25"}})
			return
		}
		close(started)
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{}})
	}))
	defer httpServer.Close()

	input := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{}}` + "\n",
	)
	var output bytes.Buffer
	result := make(chan error, 1)
	go func() { result <- runStdioShim(context.Background(), httpServer.URL, input, &output, 1) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("shim request did not start")
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "stdio shim concurrency limit reached (1)") {
		t.Fatalf("missing concurrency error in shim output: %q", output.String())
	}
}

func TestStdioShimRequiresPositiveConcurrencyLimit(t *testing.T) {
	err := runStdioShim(context.Background(), "http://localhost", strings.NewReader(""), &bytes.Buffer{}, 0)
	if err == nil || !strings.Contains(err.Error(), "concurrency limit must be positive") {
		t.Fatalf("runStdioShim error = %v", err)
	}
}

func TestShimCancelRequestIDKeepsLegacyCompatibility(t *testing.T) {
	for _, method := range []string{"notifications/cancelled", "$/cancelRequest"} {
		line := []byte(`{"jsonrpc":"2.0","method":"` + method + `","params":{"requestId":"request-1"}}`)
		if got, ok := shimCancelRequestID(line); !ok || got != `"request-1"` {
			t.Fatalf("shimCancelRequestID(%s) = %q, %v", method, got, ok)
		}
	}
}

type failingShimWriter struct{}

func (failingShimWriter) Write([]byte) (int, error) {
	return 0, errors.New("output is closed")
}

func TestStdioShimPropagatesOutputWriteError(t *testing.T) {
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message map[string]any
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      message["id"],
			"result":  map[string]any{"protocolVersion": "2025-11-25"},
		})
	}))
	defer httpServer.Close()
	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}` + "\n")
	if err := RunStdioShim(context.Background(), httpServer.URL, input, failingShimWriter{}); err == nil || !strings.Contains(err.Error(), "output is closed") {
		t.Fatalf("RunStdioShim error = %v", err)
	}
}

func TestShimErrorSkipsNotifications(t *testing.T) {
	var output bytes.Buffer
	if err := writeShimError(&output, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "transport failed"); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatalf("notification error response = %q", output.String())
	}
}

func TestShimMirrorsLatestStandardHeaders(t *testing.T) {
	var method, name string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Header.Get("Mcp-Method")
		name = r.Header.Get("Mcp-Name")
		var message map[string]any
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{}})
	}))
	defer httpServer.Close()
	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"name":"echo","arguments":{}}}` + "\n")
	var output bytes.Buffer
	if err := RunStdioShim(context.Background(), httpServer.URL, input, &output); err != nil {
		t.Fatal(err)
	}
	if method != "tools/call" || name != "echo" {
		t.Fatalf("standard headers = method %q name %q", method, name)
	}
}
