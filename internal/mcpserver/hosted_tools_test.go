package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHostedOnlyWriteStagesAndCommitsThroughHostedRouter(t *testing.T) {
	hostedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["method"] == "tools/list" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"create_draft","inputSchema":{"type":"object","properties":{"subject":{"type":"string"}},"required":["subject"],"additionalProperties":false}}]}}`))
			return
		}
		if request["method"] != "tools/call" {
			t.Fatalf("method = %v, want tools/call", request["method"])
		}
		params, ok := request["params"].(map[string]any)
		if !ok || params["name"] != "create_draft" {
			t.Fatalf("params = %#v", params)
		}
		arguments, _ := params["arguments"].(map[string]any)
		if _, ok := arguments["destructive_acknowledged"]; ok {
			t.Fatalf("internal acknowledgement leaked upstream: %#v", arguments)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"draft_id":"d1"}}`))
	}))
	defer hostedServer.Close()

	manifest := &registry.Manifest{
		HostedBoundary: registry.HostedBoundary{
			GAProducts: []registry.HostedProduct{{Product: "gmail", V1Endpoint: hostedServer.URL + "/mcp/v1"}},
			UniqueHostedOnlyCapabilities: []registry.UniqueHostedCapability{{
				ProposedName: "google_gmail_create_draft",
				Product:      "gmail",
				UpstreamTool: "create_draft",
				Mutability:   "write",
				Endpoints:    []string{"/mcp/v1"},
			}},
		},
	}
	router := services.NewHostedRouter(http.DefaultClient, manifest)
	if err := router.DiscoverSchemas(context.Background()); err != nil {
		t.Fatal(err)
	}
	manager := staging.New(staging.DefaultTTL, staging.DefaultCapacity)
	server := NewWithManagerAndDispatcher(manager, services.NewWithHosted(nil, router), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "hosted-write-test", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	rejected, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_gmail_create_draft",
		Arguments: map[string]any{"subject": "draft"},
	})
	if err != nil || !rejected.IsError {
		t.Fatalf("unacknowledged hosted write = %#v err = %v", rejected, err)
	}
	if len(manager.List().Operations) != 0 {
		t.Fatal("unacknowledged hosted write was staged")
	}

	stageResult, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_gmail_create_draft",
		Arguments: map[string]any{"subject": "draft", "destructive_acknowledged": true},
	})
	if err != nil || stageResult.IsError {
		t.Fatalf("stage result = %#v err = %v", stageResult, err)
	}
	operations := manager.List().Operations
	if len(operations) != 1 {
		t.Fatalf("operations = %#v", operations)
	}
	commitResult, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_write_commit",
		Arguments: map[string]any{"operation_id": operations[0].OperationID},
	})
	if err != nil || commitResult.IsError {
		t.Fatalf("commit result = %#v err = %v", commitResult, err)
	}
	if len(manager.List().Operations) != 0 {
		t.Fatal("successful hosted commit remained staged")
	}
}

func TestHostedWriteRequiresExplicitAcknowledgement(t *testing.T) {
	schema := addHostedWriteAcknowledgement(map[string]any{"type": "object"})
	properties := schema["properties"].(map[string]any)
	ack := properties["destructive_acknowledged"].(map[string]any)
	if ack["type"] != "boolean" || ack["default"] != false {
		t.Fatalf("acknowledgement schema = %#v", ack)
	}
}

func TestHostedWriteAcknowledgementDoesNotMutateDiscoveredSchema(t *testing.T) {
	discovered := map[string]any{
		"type":       "object",
		"properties": map[string]any{"subject": map[string]any{"type": "string"}},
	}
	result := addHostedWriteAcknowledgement(discovered)
	if _, ok := discovered["properties"].(map[string]any)["destructive_acknowledged"]; ok {
		t.Fatal("discovered schema was mutated")
	}
	if _, ok := result["properties"].(map[string]any)["subject"]; !ok {
		t.Fatal("existing discovered property was lost")
	}
}

func TestHostedOnlyInputSchemaRejectsMalformedDiscovery(t *testing.T) {
	if validObjectInputSchema(map[string]any{"type": "array"}) {
		t.Fatal("array schema accepted as object input")
	}
	if validObjectInputSchema(map[string]any{"type": "object", "properties": []any{}}) {
		t.Fatal("array properties accepted as object schema")
	}
	result := ensureObjectInputSchema(map[string]any{"type": "object"})
	if result["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %#v", result["additionalProperties"])
	}
	if _, ok := result["properties"].(map[string]any); !ok {
		t.Fatalf("properties = %#v", result["properties"])
	}
}

func TestHostedCapabilityTitleIsHumanReadable(t *testing.T) {
	if got, want := hostedCapabilityTitle("google_drive_get_shared_drive_metadata"), "Google Drive Get Shared Drive Metadata"; got != want {
		t.Fatalf("title = %q, want %q", got, want)
	}
}
