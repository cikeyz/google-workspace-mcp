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

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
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

func TestHostedMutationApplyUsesHostedBackend(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["method"] != "tools/call" {
			t.Fatalf("method = %#v", request["method"])
		}
		params := request["params"].(map[string]any)
		if params["name"] != "update_values" {
			t.Fatalf("hosted tool = %#v", params["name"])
		}
		arguments := params["arguments"].(map[string]any)
		if arguments["spreadsheetId"] != "sheet-id" || arguments["range"] != "Sheet1!A1" {
			t.Fatalf("hosted arguments = %#v", arguments)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"updated":true}}`))
	}))
	defer server.Close()
	client := &http.Client{Transport: rewriteGoogleHosts{base: server.URL, next: http.DefaultTransport}}
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	router := NewHostedRouter(client, manifest)
	dispatcher := NewWithHosted(nil, router)
	result, err := dispatcher.Apply(context.Background(), "google_sheets_update", map[string]any{
		"spreadsheet_id": "sheet-id",
		"range_":         "Sheet1!A1",
		"values":         []any{[]any{"value"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("hosted calls = %d, want 1", calls)
	}
	if result.(map[string]any)["updated"] != true {
		t.Fatalf("result = %#v", result)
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

func TestHostedReadArgsMapsCalendarWindows(t *testing.T) {
	args, supported := hostedReadArgs("google_calendar_list", "list_events", map[string]any{"start": "2026-01-01T00:00:00Z", "end": "2026-01-02T00:00:00Z"})
	if !supported || args["timeMin"] == nil || args["timeMax"] == nil {
		t.Fatalf("calendar arguments = %#v, supported = %v", args, supported)
	}
	if _, ok := args["start"]; ok {
		t.Fatalf("legacy start argument leaked: %#v", args)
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
