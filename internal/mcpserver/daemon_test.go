package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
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
