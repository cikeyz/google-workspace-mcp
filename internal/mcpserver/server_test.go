package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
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
	t.Setenv(exposureProfileEnv, "full")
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

	wantTools := map[string]bool{
		"google_auth_status":       false,
		"google_chat_add_reaction": false,
		"google_write_list_staged": false,
		"google_write_cancel":      false,
		"google_write_commit":      false,
		"google_write_approve":     false,
	}
	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		schema, ok := tool.OutputSchema.(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Errorf("%s: expected object output schema, got %#v", tool.Name, tool.OutputSchema)
		}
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
	if len(tools.Tools) != 137 {
		t.Fatalf("tool count = %d, want 137 (90 legacy + 45 hosted-only + 1 batch + 1 approval control)", len(tools.Tools))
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
	dispatcher := services.New(nil)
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
			"spreadsheet_id":  "sheet-id",
			"range_":          "Sheet1!A1",
			"values":          [][]any{{"pending"}},
			"idempotency_key": "server-test-update-1",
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
	if operations[0].IdempotencyKey != "server-test-update-1" || operations[0].State != "staged" {
		t.Fatalf("staged operation contract = %#v", operations[0])
	}
	commit, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_write_commit",
		Arguments: map[string]any{"operation_id": operations[0].OperationID},
	})
	if err == nil && (commit == nil || !commit.IsError) {
		t.Fatal("commit without configured API unexpectedly succeeded")
	}
	if len(manager.List().Operations) != 1 {
		t.Fatal("failed commit consumed the staged operation")
	}
}

func TestStagedListWrapsOnlyCallerOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := testServer()
	client := connectStagingClient(t, ctx, server)
	defer client.Close()
	for _, owner := range []string{"other", "caller"} {
		if _, err := server.Staged.Stage(staging.Operation{ID: owner + "-op", Owner: owner, Tool: "test_write"}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := client.CallTool(ctx, &mcp.CallToolParams{
		Name: "google_write_list_staged",
		Meta: mcp.Meta{"principal": "caller"},
	})
	if err != nil || list.IsError {
		t.Fatalf("list staged = %#v, err = %v", list, err)
	}
	envelope, _ := list.StructuredContent.(map[string]any)
	items, _ := envelope["result"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["operation_id"] != "caller-op" {
		t.Fatalf("wrong staged list: %#v", list.StructuredContent)
	}
}

func TestStagingControlsAutonomousApprovalCancellationAndIdempotency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager := staging.New(time.Hour, 10)
	server := NewWithManagerAndDispatcher(manager, services.New(nil), nil)
	manager.SetApprovalPolicy(staging.ApprovalPolicy{Mode: staging.ApprovalAutonomous})
	clientSession := connectStagingClient(t, ctx, server)
	defer clientSession.Close()

	applied := false
	first, err := manager.Stage(staging.Operation{
		ID:             "autonomous-op",
		Tool:           "test_write",
		IdempotencyKey: "same-key",
		Apply: func(context.Context) (any, error) {
			applied = true
			return map[string]any{"ok": true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Stage(staging.Operation{Tool: "test_write", IdempotencyKey: "same-key"}); !errors.Is(err, staging.ErrDuplicate) {
		t.Fatalf("duplicate stage error = %v", err)
	}

	list, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_list_staged"})
	if err != nil || list.IsError {
		t.Fatalf("list staged = %#v, err = %v", list, err)
	}
	envelope, _ := list.StructuredContent.(map[string]any)
	operations, ok := envelope["result"].([]any)
	if !ok || len(operations) != 0 {
		t.Fatalf("unbound list should contain an empty result array, got %#v", list.StructuredContent)
	}

	commit, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_write_commit",
		Arguments: map[string]any{"operation_id": first.OperationID},
	})
	if err != nil || commit.IsError || !applied {
		t.Fatalf("autonomous commit = %#v, err = %v, applied = %v", commit, err, applied)
	}

	cancelled, err := manager.Stage(staging.Operation{ID: "cancel-op", Tool: "test_write"})
	if err != nil {
		t.Fatal(err)
	}
	cancelResult, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "google_write_cancel",
		Arguments: map[string]any{"operation_id": cancelled.OperationID},
	})
	if err != nil || cancelResult.IsError {
		t.Fatalf("cancel = %#v, err = %v", cancelResult, err)
	}
}

func TestStagingControlsRiskBasedAndStrictApprovalThroughMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager := staging.New(time.Hour, 10)
	server := NewWithManagerAndDispatcher(manager, services.New(nil), nil)
	clientSession := connectStagingClient(t, ctx, server)
	defer clientSession.Close()

	manager.SetApprovalPolicy(staging.ApprovalPolicy{Mode: staging.ApprovalRiskBased, HighRiskTools: map[string]bool{"danger": true}})
	risk, err := manager.Stage(staging.Operation{ID: "risk-op", Tool: "danger", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_commit", Arguments: map[string]any{"operation_id": risk.OperationID}})
	if err != nil || !blocked.IsError {
		t.Fatalf("risk commit = %#v, err = %v", blocked, err)
	}
	if envelope, ok := blocked.StructuredContent.(map[string]any); ok && envelope["code"] != "APPROVAL_REQUIRED" {
		t.Fatalf("risk error envelope = %#v", envelope)
	}
	approved, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_approve", Arguments: map[string]any{"operation_id": risk.OperationID}})
	if err != nil || approved.IsError {
		t.Fatalf("approval = %#v, err = %v", approved, err)
	}
	committed, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_commit", Arguments: map[string]any{"operation_id": risk.OperationID}})
	if err != nil || committed.IsError {
		t.Fatalf("approved risk commit = %#v, err = %v", committed, err)
	}

	manager.SetApprovalPolicy(staging.ApprovalPolicy{Mode: staging.ApprovalStrict})
	strict, err := manager.Stage(staging.Operation{ID: "strict-op", Tool: "safe", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	strictBlocked, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_commit", Arguments: map[string]any{"operation_id": strict.OperationID}})
	if err != nil || !strictBlocked.IsError {
		t.Fatalf("strict commit = %#v, err = %v", strictBlocked, err)
	}
	if envelope, ok := strictBlocked.StructuredContent.(map[string]any); ok && envelope["code"] != "APPROVAL_REQUIRED" {
		t.Fatalf("strict error envelope = %#v", envelope)
	}
}

func TestUnknownWriteOutcomeIsRetainedAndReportedThroughMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager := staging.New(time.Hour, 10)
	server := NewWithManagerAndDispatcher(manager, services.New(nil), nil)
	manager.SetApprovalPolicy(staging.ApprovalPolicy{Mode: staging.ApprovalAutonomous})
	clientSession := connectStagingClient(t, ctx, server)
	defer clientSession.Close()
	operation, err := manager.Stage(staging.Operation{ID: "unknown-op", Tool: "test_write", Apply: func(context.Context) (any, error) {
		return nil, staging.ErrUnknownOutcome
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_commit", Arguments: map[string]any{"operation_id": operation.OperationID}})
	if err != nil || !result.IsError {
		t.Fatalf("unknown commit = %#v, err = %v", result, err)
	}
	listed := manager.List().Operations
	if len(listed) != 1 || !listed[0].Unknown || !listed[0].Failed {
		t.Fatalf("unknown operation state = %#v", listed)
	}
}

func TestRestartedStagingRehydratesAndCommitsThroughMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	auditPath := filepath.Join(dir, "audit.jsonl")
	storePath := filepath.Join(dir, "staging.json")
	first := staging.NewWithAuditAndStore(time.Hour, 10, auditPath, storePath)
	operation, err := first.Stage(staging.Operation{ID: "restart-op", Tool: "test_write", Args: map[string]any{"value": "restored"}})
	if err != nil {
		t.Fatal(err)
	}
	second := staging.NewWithAuditAndStore(time.Hour, 10, auditPath, storePath)
	server := NewWithManagerAndDispatcher(second, services.New(nil), nil)
	second.SetApprovalPolicy(staging.ApprovalPolicy{Mode: staging.ApprovalAutonomous})
	called := false
	second.SetRehydrator(func(_ context.Context, op staging.Operation) (func(context.Context) (any, error), func(context.Context) error, error) {
		if op.Tool != "test_write" || op.Args["value"] != "restored" {
			t.Fatalf("rehydrated operation = %#v", op)
		}
		return func(context.Context) (any, error) {
			called = true
			return "restored", nil
		}, nil, nil
	})
	clientSession := connectStagingClient(t, ctx, server)
	defer clientSession.Close()
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "google_write_commit", Arguments: map[string]any{"operation_id": operation.OperationID}})
	if err != nil || result.IsError || !called {
		t.Fatalf("restarted commit = %#v, err = %v, called = %v", result, err, called)
	}
}

func connectStagingClient(t *testing.T, ctx context.Context, server *Server) *mcp.ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "staging-e2e-client", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	return clientSession
}

type closeBuffer struct{}

func testServer() *Server {
	return NewWithManagerAndDispatcher(staging.New(staging.DefaultTTL, staging.DefaultCapacity), services.New(googleapi.New(http.DefaultClient)), nil)
}

func (*closeBuffer) Write(p []byte) (int, error) { return len(p), nil }
func (*closeBuffer) Close() error                { return nil }
