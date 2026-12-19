package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPromptBuildersPreserveV26Guidance(t *testing.T) {
	triage := triageInboxPrompt(map[string]string{"time_window": "7d"})
	if !strings.Contains(triage, "is:unread newer_than:7d") || !strings.Contains(triage, "max_results=25") || !strings.Contains(triage, "never commit without the user reviewing") {
		t.Fatalf("triage prompt = %q", triage)
	}
	meeting := prepMeetingBriefPrompt(map[string]string{"event_id": "evt-1", "query": "planning"})
	if !strings.Contains(meeting, "google_calendar_get") || !strings.Contains(meeting, "Do not stage or commit anything") {
		t.Fatalf("meeting prompt = %q", meeting)
	}
	thread := summarizeThreadPrompt(map[string]string{"thread_id": "thread-1"})
	if !strings.Contains(thread, "detail level short") || !strings.Contains(thread, "Read-only: change nothing") {
		t.Fatalf("thread prompt = %q", thread)
	}
	find := findAnythingPrompt(map[string]string{"query": "budget"})
	if !strings.Contains(find, "surfaces: all") || !strings.Contains(find, "google_universal_search") {
		t.Fatalf("find prompt = %q", find)
	}
}

func TestPromptHandlerReturnsUserMessage(t *testing.T) {
	handler := promptText(summarizeThreadPrompt)
	result, err := handler(context.Background(), &mcp.GetPromptRequest{
		Params: &mcp.GetPromptParams{
			Name:      "summarize_thread",
			Arguments: map[string]string{"thread_id": "abc"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Messages) != 1 || result.Messages[0].Role != "user" {
		t.Fatalf("messages = %#v", result.Messages)
	}
	content, ok := result.Messages[0].Content.(*mcp.TextContent)
	if !ok || !strings.Contains(content.Text, "abc") {
		t.Fatalf("content = %#v", result.Messages[0].Content)
	}
}
