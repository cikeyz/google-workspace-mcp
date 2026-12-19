package googleapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestDoJSONDecodesAndPreservesQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "name = 'demo'" {
			t.Fatalf("query = %q", r.URL.Query().Get("q"))
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("missing content type")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"file-1"}`))
	}))
	defer server.Close()

	client := New(server.Client())
	client.BaseURL = server.URL
	var got struct {
		ID string `json:"id"`
	}
	err := client.DoJSON(context.Background(), http.MethodPost, "/drive/v3/files", url.Values{"q": {"name = 'demo'"}}, map[string]string{"name": "demo"}, &got)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "file-1" {
		t.Fatalf("id = %q", got.ID)
	}
}

func TestAPIErrorAndRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down","errors":[{"reason":"rateLimitExceeded"}]}}`))
	}))
	defer server.Close()

	client := New(server.Client())
	client.BaseURL = server.URL
	err := client.DoJSON(context.Background(), http.MethodPost, "/drive/v3/files", nil, nil, nil)
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T", err)
	}
	if apiErr.Reason != "rateLimitExceeded" || apiErr.RetryAfter != 7*time.Second {
		t.Fatalf("unexpected error: %+v", apiErr)
	}
	if IsRetryableTransport(err) {
		t.Fatal("quota error classified as transport retry")
	}
}

func TestDoJSONRetriesReadAvailability(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	client := New(server.Client())
	client.BaseURL = server.URL
	var result map[string]any
	if err := client.DoJSON(context.Background(), http.MethodGet, "/health", nil, nil, &result); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || result["ok"] != true {
		t.Fatalf("calls=%d result=%#v", calls, result)
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	when := time.Now().Add(2 * time.Second)
	header := http.Header{"Retry-After": []string{when.UTC().Format(http.TimeFormat)}}
	if delay := RetryAfter(header); delay <= 0 {
		t.Fatalf("delay = %s", delay)
	}
}

func TestAPIErrorBodyIsJSON(t *testing.T) {
	err := newAPIError(&http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header)}, []byte(`{"error":{"message":"bad"}}`))
	apiErr := err.(*APIError)
	var decoded map[string]any
	if json.Unmarshal(apiErr.Body, &decoded) != nil {
		t.Fatal("body was not retained as JSON")
	}
}

func TestResumableUploadUsesSessionAndContentRange(t *testing.T) {
	starts, chunks := 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
			starts++
			if r.Header.Get("X-Upload-Content-Length") != "5" {
				t.Fatalf("upload length = %q", r.Header.Get("X-Upload-Content-Length"))
			}
			w.Header().Set("Location", server.URL+"/session")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/session":
			chunks++
			if got := r.Header.Get("Content-Range"); got != "bytes 0-4/5" {
				t.Fatalf("content range = %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.BaseURL = server.URL
	result, err := client.ResumableUpload(context.Background(), http.MethodPost, "/drive/v3/files", nil, map[string]any{"name": "demo"}, "text/plain", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if starts != 1 || chunks != 1 || result["id"] != "file-1" {
		t.Fatalf("starts=%d chunks=%d result=%#v", starts, chunks, result)
	}
}

func TestResumableUploadRewindsAfterPartial308(t *testing.T) {
	putCount := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
			w.Header().Set("Location", server.URL+"/session")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/session":
			putCount++
			body, _ := io.ReadAll(r.Body)
			switch putCount {
			case 1:
				if string(body) != "hello" || r.Header.Get("Content-Range") != "bytes 0-4/5" {
					t.Fatalf("first chunk body=%q range=%q", body, r.Header.Get("Content-Range"))
				}
				w.Header().Set("Range", "bytes=0-1")
				w.WriteHeader(http.StatusPermanentRedirect)
			case 2:
				if string(body) != "llo" || r.Header.Get("Content-Range") != "bytes 2-4/5" {
					t.Fatalf("rewound chunk body=%q range=%q", body, r.Header.Get("Content-Range"))
				}
				_, _ = w.Write([]byte(`{"id":"file-1"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.BaseURL = server.URL
	result, err := client.ResumableUpload(context.Background(), http.MethodPost, "/drive/v3/files", nil, map[string]any{"name": "demo"}, "text/plain", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if putCount != 2 || result["id"] != "file-1" {
		t.Fatalf("puts=%d result=%#v", putCount, result)
	}
}

func TestResumableUploadQueriesStatusWhen308HasNoRange(t *testing.T) {
	putCount := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
			w.Header().Set("Location", server.URL+"/session")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/session":
			putCount++
			body, _ := io.ReadAll(r.Body)
			if putCount == 1 {
				if string(body) != "hello" {
					t.Fatalf("first chunk body=%q", body)
				}
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			if putCount == 2 {
				if len(body) != 0 || r.Header.Get("Content-Range") != "bytes */5" {
					t.Fatalf("status query body=%q range=%q", body, r.Header.Get("Content-Range"))
				}
				w.Header().Set("Range", "bytes=0-1")
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			if string(body) != "llo" || r.Header.Get("Content-Range") != "bytes 2-4/5" {
				t.Fatalf("resumed chunk body=%q range=%q", body, r.Header.Get("Content-Range"))
			}
			_, _ = w.Write([]byte(`{"id":"file-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.BaseURL = server.URL
	result, err := client.ResumableUpload(context.Background(), http.MethodPost, "/drive/v3/files", nil, map[string]any{"name": "demo"}, "text/plain", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if putCount != 3 || result["id"] != "file-1" {
		t.Fatalf("puts=%d result=%#v", putCount, result)
	}
}

func TestResumableUploadQueriesCompletionAfterFinal308(t *testing.T) {
	putCount := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
			w.Header().Set("Location", server.URL+"/session")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/session":
			putCount++
			body, _ := io.ReadAll(r.Body)
			if putCount == 1 {
				if string(body) != "hello" || r.Header.Get("Content-Range") != "bytes 0-4/5" {
					t.Fatalf("chunk body=%q range=%q", body, r.Header.Get("Content-Range"))
				}
				w.Header().Set("Range", "bytes=0-4")
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			if len(body) != 0 || r.Header.Get("Content-Range") != "bytes */5" {
				t.Fatalf("completion query body=%q range=%q", body, r.Header.Get("Content-Range"))
			}
			_, _ = w.Write([]byte(`{"id":"file-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.BaseURL = server.URL
	result, err := client.ResumableUpload(context.Background(), http.MethodPost, "/drive/v3/files", nil, map[string]any{"name": "demo"}, "text/plain", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if putCount != 2 || result["id"] != "file-1" {
		t.Fatalf("puts=%d result=%#v", putCount, result)
	}
}
