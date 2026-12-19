package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
)

func TestDriveSearchUsesUserArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("q"); got != "name contains 'report'" {
			t.Fatalf("q = %q", got)
		}
		if got := r.URL.Query().Get("pageSize"); got != "5" {
			t.Fatalf("pageSize = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_search", map[string]any{"query": "name contains 'report'", "max_results": 5})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["files"] == nil {
		t.Fatalf("result = %#v", result)
	}
}

func TestUnsupportedToolIsExplicit(t *testing.T) {
	api := googleapi.New(http.DefaultClient)
	_, err := New(api).Call(context.Background(), "google_drive_upload", map[string]any{})
	if err == nil {
		t.Fatal("expected unsupported handler error")
	}
}
