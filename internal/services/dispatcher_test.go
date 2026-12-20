package services

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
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
	if result.(map[string]any)["items"] == nil {
		t.Fatalf("result = %#v", result)
	}
}

func TestPaginationRejectsInvalidInputs(t *testing.T) {
	api := googleapi.New(http.DefaultClient)
	dispatcher := New(api)
	for name, args := range map[string]map[string]any{
		"zero page size":       {"max_results": 0},
		"fractional page size": {"max_results": 1.5},
		"control token":        {"page_token": "bad\n token"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := dispatcher.Call(context.Background(), "google_drive_search", args)
			if err == nil {
				t.Fatal("expected pagination validation error")
			}
		})
	}
}

func TestDriveCanonicalContentAndSourceValidation(t *testing.T) {
	dispatcher := New(googleapi.New(http.DefaultClient))
	if err := dispatcher.ValidateMutationArguments("google_drive_create_file", map[string]any{
		"name":    "notes.txt",
		"content": "hello",
	}); err == nil || !strings.Contains(err.Error(), "mime_type is required") {
		t.Fatalf("missing MIME validation = %v", err)
	}
	for _, tool := range []string{"google_drive_upload", "google_drive_replace_content"} {
		args := map[string]any{}
		if tool == "google_drive_replace_content" {
			args["replace_acknowledged"] = true
		}
		if err := dispatcher.ValidateMutationArguments(tool, args); err == nil || !strings.Contains(err.Error(), "source or local_path is required") {
			t.Fatalf("%s missing source validation = %v", tool, err)
		}
	}
}

func TestPaginationRejectsRepeatedPageTokenFromREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") != "repeat" {
			t.Fatalf("page token = %q", r.URL.Query().Get("pageToken"))
		}
		_, _ = w.Write([]byte(`{"files":[{"id":"f1"}],"nextPageToken":"repeat"}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Call(context.Background(), "google_drive_search", map[string]any{"page_token": "repeat"})
	if err == nil || !strings.Contains(err.Error(), "cursor repeated") {
		t.Fatalf("err = %v", err)
	}
}

func TestDriveSearchPageSizeOneUsesRESTPaginationPath(t *testing.T) {
	if !preferLocalDrivePagination("google_drive_search", map[string]any{"max_results": 1}) {
		t.Fatal("page size one must use the REST pagination path")
	}
	if preferLocalDrivePagination("google_drive_search", map[string]any{"max_results": 2}) {
		t.Fatal("page size two should retain the hosted path")
	}
	if preferLocalDrivePagination("google_drive_recent", map[string]any{"max_results": 1}) {
		t.Fatal("the narrow workaround must not affect other list tools")
	}
}

func TestDriveSearchPageSizeOneBypassesHostedRouter(t *testing.T) {
	var hostedCalls int
	hostedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hostedCalls++
		http.Error(w, "hosted path must be bypassed", http.StatusInternalServerError)
	}))
	defer hostedServer.Close()
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			t.Fatalf("local path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"files":[{"id":"local-file"}],"nextPageToken":"next"}`))
	}))
	defer localServer.Close()
	descriptor := registry.LegacyTool{
		Name:        "google_drive_search",
		Mutability:  "read",
		Annotations: registry.ToolAnnotations{ReadOnly: true},
		Routing: registry.ToolRouting{
			PreferredBackend: "hosted_mcp",
			HostedEquivalents: []registry.HostedEquivalent{{
				Product:   "drive",
				Tool:      "search",
				Endpoints: []string{"/mcp/v1"},
			}},
		},
	}
	hostedRouter := &HostedRouter{
		clients: map[string]*hosted.Client{
			"drive/mcp/v1": hosted.NewClient(hostedServer.URL, hosted.WithHTTPClient(hostedServer.Client())),
		},
		descriptors: map[string]registry.LegacyTool{"google_drive_search": descriptor},
		schemas:     make(map[string]map[string]map[string]any),
		circuits:    make(map[string]hostedCircuit),
		policy:      HostedPolicy{MaxRetries: 1},
		callSlots:   make(chan struct{}, 1),
	}
	api := googleapi.New(localServer.Client())
	api.BaseURL = localServer.URL
	dispatcher := NewWithHosted(api, hostedRouter)
	result, err := dispatcher.Call(context.Background(), "google_drive_search", map[string]any{"max_results": 1})
	if err != nil {
		t.Fatal(err)
	}
	if hostedCalls != 0 {
		t.Fatalf("hosted call count = %d, want 0", hostedCalls)
	}
	items, ok := result.(map[string]any)["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("local result = %#v", result)
	}
}

