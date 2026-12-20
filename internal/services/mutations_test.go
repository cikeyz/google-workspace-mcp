package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
)

func TestMutationOutcomeUnknownClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "hosted transport", err: &hosted.TransportError{Err: errors.New("connection reset")}, want: true},
		{name: "hosted server", err: &hosted.HTTPError{StatusCode: http.StatusBadGateway}, want: true},
		{name: "google bad request", err: &googleapi.APIError{Status: http.StatusBadRequest}, want: false},
		{name: "sentinel", err: staging.ErrUnknownOutcome, want: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := mutationOutcomeUnknown(test.err); got != test.want {
				t.Fatalf("mutationOutcomeUnknown(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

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

func TestDriveCommentReplyValidatesContentAndRequestsFields(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.Query().Get("fields") != "*" {
			t.Fatalf("fields = %q, want *", r.URL.Query().Get("fields"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["content"] != "reply" {
			t.Fatalf("body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"reply-1","content":"reply"}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	if _, err := dispatcher.Apply(context.Background(), "google_drive_comment_reply", map[string]any{"file_id": "file-1", "comment_id": "comment-1", "content": "  reply  "}); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("reply request was not sent")
	}
	if _, err := dispatcher.Apply(context.Background(), "google_drive_comment_reply", map[string]any{"file_id": "file-1", "comment_id": "comment-1", "content": "  "}); err == nil {
		t.Fatal("expected empty reply content to fail")
	}
}

func TestDriveMetadataUpdateRejectsEmptyPatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("empty metadata patch reached the server")
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Apply(context.Background(), "google_drive_metadata_update", map[string]any{"file_id": "file-1"})
	if err == nil || !strings.Contains(err.Error(), "at least one metadata field") {
		t.Fatalf("err = %v", err)
	}
}

func TestDriveLabelModifyValidatesFieldModifications(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	api := googleapi.New(server.Client())
	dispatcher := New(api)
	cases := []string{
		`null`,
		`[{"fieldId":""}]`,
		`[{"fieldId":"field-1","setTextValues":[]}]`,
		`[{"fieldId":"field-1","setTextValues":["a"],"unsetValues":true}]`,
		`[{"fieldId":"field-1","unknown":["a"]}]`,
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			_, err := dispatcher.Apply(context.Background(), "google_drive_label_modify", map[string]any{"file_id": "file-1", "label_id": "label-1", "field_modifications_json": raw})
			if err == nil {
				t.Fatal("expected field modification validation error")
			}
		})
	}
}

func TestDrivePageSizesStayWithinGoogleLimits(t *testing.T) {
	cases := []struct {
		name     string
		fallback int
		maximum  int
	}{
		{"files", 10, 1000},
		{"shared_drives", 100, 100},
		{"changes", 100, 1000},
		{"revisions", 100, 1000},
		{"comments", 100, 100},
		{"labels", 100, 100},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			args := map[string]any{"max_results": 100000}
			if got := boundedPageSize(args, "max_results", test.fallback, test.maximum); got != test.maximum {
				t.Fatalf("bounded page size = %d, want %d", got, test.maximum)
			}
			if got := boundedPageSize(map[string]any{"max_results": 0}, "max_results", test.fallback, test.maximum); got != 1 {
				t.Fatalf("zero page size = %d, want 1", got)
			}
		})
	}
}

func TestDriveRecentHonorsOrderDriveAndFullArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("orderBy"); got != "modifiedByMeTime desc" {
			t.Fatalf("orderBy = %q", got)
		}
		if got := r.URL.Query().Get("driveId"); got != "drive-1" {
			t.Fatalf("driveId = %q", got)
		}
		if got := r.URL.Query().Get("corpora"); got != "drive" {
			t.Fatalf("corpora = %q", got)
		}
		if got := r.URL.Query().Get("includeItemsFromAllDrives"); got != "true" {
			t.Fatalf("includeItemsFromAllDrives = %q", got)
		}
		if !strings.Contains(r.URL.Query().Get("fields"), "files(*)") || !strings.Contains(r.URL.Query().Get("fields"), "incompleteSearch") {
			t.Fatalf("fields = %q", r.URL.Query().Get("fields"))
		}
		_, _ = w.Write([]byte(`{"files":[],"incompleteSearch":true}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_recent", map[string]any{"order": "modifiedByMeTime", "drive_id": "drive-1", "full": true})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	if object["incomplete_search"] != true {
		t.Fatalf("result = %#v", object)
	}
}

func TestDriveSearchRequestsIncompleteSearchField(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields := r.URL.Query().Get("fields")
		if !strings.Contains(fields, "incompleteSearch") {
			t.Fatalf("fields = %q", fields)
		}
		_, _ = w.Write([]byte(`{"files":[],"incompleteSearch":false}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_search", map[string]any{"query": "name contains 'report'"})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["incomplete_search"] != false {
		t.Fatalf("result = %#v", result)
	}
}

func TestDriveChangesUseStableCursorEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/changes/startPageToken":
			if r.URL.Query().Get("driveId") != "drive-1" {
				t.Fatalf("driveId = %q", r.URL.Query().Get("driveId"))
			}
			_, _ = w.Write([]byte(`{"startPageToken":"start-1"}`))
		case "/drive/v3/changes":
			if r.URL.Query().Get("driveId") != "drive-1" {
				t.Fatalf("driveId = %q", r.URL.Query().Get("driveId"))
			}
			_, _ = w.Write([]byte(`{"changes":[{"fileId":"file-1","file":{"id":"file-1","title":"Legacy title"}}],"nextPageToken":"next-1","newStartPageToken":"start-2"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	start, err := dispatcher.Call(context.Background(), "google_drive_changes_start", map[string]any{"drive_id": "drive-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := start.(map[string]any)["start_page_token"]; got != "start-1" {
		t.Fatalf("start envelope = %#v", start)
	}
	changes, err := dispatcher.Call(context.Background(), "google_drive_changes", map[string]any{"drive_id": "drive-1", "page_token": "start-1"})
	if err != nil {
		t.Fatal(err)
	}
	object := changes.(map[string]any)
	if object["drive_id"] != "drive-1" || object["next_page_token"] != "next-1" || object["new_start_page_token"] != "start-2" {
		t.Fatalf("changes envelope = %#v", object)
	}
	items, ok := object["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("changes items = %#v", object["items"])
	}
	file := items[0].(map[string]any)["file"].(map[string]any)
	if file["name"] != "Legacy title" {
		t.Fatalf("file aliases = %#v", file)
	}
}

func TestDriveGetRequestsSafetyAndTimestampFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields := r.URL.Query().Get("fields")
		for _, expected := range []string{"createdTime", "webContentLink", "shared", "capabilities(canDownload,canEdit,canShare)"} {
			if !strings.Contains(fields, expected) {
				t.Fatalf("fields = %q, missing %s", fields, expected)
			}
		}
		_, _ = w.Write([]byte(`{"id":"file-1"}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	if _, err := New(api).Call(context.Background(), "google_drive_get", map[string]any{"file_id": "file-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestDrivePermissionsPaginateWithSafetyCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageSize") != "100" {
			t.Fatalf("pageSize = %q", r.URL.Query().Get("pageSize"))
		}
		page := r.URL.Query().Get("pageToken")
		switch page {
		case "":
			_, _ = w.Write([]byte(`{"permissions":[{"id":"p1"}],"nextPageToken":"page-2"}`))
		case "page-2":
			_, _ = w.Write([]byte(`{"permissions":[{"id":"p2"}]}`))
		default:
			t.Fatalf("unexpected page token %q", page)
		}
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_permissions", map[string]any{"file_id": "file-1"})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	if object["file_id"] != "file-1" || object["result_count"] != 2 {
		t.Fatalf("permissions envelope = %#v", object)
	}
	permissions := object["permissions"].([]any)
	if len(permissions) != 2 || permissions[0].(map[string]any)["id"] != "p1" || permissions[1].(map[string]any)["id"] != "p2" {
		t.Fatalf("permissions = %#v", permissions)
	}
}

func TestDrivePermissionsRejectsDuplicatePageToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"permissions":[],"nextPageToken":"same"}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Call(context.Background(), "google_drive_permissions", map[string]any{"file_id": "file-1"})
	if err == nil || !strings.Contains(err.Error(), "duplicate page token") {
		t.Fatalf("err = %v", err)
	}
}

func TestDriveMutationInputsFailClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drive/v3/files/folder-1" {
			_, _ = w.Write([]byte(`{"mimeType":"application/vnd.google-apps.folder"}`))
			return
		}
		t.Fatal("unexpected remote mutation request")
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	large := strings.Repeat("x", 50001)
	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{"empty folder name", "google_drive_create_folder", map[string]any{"name": "  "}, "name is required"},
		{"empty shortcut name", "google_drive_shortcut", map[string]any{"target_file_id": "file-1", "name": ""}, "name is required"},
		{"oversized comment", "google_drive_comment_create", map[string]any{"file_id": "file-1", "content": large}, "50,000"},
		{"oversized reply", "google_drive_comment_reply", map[string]any{"file_id": "file-1", "comment_id": "comment-1", "content": large}, "50,000"},
		{"empty update", "google_drive_update", map[string]any{"file_id": "file-1"}, "nothing to update"},
		{"multiple add parents", "google_drive_update", map[string]any{"file_id": "file-1", "add_parents": "p1,p2"}, "only one"},
		{"multiple remove parents", "google_drive_update", map[string]any{"file_id": "file-1", "remove_parents": "p1,p2"}, "only one"},
		{"same parents", "google_drive_update", map[string]any{"file_id": "file-1", "add_parents": "p1", "remove_parents": "p1"}, "different"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := dispatcher.Apply(context.Background(), test.tool, test.args)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want substring %q", err, test.want)
			}
		})
	}
	if _, err := dispatcher.Apply(context.Background(), "google_drive_copy", map[string]any{"file_id": "folder-1"}); err == nil || !strings.Contains(err.Error(), "does not copy folders") {
		t.Fatalf("folder copy err = %v", err)
	}
}

