package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
)

func TestDocsCreateTrashesDocumentAfterBodyInsertFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanupCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/documents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"documentId":"doc-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/documents/doc-1:batchUpdate":
			cancel()
			http.Error(w, "insert failed", http.StatusBadRequest)
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v3/files/doc-1":
			cleanupCalled = true
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["trashed"] != true {
				t.Fatalf("cleanup body = %#v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"doc-1","trashed":true}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	dispatcher := New(api)
	_, err := dispatcher.Apply(ctx, "google_docs_create", map[string]any{"title": "Draft", "body": "body"})
	if err == nil {
		t.Fatal("expected initial body insert failure")
	}
	if !cleanupCalled {
		t.Fatal("document cleanup request was not sent")
	}
	if !strings.Contains(err.Error(), "doc-1") {
		t.Fatalf("cleanup error omitted document ID: %v", err)
	}
}

func TestDriveReadContentExportsGoogleDrawing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/drawing-1":
			_, _ = w.Write([]byte(`{"id":"drawing-1","name":"Drawing","mimeType":"application/vnd.google-apps.drawing","trashed":false}`))
		case "/drive/v3/files/drawing-1/export":
			if r.URL.Query().Get("mimeType") != "image/svg+xml" {
				t.Fatalf("export mime = %q", r.URL.Query().Get("mimeType"))
			}
			_, _ = w.Write([]byte(`<svg>ok</svg>`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_read_content", map[string]any{"file_id": "drawing-1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["content"] != "<svg>ok</svg>" {
		t.Fatalf("result = %#v", result)
	}
}
