package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestServerMetadataIconsPromptsCompletionsAndResources(t *testing.T) {
	server := NewWithManagerAndDispatcher(staging.New(time.Hour, 16), nil, nil)
	ctx := context.Background()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := server.MCP.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	initResult := session.InitializeResult()
	if initResult == nil || initResult.ServerInfo == nil {
		t.Fatalf("expected serverInfo in initialize result")
	}
	info := initResult.ServerInfo
	if info.Title != "Google Workspace" {
		t.Fatalf("serverInfo.Title = %q, want %q", info.Title, "Google Workspace")
	}
	if info.WebsiteURL != serverWebsiteURL {
		t.Fatalf("serverInfo.WebsiteURL = %q, want %q", info.WebsiteURL, serverWebsiteURL)
	}
	if info.Description == "" {
		t.Fatalf("expected non-empty serverInfo.Description")
	}
	if len(info.Icons) == 0 || !strings.HasPrefix(info.Icons[0].Source, "data:image/svg+xml;base64,") {
		t.Fatalf("unexpected serverInfo.Icons = %#v", info.Icons)
	}
	if initResult.Capabilities == nil || initResult.Capabilities.Completions == nil {
		t.Fatalf("expected completions capability to be advertised")
	}
	if initResult.Capabilities.Resources == nil {
		t.Fatalf("expected resources capability to be advertised")
	}

	prompts, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	if len(prompts.Prompts) != 4 {
		t.Fatalf("expected 4 prompts, got %d", len(prompts.Prompts))
	}
	for _, prompt := range prompts.Prompts {
		if len(prompt.Icons) == 0 {
			t.Fatalf("prompt %q missing icons", prompt.Name)
		}
		for _, arg := range prompt.Arguments {
			if strings.TrimSpace(arg.Title) == "" {
				t.Fatalf("prompt %q arg %q missing Title", prompt.Name, arg.Name)
			}
		}
	}

	gotPrompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "triage_inbox",
		Arguments: map[string]string{"time_window": "7d"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if gotPrompt.Description == "" {
		t.Fatalf("expected GetPromptResult.Description to be populated")
	}

	comp, err := session.Complete(ctx, &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "find_anything"},
		Argument: mcp.CompleteParamsArgument{Name: "surfaces", Value: "g"},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(comp.Completion.Values) != 1 || comp.Completion.Values[0] != "gmail" {
		t.Fatalf("unexpected completion values = %#v", comp.Completion.Values)
	}

	resources, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(resources.Resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(resources.Resources))
	}
	readInfo, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: resourceServerInfoURI})
	if err != nil {
		t.Fatalf("ReadResource(%s): %v", resourceServerInfoURI, err)
	}
	if len(readInfo.Contents) != 1 || !strings.Contains(readInfo.Contents[0].Text, `"version"`) {
		t.Fatalf("unexpected server info resource = %#v", readInfo.Contents)
	}
	readAuth, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: resourceAuthStatusURI})
	if err != nil {
		t.Fatalf("ReadResource(%s): %v", resourceAuthStatusURI, err)
	}
	var authBody map[string]any
	if err := json.Unmarshal([]byte(readAuth.Contents[0].Text), &authBody); err != nil {
		t.Fatalf("invalid auth status JSON: %v", err)
	}
	if authBody["backend"] != "google_rest" {
		t.Fatalf("unexpected auth status backend = %#v", authBody["backend"])
	}
}

