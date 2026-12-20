package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTelemetryIsOptIn(t *testing.T) {
	t.Setenv(daemonTelemetryEnv, "")
	if telemetryEnabled() {
		t.Fatal("telemetry enabled with an empty setting")
	}
	for _, value := range []string{"1", "true", "yes", "on"} {
		t.Setenv(daemonTelemetryEnv, value)
		if !telemetryEnabled() {
			t.Fatalf("telemetry disabled for %q", value)
		}
	}
}

func TestTelemetrySanitizesHTTPMetadata(t *testing.T) {
	var logs bytes.Buffer
	telemetry := &daemonTelemetry{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	handler := telemetry.wrapHTTP(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.ReadAll(request.Body)
		writer.WriteHeader(http.StatusNoContent)
	}))
	secretToolName := "private-tool-name"
	secretArgument := "private-workspace-value"
	request := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"name":"`+secretToolName+`","arguments":{"query":"`+secretArgument+`"}}}`))
	request.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
	}
	output := logs.String()
	for _, secret := range []string{secretToolName, secretArgument, "Authorization", "http://localhost"} {
		if strings.Contains(output, secret) {
			t.Fatalf("telemetry leaked %q in %s", secret, output)
		}
	}
	for _, expected := range []string{`"event":"mcp_http"`, `"method":"tools/call"`, `"protocol_version":"2026-07-28"`, `"lifecycle":"modern_stateless"`, `"http_method":"POST"`, `"status":204`} {
		if !strings.Contains(output, expected) {
			t.Fatalf("telemetry missing %s in %s", expected, output)
		}
	}
}

func TestTelemetryCapturesLegacyAndModernUsage(t *testing.T) {
	for _, test := range []struct {
		name      string
		version   string
		method    string
		lifecycle string
	}{
		{name: "legacy", version: "2025-11-25", method: "initialize", lifecycle: "legacy_initialize"},
		{name: "modern", version: "2026-07-28", method: "server/discover", lifecycle: "modern_discover"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			telemetry := &daemonTelemetry{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			server := mcp.NewServer(&mcp.Implementation{Name: "telemetry-test", Version: "0"}, nil)
			telemetry.install(server)
			httpServer := httptest.NewServer(telemetry.wrapHTTP(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				return server
			}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})))
			defer httpServer.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client := mcp.NewClient(&mcp.Implementation{Name: "telemetry-client", Version: "0"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, &mcp.ClientSessionOptions{ProtocolVersion: test.version})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := session.ListTools(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}

			found := false
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var event map[string]any
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				if event["event"] == "mcp_method" && event["method"] == test.method {
					found = true
					if event["protocol_version"] != test.version {
						t.Fatalf("protocol_version = %v, want %s", event["protocol_version"], test.version)
					}
					if event["lifecycle"] != test.lifecycle {
						t.Fatalf("lifecycle = %v, want %s", event["lifecycle"], test.lifecycle)
					}
				}
			}
			if !found {
				t.Fatalf("no %s telemetry event in %s", test.method, logs.String())
			}
		})
	}
}

func TestTelemetryLifecycleDoesNotClassifyUnknownAsModern(t *testing.T) {
	if got := lifecycle("tools/list", "unknown"); got != "unknown" {
		t.Fatalf("lifecycle = %q, want unknown", got)
	}
	if got := durationMicroseconds(500 * time.Nanosecond); got != 1 {
		t.Fatalf("duration microseconds = %d, want 1", got)
	}
	if got := durationMicroseconds(0); got != 1 {
		t.Fatalf("zero duration microseconds = %d, want 1", got)
	}
}