func TestCalendarListUsesBoundedDocumentedDefaults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("maxResults"); got != "25" {
			t.Fatalf("maxResults = %q", got)
		}
		start, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("timeMin"))
		if err != nil {
			t.Fatalf("timeMin = %q: %v", r.URL.Query().Get("timeMin"), err)
		}
		end, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("timeMax"))
		if err != nil {
			t.Fatalf("timeMax = %q: %v", r.URL.Query().Get("timeMax"), err)
		}
		window := end.Sub(start)
		if window < 6*24*time.Hour || window > 8*24*time.Hour {
			t.Fatalf("calendar window = %s", window)
		}
		if r.URL.Query().Get("singleEvents") != "true" || r.URL.Query().Get("orderBy") != "startTime" {
			t.Fatalf("calendar ordering = %#v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_calendar_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["has_more"] != false {
		t.Fatalf("result = %#v", result)
	}
}

func TestCalendarSearchRequiresQueryAndUsesBoundedPageSize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("maxResults") != "2500" {
			t.Fatalf("maxResults = %q", r.URL.Query().Get("maxResults"))
		}
		if r.URL.Query().Get("q") != "launch" {
			t.Fatalf("q = %q", r.URL.Query().Get("q"))
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	dispatcher := New(api)
	if _, err := dispatcher.Call(context.Background(), "google_calendar_search_events", map[string]any{"max_results": 0}); err == nil {
		t.Fatal("expected empty query error")
	}
	result, err := dispatcher.Call(context.Background(), "google_calendar_search_events", map[string]any{"q": "launch", "max_results": 5000})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["result_count"] != 0 {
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

func TestHostedReadIsPrimary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["method"] != "tools/call" {
			t.Fatalf("method = %#v", request["method"])
		}
		params := request["params"].(map[string]any)
		if params["name"] != "search_files" {
			t.Fatalf("hosted tool = %#v", params["name"])
		}
		arguments := params["arguments"].(map[string]any)
		if arguments["pageSize"] != float64(7) || arguments["pageToken"] != "next" || arguments["maxResults"] != nil {
			t.Fatalf("hosted arguments = %#v", arguments)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"files":[{"id":"hosted-file"}],"nextPageToken":"next-2"}}}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_search", map[string]any{"query": "name contains 'report'", "max_results": 7, "page_token": "next"})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["items"].([]any)[0].(map[string]any)["id"] != "hosted-file" {
		t.Fatalf("result = %#v", result)
	}
	if _, ok := result.(map[string]any)["provenance"]; !ok {
		t.Fatalf("hosted result has no provenance: %#v", result)
	}
}

func TestSheetsMutationStaysOnLocalREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v4/spreadsheets/sheet-id/values/Sheet1!A1" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("valueInputOption") != "RAW" {
			t.Fatalf("valueInputOption = %q", r.URL.Query().Get("valueInputOption"))
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["range"] != "Sheet1!A1" {
			t.Fatalf("range = %#v", request["range"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"updatedRows":1}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	dispatcher := New(api)
	result, err := dispatcher.Apply(context.Background(), "google_sheets_update", map[string]any{
		"spreadsheet_id": "sheet-id",
		"range_":         "Sheet1!A1",
		"values":         []any{[]any{"value"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["updatedRows"] != float64(1) {
		t.Fatalf("result = %#v", result)
	}
}

func TestHostedMutationArgsPreservesAndRefusesArguments(t *testing.T) {
	args, supported := hostedMutationArgs("google_sheets_append", map[string]any{
		"spreadsheet_id":     "sheet-id",
		"range_":             "Sheet1!A1",
		"values":             []any{[]any{"value"}},
		"value_input_option": "RAW",
		"insert_data_option": "INSERT_ROWS",
	})
	if supported {
		t.Fatalf("hosted sheet arguments = %#v, supported = %v", args, supported)
	}
	args, supported = hostedMutationArgs("google_tasks_delete", map[string]any{"tasklist_id": "list-1", "task_id": "task-1"})
	if !supported || args["taskListId"] != "list-1" || args["taskId"] != "task-1" {
		t.Fatalf("hosted task arguments = %#v, supported = %v", args, supported)
	}
	if _, supported = hostedMutationArgs("google_sheets_update", map[string]any{
		"spreadsheet_id": "sheet-id",
		"range_":         "Sheet1!A1",
		"values":         []any{[]any{"value"}},
		"unknown":        "must-stay-local",
	}); supported {
		t.Fatal("unsupported hosted write argument was silently accepted")
	}
}

func TestHostedInsertDimensionDefaultsInheritFromBefore(t *testing.T) {
	args, supported := hostedMutationArgs("google_sheets_insert_dimension", map[string]any{
		"spreadsheet_id": "sheet-id",
		"sheet_id":       1,
		"dimension":      "ROWS",
		"start_index":    1,
		"end_index":      2,
	})
	if !supported || args["inheritFromBefore"] != true {
		t.Fatalf("hosted insert dimension arguments = %#v, supported = %v", args, supported)
	}
}

func TestHostedSchemaDiscoveryCachesInputSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["method"] != "tools/list" {
			t.Fatalf("method = %#v", request["method"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"search_files","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	if err := router.DiscoverSchemas(context.Background()); err != nil {
		t.Fatal(err)
	}
	schema, ok := router.Schema("google_drive_search")
	if !ok || schema["type"] != "object" {
		t.Fatalf("schema = %#v, ok=%v", schema, ok)
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok || properties["query"] == nil {
		t.Fatalf("properties = %#v", schema["properties"])
	}
}

func TestHostedV1OnlyEquivalentUsesFullEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/v1" {
			t.Fatalf("hosted path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"drives":[]}}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	if _, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_shared_drives", map[string]any{}); err != nil {
		t.Fatal(err)
	}
}

func TestHostedMalformedListFallsBackToLocalREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mcp/v1":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"unexpected":"malformed"}}`))
		case "/drive/v3/drives":
			_, _ = w.Write([]byte(`{"drives":[{"id":"local-drive"}]}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_shared_drives", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	items, ok := object["items"].([]any)
	if !ok || len(items) != 1 || items[0].(map[string]any)["id"] != "local-drive" {
		t.Fatalf("result = %#v", result)
	}
	provenance := object["provenance"].(map[string]any)
	if provenance["fallback_reason"] != "hosted_malformed_result" {
		t.Fatalf("provenance = %#v", provenance)
	}
}

func TestHostedEmptyListEnvelopeDoesNotFallbackToLocalREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/mcp/v1" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			return
		}
		t.Fatalf("unexpected local fallback path %s", r.URL.Path)
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_shared_drives", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object, ok := result.(map[string]any)
	if !ok || len(object["items"].([]any)) != 0 || object["result_count"] != 0 {
		t.Fatalf("empty hosted list = %#v", result)
	}
}

func TestHostedTransportFailureFallsBackToREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"files":[{"id":"local"}]}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: failingHostedTransport{next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_search", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	files := result.(map[string]any)["items"].([]any)
	if files[0].(map[string]any)["id"] != "local" {
		t.Fatalf("result = %#v", result)
	}
	provenance, ok := result.(map[string]any)["provenance"].(map[string]any)
	if !ok || provenance["backend"] != "google_rest" {
		t.Fatalf("fallback provenance = %#v", result.(map[string]any)["provenance"])
	}
}

func TestHostedProtocolMismatchFailsClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/mcp/") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"missing or invalid _meta field io.modelcontextprotocol/protocolVersion"}`))
			return
		}
		if r.URL.Path != "/drive/v3/files" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"files":[{"id":"protocol-fallback"}]}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	if _, err := NewWithHosted(api, router).Call(context.Background(), "google_drive_search", map[string]any{}); err == nil {
		t.Fatal("expected protocol mismatch to fail closed")
	}
}

func TestHostedQuotaDoesNotFallbackByDefault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"quota"}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	api := googleapi.New(client)
	api.BaseURL = server.URL
	_, err = NewWithHosted(api, router).Call(context.Background(), "google_drive_search", map[string]any{})
	if err == nil {
		t.Fatal("expected quota error")
	}
}

func TestHostedReadArgsRejectsLegacyOnlyArguments(t *testing.T) {
	if _, supported := hostedReadArgs("google_drive_get", "get_file_metadata", map[string]any{"file_id": "file-1", "full": true}); supported {
		t.Fatal("legacy-only full argument was sent to hosted Drive metadata")
	}
	if args, supported := hostedReadArgs("google_drive_get", "get_file_metadata", map[string]any{"file_id": "file-1"}); !supported || args["fileId"] != "file-1" {
		t.Fatalf("safe hosted arguments = %#v, supported = %v", args, supported)
	}
}

func TestHostedReadArgsKeepsContractSensitiveReadsLocal(t *testing.T) {
	if _, supported := hostedReadArgs("google_docs_read", "read_document", map[string]any{"document_id": "doc-1"}); supported {
		t.Fatal("Docs reads must remain on the local contract")
	}
	if _, supported := hostedReadArgs("google_drive_read_content", "get_file_content", map[string]any{"file_id": "file-1"}); supported {
		t.Fatal("Drive content reads must remain on the local contract")
	}
}

func TestHostedReadArgsKeepsCalendarListContractLocal(t *testing.T) {
	for _, args := range []map[string]any{
		{"start": "2026-01-01T00:00:00Z"},
		{"end": "2026-01-02T00:00:00Z"},
		{"q": "birthday"},
		{"calendar_id": "primary"},
		{"time_zone": "Asia/Manila"},
	} {
		if _, supported := hostedReadArgs("google_calendar_list", "list_events", args); supported {
			t.Fatalf("calendar list arguments must remain local: %#v", args)
		}
	}
}

func TestHostedReadArgsMapsCalendarSearchQuery(t *testing.T) {
	args, supported := hostedReadArgs("google_calendar_search_events", "search_events", map[string]any{"q": "birthday", "max_results": 5})
	if !supported || args["query"] != "birthday" || args["pageSize"] != 5 || args["q"] != nil {
		t.Fatalf("calendar search hosted arguments = %#v, supported = %v", args, supported)
	}
	if _, supported := hostedReadArgs("google_calendar_search_events", "search_events", map[string]any{"q": "birthday", "calendar_id": "primary"}); supported {
		t.Fatal("calendar-scoped searches must remain on local REST")
	}
}

func TestHostedReadArgsKeepsPagedRevisionsLocal(t *testing.T) {
	args, supported := hostedReadArgs("google_drive_revisions", "list_file_revisions", map[string]any{"file_id": "file-1"})
	if !supported || args["fileId"] != "file-1" {
		t.Fatalf("revision arguments = %#v, supported = %v", args, supported)
	}
	if _, supported := hostedReadArgs("google_drive_revisions", "list_file_revisions", map[string]any{"file_id": "file-1", "max_results": 2}); supported {
		t.Fatal("paged revisions must remain on local REST")
	}
}

func TestHostedReadArgsUsesProductPaginationFields(t *testing.T) {
	gmail, supported := hostedReadArgs("google_gmail_search_threads", "search_threads", map[string]any{"query": "in:inbox", "max_results": 7})
	if !supported || gmail["pageSize"] != 7 || gmail["maxResults"] != nil {
		t.Fatalf("Gmail hosted arguments = %#v, supported = %v", gmail, supported)
	}

	people, supported := hostedReadArgs("google_people_search_contacts", "search_contacts", map[string]any{"query": "Carl", "max_results": 7})
	if !supported || people["maxResults"] != 7 || people["pageSize"] != nil {
		t.Fatalf("People hosted arguments = %#v, supported = %v", people, supported)
	}

	chat, supported := hostedReadArgs("google_chat_search_conversations", "search_conversations", map[string]any{"query": "project", "max_results": 7, "page_token": "next"})
	if !supported || chat["spaceNameQuery"] != "project" || chat["pageSize"] != 7 || chat["pageToken"] != "next" || chat["query"] != nil {
		t.Fatalf("Chat hosted arguments = %#v, supported = %v", chat, supported)
	}
}

func TestHostedReadArgsMapsTasksFilter(t *testing.T) {
	args, supported := hostedReadArgs("google_tasks_list", "list_tasks", map[string]any{
		"tasklist_id":    "@default",
		"max_results":    7,
		"show_completed": false,
		"show_deleted":   true,
	})
	if !supported || args["pageSize"] != 7 || args["tasklistId"] != nil || args["showCompleted"] != nil || args["showDeleted"] != nil {
		t.Fatalf("Tasks hosted arguments = %#v, supported = %v", args, supported)
	}
	filter, ok := args["filter"].(map[string]any)
	if !ok || filter["taskListId"] != "~default" || filter["state"] != "UNCOMPLETED" || filter["includeDeleted"] != true {
		t.Fatalf("Tasks hosted filter = %#v", args["filter"])
	}

	if _, supported := hostedReadArgs("google_tasks_list", "list_tasks", map[string]any{"tasklist_id": "@default", "due_min": "2026-12-20"}); supported {
		t.Fatal("legacy date bounds must remain on local Tasks REST")
	}

	task, supported := hostedReadArgs("google_tasks_get", "get_task", map[string]any{"tasklist_id": "@default", "task_id": "task-1"})
	if !supported || task["taskId"] != "task-1" || task["tasklistId"] != nil {
		t.Fatalf("Task get hosted arguments = %#v, supported = %v", task, supported)
	}
}

func TestHostedReadArgsKeepsCalendarSuggestTimeLocal(t *testing.T) {
	if _, supported := hostedReadArgs("google_calendar_suggest_time", "suggest_time", map[string]any{
		"time_min":         "2026-12-20T09:00:00Z",
		"time_max":         "2026-12-20T13:00:00Z",
		"duration_minutes": 30,
	}); supported {
		t.Fatal("calendar suggest_time must remain on the local REST contract because hosted uses attendee emails")
	}
}

func TestUniversalDriveQueryUsesFullTextSyntax(t *testing.T) {
	if got, want := universalDriveQuery("MCP's\\notes"), `fullText contains 'MCP\'s\\notes'`; got != want {
		t.Fatalf("universal Drive query = %q, want %q", got, want)
	}
}

func TestHostedReadArgsMapsChatConversationID(t *testing.T) {
	args, supported := hostedReadArgs("google_chat_messages", "list_messages", map[string]any{"space_name": "spaces/abc", "max_results": 3})
	if !supported || args["conversationId"] != "spaces/abc" || args["spaceName"] != nil || args["pageSize"] != 3 {
		t.Fatalf("Chat message hosted arguments = %#v, supported = %v", args, supported)
	}
	if _, supported := hostedReadArgs("google_chat_members", "list_members", map[string]any{"space_name": "spaces/abc"}); supported {
		t.Fatal("Chat members must remain on local REST because the hosted endpoint does not publish list_members")
	}
}

func TestSheetsSafetyValidationRestored(t *testing.T) {
	d := New(nil)
	canonicalArgs := map[string]any{
		"spreadsheet_id":     "sheet-1",
		"range_":             "Sheet1!A1",
		"values":             []any{[]any{"value"}},
		"value_input_option": "raw",
		"major_dimension":    "rows",
	}
	if err := d.ValidateMutationArguments("google_sheets_update", canonicalArgs); err != nil {
		t.Fatalf("lowercase RAW rejected: %v", err)
	}
	if canonicalArgs["value_input_option"] != "RAW" {
		t.Fatalf("value_input_option was not canonicalized: %#v", canonicalArgs)
	}
	if canonicalArgs["major_dimension"] != "ROWS" {
		t.Fatalf("major_dimension was not canonicalized: %#v", canonicalArgs)
	}
	appendArgs := map[string]any{
		"spreadsheet_id":         "sheet-1",
		"range_":                 "Sheet1!A1",
		"values":                 []any{[]any{"value"}},
		"insert_data_option":     "overwrite",
		"overwrite_acknowledged": true,
	}
	if err := d.ValidateMutationArguments("google_sheets_append", appendArgs); err != nil {
		t.Fatalf("lowercase OVERWRITE rejected: %v", err)
	}
	if appendArgs["insert_data_option"] != "OVERWRITE" || appendArgs["value_input_option"] != "RAW" {
		t.Fatalf("sheet options were not canonicalized: %#v", appendArgs)
	}
	formulaArgs := map[string]any{
		"spreadsheet_id":     "sheet-1",
		"range_":             "Sheet1!A1",
		"values":             []any{[]any{"=IMPORTXML(\"https://example.invalid\", \"//a\")"}},
		"value_input_option": "USER_ENTERED",
	}
	if err := d.ValidateMutationArguments("google_sheets_update", formulaArgs); err == nil {
		t.Fatal("expected formula guard")
	}
	formulaArgs["allow_formulas"] = true
	if err := d.ValidateMutationArguments("google_sheets_update", formulaArgs); err != nil {
		t.Fatalf("allow_formulas should permit explicit formulas: %v", err)
	}
	overwriteArgs := map[string]any{
		"spreadsheet_id":     "sheet-1",
		"range_":             "Sheet1!A1",
		"values":             []any{[]any{"value"}},
		"insert_data_option": "OVERWRITE",
	}
	if err := d.ValidateMutationArguments("google_sheets_append", overwriteArgs); err == nil {
		t.Fatal("expected overwrite acknowledgement guard")
	}
	if err := d.ValidateMutationArguments("google_sheets_append", map[string]any{
		"spreadsheet_id":         "sheet-1",
		"range_":                 "Sheet1!A1",
		"values":                 []any{[]any{"value"}},
		"insert_data_option":     "OVERWRITE",
		"overwrite_acknowledged": true,
	}); err != nil {
		t.Fatalf("acknowledged overwrite rejected: %v", err)
	}
}

func TestDriveReadContentRejectsNegativeStart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("negative start should be rejected before an HTTP request")
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Call(context.Background(), "google_drive_read_content", map[string]any{"file_id": "file-1", "start_char": -5})
	if err == nil || !strings.Contains(err.Error(), "start_char") {
		t.Fatalf("error = %v, want start_char validation", err)
	}
}