func TestFaviconHTTPHandlerDefaultCustomAndValidation(t *testing.T) {
	server := NewWithManagerAndDispatcher(staging.New(time.Hour, 16), nil, nil)
	handler := withLoopbackHostCheck(server.FaviconHTTPHandler())

	// Default embedded SVG icon.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/favicon.ico", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("default favicon status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/svg+xml" {
		t.Fatalf("default favicon Content-Type = %q, want image/svg+xml", got)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("expected CSP header on SVG favicon")
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("<svg")) {
		t.Fatalf("expected SVG payload")
	}

	// Non-loopback host rejected on loopback listener.
	badHost := httptest.NewRequest(http.MethodGet, "http://evil.example/favicon.ico", nil)
	badHost = badHost.WithContext(context.WithValue(badHost.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8765}))
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badHost)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback favicon status = %d, want 403", badRec.Code)
	}

	// POST rejected with 405.
	postReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/favicon.ico", nil)
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST favicon status = %d, want 405", postRec.Code)
	}

	// Custom PNG icon via GOOGLE_WORKSPACE_MCP_ICON_PATH.
	minimalPNG := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	}
	customPNGPath := filepath.Join(t.TempDir(), "custom.png")
	if err := os.WriteFile(customPNGPath, minimalPNG, 0o600); err != nil {
		t.Fatalf("write custom png: %v", err)
	}
	t.Setenv(serverIconEnvVar, customPNGPath)

	pngRec := httptest.NewRecorder()
	handler.ServeHTTP(pngRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/favicon.ico", nil))
	if pngRec.Code != http.StatusOK || pngRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("custom png status=%d ct=%q", pngRec.Code, pngRec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(pngRec.Body.Bytes(), minimalPNG) {
		t.Fatalf("custom png bytes did not match")
	}

	// Oversized icon (> 24 KiB) falls back to default SVG safely.
	oversizedPath := filepath.Join(t.TempDir(), "big.png")
	big := append(append([]byte{}, minimalPNG...), make([]byte, maxServerIconBytes+10)...)
	if err := os.WriteFile(oversizedPath, big, 0o600); err != nil {
		t.Fatalf("write oversized png: %v", err)
	}
	t.Setenv(serverIconEnvVar, oversizedPath)

	// Non-SVG XML file named .svg must fall back to default SVG.
	fakeSVG := filepath.Join(t.TempDir(), "fake.svg")
	if err := os.WriteFile(fakeSVG, []byte(`<?xml version="1.0"?><note>not svg</note>`), 0o600); err != nil {
		t.Fatalf("write fake svg: %v", err)
	}
	t.Setenv(serverIconEnvVar, fakeSVG)
	fakeRec := httptest.NewRecorder()
	handler.ServeHTTP(fakeRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/favicon.ico", nil))
	if fakeRec.Code != http.StatusOK || !bytes.Contains(fakeRec.Body.Bytes(), []byte(defaultServerIconSVG)) {
		t.Fatalf("non-SVG XML should fall back to default SVG")
	}

	// Medium custom PNG (> 4 KiB, <= 24 KiB) is served by /favicon.ico while
	// serverIcons() keeps inline _meta compact by falling back to default SVG.
	mediumPath := filepath.Join(t.TempDir(), "medium.png")
	medium := append(append([]byte{}, minimalPNG...), make([]byte, maxInlineServerIconSize+512)...)
	if err := os.WriteFile(mediumPath, medium, 0o600); err != nil {
		t.Fatalf("write medium png: %v", err)
	}
	t.Setenv(serverIconEnvVar, mediumPath)
	medRec := httptest.NewRecorder()
	handler.ServeHTTP(medRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/favicon.ico", nil))
	if medRec.Code != http.StatusOK || medRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("medium png should be served by /favicon.ico, got status=%d ct=%q", medRec.Code, medRec.Header().Get("Content-Type"))
	}
	inline := serverIcons(nil)
	if len(inline) != 1 || inline[0].MIMEType != "image/svg+xml" {
		t.Fatalf("inline serverIcons should stay compact for >4KiB icons, got %#v", inline)
	}
}

func TestVendorNamespacedMetaErrorHintsAndAnnotations(t *testing.T) {
	req := &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Meta: mcp.Meta{
				metaPrincipalKey:   "vendor-owner",
				"principal":        "legacy-owner",
				metaIdempotencyKey: "vendor-key",
				"idempotency_key":  "legacy-key",
			},
		},
	}
	if got := requestOwner(req); got != "vendor-owner" {
		t.Fatalf("requestOwner = %q, want vendor-owner", got)
	}
	if got, err := mutationIdempotencyKey(req, map[string]any{}); err != nil || got != "vendor-key" {
		t.Fatalf("mutationIdempotencyKey = %q, %v; want vendor-key, nil", got, err)
	}

	env := classifyToolError("google_drive_upload", errors.New("invalid arguments: missing source"))
	if env.Code != toolErrorInvalidArgument || env.Hint == "" {
		t.Fatalf("expected hint on INVALID_ARGUMENT error envelope, got %#v", env)
	}

	createDraft := hostedCapabilityAnnotations("Create Draft", registry.UniqueHostedCapability{
		ProposedName: "google_gmail_create_draft",
		Mutability:   "write",
	})
	if createDraft.DestructiveHint == nil || *createDraft.DestructiveHint {
		t.Fatalf("google_gmail_create_draft should have DestructiveHint=false, got %#v", createDraft)
	}
	trashMsg := hostedCapabilityAnnotations("Trash Message", registry.UniqueHostedCapability{
		ProposedName: "google_gmail_trash_message",
		Mutability:   "write",
	})
	if trashMsg.DestructiveHint == nil || !*trashMsg.DestructiveHint {
		t.Fatalf("google_gmail_trash_message should have DestructiveHint=true, got %#v", trashMsg)
	}

	createFilter := hostedCapabilityAnnotations("Create Filter", registry.UniqueHostedCapability{
		ProposedName: "google_gmail_create_filter",
		Mutability:   "write",
	})
	if createFilter.DestructiveHint == nil || !*createFilter.DestructiveHint {
		t.Fatalf("google_gmail_create_filter should stay DestructiveHint=true, got %#v", createFilter)
	}
	unconfigured := classifyToolError("google_drive_search", errors.New("google api client is not configured"))
	if strings.Contains(strings.ToLower(unconfigured.Hint), "transient") {
		t.Fatalf("unconfigured client should not get transient hint, got %#v", unconfigured)
	}

	link := driveResourceLink(map[string]any{
		"id":          "file123",
		"name":        "Report.pdf",
		"mimeType":    "application/pdf",
		"webViewLink": "https://drive.google.com/file/d/file123/view",
	})
	if link == nil || link.URI != "https://drive.google.com/file/d/file123/view" || link.Title != "Report.pdf" {
		t.Fatalf("unexpected driveResourceLink = %#v", link)
	}

	if v := shimProtocolVersion([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28"}}`), ""); v != "" {
		t.Fatalf("shimProtocolVersion should skip initialize, got %q", v)
	}
}

func TestBatchReadReportsProgressWhenRequested(t *testing.T) {
	server := NewWithManagerAndDispatcher(staging.New(time.Hour, 16), &services.Dispatcher{}, nil)
	ctx := context.Background()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := server.MCP.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}

	var mu sync.Mutex
	var progressEvents []*mcp.ProgressNotificationParams
	client := mcp.NewClient(&mcp.Implementation{Name: "progress-client", Version: "1.0.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			progressEvents = append(progressEvents, req.Params)
			mu.Unlock()
		},
	})
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	// Verify tool annotations on staging + batch tools through tools/list.
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundBatch := false
	foundListStaged := false
	for _, tool := range listed.Tools {
		switch tool.Name {
		case "google_workspace_batch_read":
			foundBatch = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatalf("google_workspace_batch_read should set DestructiveHint=false, got %#v", tool.Annotations)
			}
		case "google_write_list_staged":
			foundListStaged = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatalf("google_write_list_staged should set DestructiveHint=false, got %#v", tool.Annotations)
			}
		}
	}
	if !foundBatch || !foundListStaged {
		t.Fatalf("missing expected tools in tools/list: batch=%v list_staged=%v", foundBatch, foundListStaged)
	}

	// Send an actual MCP tools/call with a progressToken and assert monotonic notifications.
	params := &mcp.CallToolParams{
		Name: "google_workspace_batch_read",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"id": "a", "tool": "unknown_tool"},
				{"id": "b", "tool": "unknown_tool"},
			},
		},
	}
	params.SetProgressToken("batch-tok-1")
	if _, err := session.CallTool(ctx, params); err != nil {
		t.Fatalf("CallTool(batch_read): %v", err)
	}

	// Wait briefly for in-memory notification delivery.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(progressEvents)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(progressEvents) == 0 {
		t.Fatalf("expected at least 1 progress notification for batch_read")
	}
	prev := 0.0
	for _, ev := range progressEvents {
		if ev.ProgressToken != "batch-tok-1" {
			t.Fatalf("unexpected progressToken = %#v", ev.ProgressToken)
		}
		if ev.Progress <= prev {
			t.Fatalf("progress must increase monotonically: prev=%v got=%v", prev, ev.Progress)
		}
		prev = ev.Progress
	}
	if last := progressEvents[len(progressEvents)-1]; last.Progress != 2 || last.Total != 2 {
		t.Fatalf("expected final progress 2/2, got %v/%v", last.Progress, last.Total)
	}
}
