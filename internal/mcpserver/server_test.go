package mcpserver

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStdioRunReturnsOnClosedInput(t *testing.T) {
	reader, writer := io.Pipe()
	_ = writer.Close()
	output := &closeBuffer{}
	err := testServer().Run(context.Background(), reader, output)
	if err != nil {
		t.Fatalf("run = %v", err)
	}
}

func TestServerAdvertisesTypedStagingToolsAndPrompts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := testServer()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantTools := map[string]bool{
		"google_write_list_staged": false,
		"google_write_cancel":      false,
		"google_write_commit":      false,
	}
	for _, tool := range tools.Tools {
		if _, ok := wantTools[tool.Name]; ok {
			wantTools[tool.Name] = true
			if tool.InputSchema == nil || tool.OutputSchema == nil {
				t.Fatalf("tool %q is missing a typed schema", tool.Name)
			}
		}
	}
	for name, found := range wantTools {
		if !found {
			t.Fatalf("tool %q was not advertised", name)
		}
	}

	prompts, err := clientSession.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantPrompts := map[string]bool{
		"triage_inbox":       false,
		"prep_meeting_brief": false,
		"summarize_thread":   false,
		"find_anything":      false,
	}
	for _, prompt := range prompts.Prompts {
		if _, ok := wantPrompts[prompt.Name]; ok {
			wantPrompts[prompt.Name] = true
		}
	}
	for name, found := range wantPrompts {
		if !found {
			t.Fatalf("prompt %q was not advertised", name)
		}
	}
}

func TestServerAdvertisesFullLegacyToolInventory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := testServer()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "inventory-test", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 135 {
		t.Fatalf("tool count = %d, want 135 (90 legacy + 45 hosted-only)", len(tools.Tools))
	}
	prompts, err := clientSession.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != 4 {
		t.Fatalf("prompt count = %d, want 4", len(prompts.Prompts))
	}
}

func TestManifestWritesAreStagedBeforeDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager := staging.New(staging.DefaultTTL, staging.DefaultCapacity)
	dispatcher := services.New(googleapi.New(http.DefaultClient))
	server := NewWithManagerAndDispatcher(manager, dispatcher, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "staging-test", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "google_sheets_update",
		Arguments: map[string]any{
			"spreadsheet_id": "sheet-id",
			"range_":         "Sheet1!A1",
			"values":         [][]any{{"pending"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("staging result is error: %#v", result)
	}
	operations := manager.List().Operations
	if len(operations) != 1 || operations[0].Tool != "google_sheets_update" {
		t.Fatalf("staged operations = %#v", operations)
	}
	commit, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_write_commit",
		Arguments: map[string]any{"operation_id": operations[0].OperationID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if commit.IsError {
		t.Fatalf("commit result is error: %#v", commit)
	}
	if len(manager.List().Operations) != 1 {
		t.Fatal("unsupported commit removed the staged operation")
	}
}

type closeBuffer struct{}

func testServer() *Server {
	return NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), services.New(googleapi.New(http.DefaultClient)), nil)
}

func (*closeBuffer) Write(p []byte) (int, error) { return len(p), nil }
func (*closeBuffer) Close() error                { return nil }
