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
		if request["method"] != "tools/call" {
			t.Fatalf("method = %v, want tools/call", request["method"])
		}
		params, ok := request["params"].(map[string]any)
		if !ok || params["name"] != "create_draft" {
			t.Fatalf("params = %#v", params)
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

	stageResult, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_gmail_create_draft",
		Arguments: map[string]any{"subject": "draft"},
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