func TestDriveCreateFileUsesCanonicalContentAndVerifiesReadback(t *testing.T) {
	content := []byte("hello")
	digest := sha256.Sum256(content)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			var metadata map[string]any
			if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil {
				t.Fatal(err)
			}
			if metadata["name"] != "notes.txt" || metadata["mimeType"] != "text/plain" {
				t.Fatalf("metadata = %#v", metadata)
			}
			w.Header().Set("Location", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/upload-session":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != string(content) {
				t.Fatalf("uploaded content = %q", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/file-1":
			if !strings.Contains(r.URL.Query().Get("fields"), "sha256Checksum") {
				t.Fatalf("readback fields = %q", r.URL.Query().Get("fields"))
			}
			_, _ = w.Write([]byte(`{"id":"file-1","size":"5","sha256Checksum":"` + hex.EncodeToString(digest[:]) + `","mimeType":"text/plain"}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := New(api).Apply(context.Background(), "google_drive_create_file", map[string]any{
		"name":      "notes.txt",
		"content":   string(content),
		"mime_type": "text/plain",
	})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	if object["content_verified"] != true || object["size"] != len(content) {
		t.Fatalf("result = %#v", object)
	}
}

func TestDriveContentReadbackFailureIsUnknownOutcome(t *testing.T) {
	content := []byte("hello")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			w.Header().Set("Location", server.URL+"/upload-session")
		case r.Method == http.MethodPut && r.URL.Path == "/upload-session":
			_, _ = w.Write([]byte(`{"id":"file-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/file-1":
			_, _ = w.Write([]byte(`{"id":"file-1","size":"4","sha256Checksum":"bad","mimeType":"text/plain"}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	_, err := New(api).Apply(context.Background(), "google_drive_create_file", map[string]any{
		"name":      "notes.txt",
		"content":   string(content),
		"mime_type": "text/plain",
	})
	if err == nil || !errors.Is(err, staging.ErrUnknownOutcome) {
		t.Fatalf("err = %v, want unknown outcome", err)
	}
}
