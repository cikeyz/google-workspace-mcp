package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestBuildRevalidatorRejectsChangedDriveReplaceTarget(t *testing.T) {
	targetReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files/file-1" {
			http.NotFound(w, r)
			return
		}
		targetReads++
		version := "1"
		if targetReads > 1 {
			version = "2"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"file-1","version":"` + version + `","modifiedTime":"2026-12-19T10:00:00Z","mimeType":"text/plain","parents":["folder-1"]}`))
	}))
	defer server.Close()
	path := t.TempDir() + string(os.PathSeparator) + "payload.txt"
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	revalidate, checks, err := dispatcher.BuildRevalidator(context.Background(), "google_drive_replace_content", map[string]any{
		"file_id": "file-1", "local_path": path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if revalidate == nil || len(checks) < 2 {
		t.Fatalf("revalidator checks = %#v", checks)
	}
	if err := revalidate(context.Background()); err == nil {
		t.Fatal("revalidation accepted a changed Drive replacement target")
	}
}

func TestBuildRevalidatorValidatesUploadRootBeforeSnapshot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	path := outside + string(os.PathSeparator) + "payload.txt"
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_UPLOAD_ROOT", root)
	dispatcher := New(googleapi.New(nil))
	if _, _, err := dispatcher.BuildRevalidator(context.Background(), "google_drive_upload", map[string]any{"local_path": path}); err == nil {
		t.Fatal("outside-root path was accepted during stage-time revalidation")
	}
}

func TestBuildRevalidatorValidatesUploadSizeBeforeSnapshot(t *testing.T) {
	root := t.TempDir()
	path := root + string(os.PathSeparator) + "payload.txt"
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_UPLOAD_ROOT", root)
	t.Setenv("GOOGLE_UPLOAD_MAX_BYTES", "5")
	dispatcher := New(googleapi.New(nil))
	if _, _, err := dispatcher.BuildRevalidator(context.Background(), "google_drive_upload", map[string]any{"local_path": path}); err == nil {
		t.Fatal("oversized path was accepted during stage-time revalidation")
	}
}

func TestUploadRevalidatorReappliesRootAtCommit(t *testing.T) {
	root := t.TempDir()
	path := root + string(os.PathSeparator) + "payload.txt"
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_UPLOAD_ROOT", root)
	dispatcher := New(googleapi.New(nil))
	revalidate, _, err := dispatcher.BuildRevalidator(context.Background(), "google_drive_upload", map[string]any{"local_path": path})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_UPLOAD_ROOT", t.TempDir())
	if err := revalidate(context.Background()); err == nil {
		t.Fatal("commit-time revalidation accepted a path outside the current upload root")
	}
}
