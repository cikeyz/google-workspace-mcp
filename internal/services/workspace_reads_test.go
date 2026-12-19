package services

import (
	"encoding/base64"
	"testing"
)

func TestExtractDocumentTextPreservesDocumentOrder(t *testing.T) {
	document := map[string]any{
		"tabs": []any{map[string]any{
			"documentTab": map[string]any{"body": map[string]any{"content": []any{
				map[string]any{"paragraph": map[string]any{"elements": []any{
					map[string]any{"textRun": map[string]any{"content": "first\n"}},
				}}},
				map[string]any{"table": map[string]any{"tableRows": []any{map[string]any{"tableCells": []any{
					map[string]any{"content": []any{map[string]any{"paragraph": map[string]any{"elements": []any{map[string]any{"textRun": map[string]any{"content": "A"}}}}}}},
					map[string]any{"content": []any{map[string]any{"paragraph": map[string]any{"elements": []any{map[string]any{"textRun": map[string]any{"content": "B"}}}}}}},
				}}}}},
			}}},
		}},
	}
	if got, want := extractDocumentText(document), "first\nA | B\n"; got != want {
		t.Fatalf("document text = %q, want %q", got, want)
	}
}

func TestExtractGmailBodyPrefersPlainText(t *testing.T) {
	plain := base64.RawURLEncoding.EncodeToString([]byte("plain body"))
	htmlBody := base64.RawURLEncoding.EncodeToString([]byte("<p>html body</p>"))
	payload := map[string]any{"mimeType": "multipart/alternative", "parts": []any{
		map[string]any{"mimeType": "text/html", "body": map[string]any{"data": htmlBody}},
		map[string]any{"mimeType": "text/plain", "body": map[string]any{"data": plain}},
	}}
	if got, want := extractGmailBody(payload), "plain body"; got != want {
		t.Fatalf("gmail body = %q, want %q", got, want)
	}
}

func TestCalendarPatchLeavesUnchangedAttendeesOut(t *testing.T) {
	body := calendarEventBody(map[string]any{"summary": "new title", "attendees": "__unchanged__"})
	if _, ok := body["attendees"]; ok {
		t.Fatalf("calendar body unexpectedly changed attendees: %#v", body)
	}
}

func TestSliceGmailBodyUsesRuneOffsets(t *testing.T) {
	body, start, end, total := sliceGmailBody("A😊BC", 1, 1, false)
	if body != "😊" || start != 1 || end != 2 || total != 4 {
		t.Fatalf("slice = %q, start=%d end=%d total=%d", body, start, end, total)
	}
}
