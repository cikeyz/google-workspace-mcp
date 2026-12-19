package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
)

func TestBuildRevalidatorRejectsChangedDriveVersion(t *testing.T) {
	reads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files/file-1" {
			http.NotFound(w, r)
			return
		}
		reads++
		version := "1"
		if reads > 1 {
			version = "2"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"file-1","version":"` + version + `","modifiedTime":"2026-12-19T10:00:00Z","mimeType":"text/plain","parents":["folder-1"]}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	revalidate, checks, err := dispatcher.BuildRevalidator(context.Background(), "google_drive_update", map[string]any{"file_id": "file-1"})
	if err != nil {
		t.Fatal(err)
	}
	if revalidate == nil || len(checks) == 0 {
		t.Fatalf("revalidator nil = %t, checks = %#v", revalidate == nil, checks)
	}
	if err := revalidate(context.Background()); err == nil {
		t.Fatal("revalidation accepted a changed Drive version")
	}
}