func TestDriveReadContentRejectsUnboundedStart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("unbounded start should be rejected before an HTTP request")
	}))
	defer server.Close()
	api := googleapi.New(server.Client())
	api.BaseURL = server.URL
	_, err := New(api).Call(context.Background(), "google_drive_read_content", map[string]any{"file_id": "file-1", "start_char": 1_000_001})
	if err == nil || !strings.Contains(err.Error(), "start_char") {
		t.Fatalf("error = %v, want start_char validation", err)
	}
}

func TestDriveReadContentExportsGoogleNativeText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files/file-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file-1","name":"Notes","mimeType":"application/vnd.google-apps.document","trashed":false}`))
		case "/drive/v3/files/file-1/export":
			if r.URL.Query().Get("mimeType") != "text/plain" {
				t.Fatalf("export mime = %q", r.URL.Query().Get("mimeType"))
			}
			_, _ = w.Write([]byte("hello world"))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := New(api).Call(context.Background(), "google_drive_read_content", map[string]any{"file_id": "file-1", "max_chars": 5, "start_char": 1})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	if object["text"] != "ello " || object["content"] != "ello " || object["text_truncated"] != true {
		t.Fatalf("result = %#v", object)
	}
}

func TestDocsReadTruncatesOnRuneBoundaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/documents/doc-1" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"title":"Doc","body":{"content":[{"paragraph":{"elements":[{"textRun":{"content":"😀éx"}}]}}]}}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	result, err := New(api).Call(context.Background(), "google_docs_read", map[string]any{"document_id": "doc-1", "max_chars": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(map[string]any)
	if object["text"] != "😀é" || object["text_chars"] != 3 || object["text_truncated"] != true {
		t.Fatalf("result = %#v", result)
	}
}

