package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
)

func TestWritePrivateFileCleansTemporaryAfterSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.json")
	if err := writePrivateFile(path, []byte("token")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "token" {
		t.Fatalf("published file = %q, err = %v", got, err)
	}
	temporary := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if _, err := os.Stat(temporary); !os.IsNotExist(err) {
		t.Fatalf("temporary file still exists, err = %v", err)
	}
}

func TestWorkspaceScopesCoverFullUserLevelMutationSurface(t *testing.T) {
	want := map[string]bool{
		"https://www.googleapis.com/auth/gmail.settings.basic": false,
		"https://www.googleapis.com/auth/chat.spaces":          false,
		"https://www.googleapis.com/auth/chat.memberships":     false,
	}
	for _, scope := range WorkspaceScopes {
		if _, ok := want[scope]; ok {
			want[scope] = true
		}
	}
	for scope, found := range want {
		if !found {
			t.Fatalf("WorkspaceScopes missing %s", scope)
		}
	}
}

func TestAuthorizationURLPersistsPKCESession(t *testing.T) {
	dir := t.TempDir()
	paths := state.Resolve(filepath.Join(dir, "google-workspace.exe"))
	secret := []byte(`{"installed":{"client_id":"client-id","client_secret":"client-secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["http://localhost:1"]}}`)
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ClientSecret, secret, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_REDIRECT_URI", "http://localhost:1")
	value, err := AuthorizationURL(paths)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	for _, key := range []string{"state", "code_challenge", "code_challenge_method", "redirect_uri"} {
		if query.Get(key) == "" {
			t.Fatalf("authorization URL missing %s: %s", key, value)
		}
	}
	if query.Get("code_challenge_method") != "S256" {
		t.Fatalf("code challenge method = %q", query.Get("code_challenge_method"))
	}
	if _, err := os.Stat(paths.PendingAuth); err != nil {
		t.Fatal(err)
	}
}

func TestExchangeAuthCodeWritesCompatibleToken(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("code_verifier") == "" {
			t.Fatal("missing PKCE verifier")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access","refresh_token":"refresh","token_type":"Bearer","expires_in":3600,"scope":"scope-a"}`))
	}))
	defer tokenServer.Close()

	dir := t.TempDir()
	paths := state.Resolve(filepath.Join(dir, "google-workspace.exe"))
	secret := []byte(`{"installed":{"client_id":"client-id","client_secret":"client-secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"` + tokenServer.URL + `","redirect_uris":["http://localhost:1"]}}`)
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ClientSecret, secret, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AuthorizationURL(paths); err != nil {
		t.Fatal(err)
	}
	if err := ExchangeAuthCode(context.Background(), paths, "http://localhost:1?code=abc&state="+pendingState(t, paths)+"&scope=scope-a"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.Token)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["refresh_token"] != "refresh" || payload["token"] != "access" {
		t.Fatalf("token payload = %#v", payload)
	}
	if !strings.Contains(string(data), "scope-a") {
		t.Fatalf("granted scope missing: %s", data)
	}
	if _, err := os.Stat(paths.PendingAuth); !os.IsNotExist(err) {
		t.Fatalf("pending auth still exists, err = %v", err)
	}
}

func TestExchangeAuthCodeRejectsCallbackWithoutState(t *testing.T) {
	dir := t.TempDir()
	paths := state.Resolve(filepath.Join(dir, "google-workspace.exe"))
	secret := []byte(`{"installed":{"client_id":"client-id","client_secret":"client-secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["http://localhost:1"]}}`)
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ClientSecret, secret, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_REDIRECT_URI", "http://localhost:1")
	if _, err := AuthorizationURL(paths); err != nil {
		t.Fatal(err)
	}
	err := ExchangeAuthCode(context.Background(), paths, "http://localhost:1?code=abc")
	if err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("ExchangeAuthCode error = %v", err)
	}
}

func TestValidateCallbackRedirectRejectsUnexpectedEndpoint(t *testing.T) {
	if err := validateCallbackRedirect("http://localhost:2?code=abc", "http://localhost:1"); err == nil {
		t.Fatal("validateCallbackRedirect accepted an unexpected endpoint")
	}
	if err := validateCallbackRedirect("http://localhost:1?code=abc&state=state", "http://localhost:1"); err != nil {
		t.Fatalf("validateCallbackRedirect rejected a matching endpoint: %v", err)
	}
}

func pendingState(t *testing.T, paths state.Paths) string {
	t.Helper()
	data, err := os.ReadFile(paths.PendingAuth)
	if err != nil {
		t.Fatal(err)
	}
	var pending pendingAuth
	if err := json.Unmarshal(data, &pending); err != nil {
		t.Fatal(err)
	}
	return pending.State
}
