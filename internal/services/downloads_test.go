package services

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
)

func TestDriveDownloadPublishesCollisionSafeFile(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("GOOGLE_DOWNLOAD_DIR", directory)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/f1":
			if r.URL.Query().Get("alt") == "media" {
				_, _ = w.Write([]byte("hello"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"f1","name":"report.txt","mimeType":"text/plain","sha256Checksum":"2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824","capabilities":{"canDownload":true}}`))
		default:
			if r.URL.Query().Get("alt") == "media" {
				_, _ = w.Write([]byte("hello"))
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	// The metadata and media requests share the same path and are separated by alt.
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_download", map[string]any{"file_id": "f1"})
	if err != nil {
		t.Fatal(err)
	}
	path := result.(map[string]any)["path"].(string)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "hello" {
		t.Fatalf("download = %q, err = %v", data, err)
	}
	if !strings.HasPrefix(filepath.Base(path), "f1-") {
		t.Fatalf("path = %s", path)
	}
}

func TestDriveDownloadRejectsBytesAboveConfiguredLimit(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("GOOGLE_DOWNLOAD_DIR", directory)
	t.Setenv("GOOGLE_DOWNLOAD_MAX_BYTES", "4")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") == "media" {
			_, _ = w.Write([]byte("hello"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"f1","name":"report.txt","mimeType":"text/plain","capabilities":{"canDownload":true}}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	if _, err := New(api).Call(context.Background(), "google_drive_download", map[string]any{"file_id": "f1"}); err == nil || !strings.Contains(err.Error(), "GOOGLE_DOWNLOAD_MAX_BYTES") {
		t.Fatalf("download error = %v", err)
	}
}

func TestDriveRevisionDownloadChecksMD5(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("GOOGLE_DOWNLOAD_DIR", directory)
	digest := md5.Sum([]byte("revision"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/drive/v3/files/f1":
			_, _ = w.Write([]byte(`{"id":"f1","name":"archive.bin","mimeType":"application/octet-stream","capabilities":{"canDownload":true,"canReadRevisions":true}}`))
		case "/drive/v3/files/f1/revisions/r1":
			if r.URL.Query().Get("alt") == "media" {
				_, _ = w.Write([]byte("revision"))
				return
			}
			_, _ = w.Write([]byte(`{"id":"r1","mimeType":"application/octet-stream","originalFilename":"archive.bin","keepForever":true,"md5Checksum":"` + hex.EncodeToString(digest[:]) + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_revision_download", map[string]any{"file_id": "f1", "revision_id": "r1"})
	if err != nil {
		t.Fatal(err)
	}
	path := result.(map[string]any)["path"].(string)
	if data, _ := os.ReadFile(path); string(data) != "revision" {
		t.Fatalf("unexpected revision data: %q", data)
	}
}

func TestGmailAttachmentDownloadDecodesURLBase64(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("GOOGLE_DOWNLOAD_DIR", directory)
	encoded := base64.RawURLEncoding.EncodeToString([]byte("attachment"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"` + encoded + `"}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	result, err := New(googleapi.New(client)).Call(context.Background(), "google_gmail_attachment_download", map[string]any{"message_id": "m1", "attachment_id": "a1", "filename": "file.txt"})
	if err != nil {
		t.Fatal(err)
	}
	path := result.(map[string]any)["path"].(string)
	if data, _ := os.ReadFile(path); string(data) != "attachment" {
		t.Fatalf("unexpected attachment data: %q", data)
	}
}

func TestCalendarSuggestTimeMergesBusyWindows(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/calendar/v3/freeBusy" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"calendars":{"primary":{"busy":[{"start":"2026-12-20T10:00:00Z","end":"2026-12-20T11:00:00Z"},{"start":"2026-12-20T10:30:00Z","end":"2026-12-20T12:00:00Z"}]}}}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_calendar_suggest_time", map[string]any{"time_min": "2026-12-20T09:00:00Z", "time_max": "2026-12-20T13:00:00Z", "duration_minutes": 30})
	if err != nil {
		t.Fatal(err)
	}
	slots := result.(map[string]any)["slots"].([]map[string]any)
	if len(slots) != 2 || slots[0]["start"] != "2026-12-20T09:00:00Z" || slots[1]["start"] != "2026-12-20T12:00:00Z" {
		t.Fatalf("slots = %#v", slots)
	}
}

func TestExportExtensionCoversCommonFormats(t *testing.T) {
	cases := map[string]string{
		"application/vnd.oasis.opendocument.text": "odt",
		"application/rtf":                         "rtf",
		"application/epub+zip":                    "epub",
		"text/html":                               "html",
		"text/markdown":                           "md",
		"text/tab-separated-values":               "tsv",
		"application/zip":                         "zip",
		"image/svg+xml":                           "svg",
		"image/jpeg":                              "jpg",
	}
	for mimeType, want := range cases {
		if got := exportExtension(mimeType); got != want {
			t.Errorf("exportExtension(%q) = %q, want %q", mimeType, got, want)
		}
	}
}

func TestSupportedDriveExportMimeMatchesNativeType(t *testing.T) {
	cases := []struct {
		source string
		target string
		want   bool
	}{
		{"application/vnd.google-apps.document", "application/pdf", true},
		{"application/vnd.google-apps.document", "text/csv", false},
		{"application/vnd.google-apps.spreadsheet", "text/csv", true},
		{"application/vnd.google-apps.spreadsheet", "text/plain", false},
		{"application/vnd.google-apps.presentation", "text/plain", true},
		{"application/vnd.google-apps.drawing", "image/svg+xml", true},
		{"application/vnd.google-apps.drawing", "text/plain", false},
	}
	for _, test := range cases {
		if got := supportedDriveExportMime(test.source, test.target); got != test.want {
			t.Errorf("supportedDriveExportMime(%q, %q) = %v, want %v", test.source, test.target, got, test.want)
		}
	}
}

func TestDownloadSizeAcceptsJSONStringValues(t *testing.T) {
	if got, ok := downloadSize("1048576"); !ok || got != 1048576 {
		t.Fatalf("downloadSize(string) = %d, %v", got, ok)
	}
	if _, ok := downloadSize("not-a-size"); ok {
		t.Fatal("invalid string size unexpectedly accepted")
	}
}

func TestDriveDownloadRejectsUnsupportedExportMime(t *testing.T) {
	calledExport := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/doc-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"doc-1","name":"doc","mimeType":"application/vnd.google-apps.document","capabilities":{"canDownload":true}}`))
		case "/drive/v3/files/doc-1/export":
			calledExport = true
			t.Fatal("unsupported export request reached Drive")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Call(context.Background(), "google_drive_download", map[string]any{"file_id": "doc-1", "export_mime": "text/csv"})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("err = %v", err)
	}
	if calledExport {
		t.Fatal("export endpoint was called for an unsupported MIME type")
	}
}
