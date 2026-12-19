package mcpserver

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStdioRunReturnsOnClosedInput(t *testing.T) {
	reader, writer := io.Pipe()
	_ = writer.Close()
	output := &closeBuffer{}
	err := New().Run(context.Background(), reader, output)
	if err != nil {
		t.Fatalf("run = %v", err)
	}
}

func TestServerAdvertisesTypedStagingToolsAndPrompts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := New()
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

type closeBuffer struct{}

func (*closeBuffer) Write(p []byte) (int, error) { return len(p), nil }
func (*closeBuffer) Close() error                { return nil }