func TestGmailModifyLabelsUsesAbsoluteServiceURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/msg-1/modify" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg-1"}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	result, err := New(api).Apply(context.Background(), "google_gmail_modify_labels", map[string]any{
		"message_id":    "msg-1",
		"add_label_ids": "STARRED",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["id"] != "msg-1" {
		t.Fatalf("result = %#v", result)
	}
}

func TestHostedResultNormalizationAcceptsWorkspaceKeys(t *testing.T) {
	result := normalizeLegacyResult("google_tasks_lists", nil, map[string]any{
		"taskLists":    []any{map[string]any{"id": "tasks-1"}},
		"hasMoreItems": true,
		"provenance":   map[string]any{"backend": "hosted_mcp"},
	})
	object := result.(map[string]any)
	if len(object["items"].([]any)) != 1 || object["has_more"] != true {
		t.Fatalf("normalized result = %#v", object)
	}
}

func TestDriveChangesNormalizationPreservesRestartCursor(t *testing.T) {
	result := normalizeLegacyResult("google_drive_changes", nil, map[string]any{
		"changes":           []any{map[string]any{"fileId": "file-1"}},
		"nextPageToken":     "next-1",
		"newStartPageToken": "restart-1",
	})
	object := result.(map[string]any)
	if got := object["new_start_page_token"]; got != "restart-1" {
		t.Fatalf("new_start_page_token = %#v", got)
	}
}

func TestDriveHostedResultAddsCanonicalItemAliases(t *testing.T) {
	result := normalizeLegacyResult("google_drive_search", nil, map[string]any{
		"files": []any{map[string]any{
			"id":       "file-1",
			"title":    "Report",
			"fileSize": "42",
			"viewUrl":  "https://drive.google.com/file/d/file-1/view",
			"parentId": "folder-1",
		}},
	})
	item := result.(map[string]any)["items"].([]any)[0].(map[string]any)
	for key, want := range map[string]any{
		"name":        "Report",
		"size":        "42",
		"webViewLink": "https://drive.google.com/file/d/file-1/view",
	} {
		if got := item[key]; got != want {
			t.Fatalf("%s = %#v, want %#v", key, got, want)
		}
	}
	parents := item["parents"].([]any)
	if len(parents) != 1 || parents[0] != "folder-1" {
		t.Fatalf("parents = %#v", parents)
	}
	if item["title"] != "Report" || item["fileSize"] != "42" || item["viewUrl"] == nil {
		t.Fatalf("hosted fields were not preserved: %#v", item)
	}
}

func TestDocumentAndSlideAcknowledgementsMatchPythonSemantics(t *testing.T) {
	d := New(nil)
	if err := d.ValidateMutationArguments("google_docs_update", map[string]any{"requests": []any{map[string]any{"insertText": map[string]any{}}}}); err != nil {
		t.Fatalf("non-destructive docs update rejected: %v", err)
	}
	if err := d.ValidateMutationArguments("google_docs_update", map[string]any{"requests": []any{map[string]any{"deleteContentRange": map[string]any{}}}}); err == nil {
		t.Fatal("expected destructive Docs acknowledgement")
	}
	for _, requestName := range []string{"deleteTab", "deleteHeader", "deleteFooter", "replaceNamedRangeContent", "deleteTableRow", "deleteTableColumn"} {
		if err := d.ValidateMutationArguments("google_docs_update", map[string]any{"requests": []any{map[string]any{requestName: map[string]any{}}}}); err == nil {
			t.Fatalf("expected unsupported Docs request %s to fail closed", requestName)
		}
	}
	if err := d.ValidateMutationArguments("google_slides_update", map[string]any{
		"requests":                 []any{map[string]any{"replaceAllText": map[string]any{"containsText": map[string]any{}, "replaceText": "x", "pageObjectIds": []any{"slide-1"}}}},
		"destructive_acknowledged": true,
	}); err != nil {
		t.Fatalf("scoped Slides replace rejected: %v", err)
	}
	if err := d.ValidateMutationArguments("google_slides_update", map[string]any{
		"requests":                 []any{map[string]any{"replaceAllText": map[string]any{"containsText": map[string]any{}, "replaceText": "x"}}},
		"destructive_acknowledged": true,
	}); err == nil {
		t.Fatal("expected deck-wide acknowledgement")
	}
	shapeArgs := map[string]any{
		"requests":                 []any{map[string]any{"replaceAllShapesWithImage": map[string]any{"pageObjectIds": []any{"slide-1"}}}},
		"destructive_acknowledged": true,
	}
	if err := d.ValidateMutationArguments("google_slides_update", shapeArgs); err != nil {
		t.Fatalf("scoped replaceAllShapesWithImage rejected: %v", err)
	}
	if err := d.ValidateMutationArguments("google_slides_update", map[string]any{
		"requests": []any{map[string]any{"replaceAllShapesWithImage": map[string]any{"pageObjectIds": []any{"slide-1"}}}},
	}); err == nil {
		t.Fatal("expected destructive acknowledgement for scoped replaceAllShapesWithImage")
	}
	for _, requestName := range []string{"deleteTableRow", "deleteTableColumn", "deleteParagraphBullets", "unknownRequest"} {
		if err := d.ValidateMutationArguments("google_slides_update", map[string]any{
			"requests":                 []any{map[string]any{requestName: map[string]any{}}},
			"destructive_acknowledged": true,
		}); err == nil {
			t.Fatalf("expected unsupported Slides request %s to fail closed", requestName)
		}
	}
	if err := d.ValidateMutationArguments("google_docs_update", map[string]any{
		"requests":                 []any{map[string]any{"unknownRequest": map[string]any{}}},
		"destructive_acknowledged": true,
	}); err == nil {
		t.Fatal("expected unsupported Docs request to fail closed")
	}
}

func TestDocsAndSlidesBatchUpdatesCapRequestCount(t *testing.T) {
	requests := make([]any, 51)
	for index := range requests {
		requests[index] = map[string]any{"insertText": map[string]any{}}
	}
	d := New(nil)
	for _, name := range []string{"google_docs_update", "google_slides_update"} {
		if err := d.ValidateMutationArguments(name, map[string]any{
			"requests":                 requests,
			"destructive_acknowledged": true,
		}); err == nil || !strings.Contains(err.Error(), "at most 50") {
			t.Fatalf("%s validation error = %v", name, err)
		}
	}
}

func TestSheetsInsertDimensionDefaultsInheritFromBefore(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		requests := body["requests"].([]any)
		insert := requests[0].(map[string]any)["insertDimension"].(map[string]any)
		if insert["inheritFromBefore"] != true {
			t.Fatalf("inheritFromBefore = %#v", insert["inheritFromBefore"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"replies":[]}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	api.BaseURL = server.URL
	if _, err := New(api).Apply(context.Background(), "google_sheets_insert_dimension", map[string]any{
		"spreadsheet_id": "sheet-1", "sheet_id": 1, "dimension": "ROWS", "start_index": 1, "end_index": 2,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHostedCalendarPatchPreservesUnchangedAttendees(t *testing.T) {
	args := map[string]any{
		"calendar_id": "primary",
		"event_id":    "event-1",
		"attendees":   "__unchanged__",
		"summary":     "Updated",
	}
	translated, supported := hostedMutationArgs("google_calendar_patch", args)
	if !supported {
		t.Fatal("calendar patch should remain hosted-compatible")
	}
	if _, ok := translated["addedAttendeeEmails"]; ok {
		t.Fatalf("unchanged attendees leaked into hosted args: %#v", translated)
	}
}

func TestResourceNamesKeepGooglePathSegments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/people/c123" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resourceName":"people/c123"}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	api := googleapi.New(client)
	result, err := New(api).Call(context.Background(), "google_people_get", map[string]any{"resource_name": "people/c123"})
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["resourceName"] != "people/c123" {
		t.Fatalf("result = %#v", result)
	}
}

type rewriteGoogleHosts struct {
	base string
	next http.RoundTripper
}

func (t rewriteGoogleHosts) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	base, err := url.Parse(t.base)
	if err != nil {
		return nil, err
	}
	clone.URL.Scheme = base.Scheme
	clone.URL.Host = base.Host
	return t.next.RoundTrip(clone)
}

type failingHostedTransport struct{ next http.RoundTripper }

func (t failingHostedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.Contains(request.URL.Host, "mcp.googleapis.com") {
		return nil, &url.Error{Op: "dial", URL: request.URL.String(), Err: net.ErrClosed}
	}
	return t.next.RoundTrip(request)
}
