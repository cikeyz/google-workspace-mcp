package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
	"golang.org/x/oauth2"
)

func TestLoadTokenSourceReadsCompatibleCredentialFiles(t *testing.T) {
	dir := t.TempDir()
	paths := state.Paths{Home: dir, Token: filepath.Join(dir, "google_token.json"), ClientSecret: filepath.Join(dir, "google_client_secret.json")}
	if err := os.WriteFile(paths.ClientSecret, []byte(`{"installed":{"client_id":"client-id","client_secret":"client-secret","token_uri":"https://oauth.example/token"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Token, []byte(`{"token":"access","refresh_token":"refresh","expiry":"2099-01-01T00:00:00Z","scopes":["scope-a"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := LoadTokenSource(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	token, err := source.Token()
	if err != nil {
		t.Fatal(err)
	}
	if token.AccessToken != "access" || token.RefreshToken != "refresh" {
		t.Fatalf("token = %#v", token)
	}
	persisted, err := os.ReadFile(paths.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(persisted) || !bytes.Contains(persisted, []byte(`"scope-a"`)) {
		t.Fatalf("persisted token lost scopes: %s", persisted)
	}
}

func TestTokenEnvelopeAcceptsAccessTokenAlias(t *testing.T) {
	var raw tokenEnvelope
	if err := json.Unmarshal([]byte(`{"access_token":"access","refresh_token":"refresh"}`), &raw); err != nil {
		t.Fatal(err)
	}
	parsed, err := readTokenFromBytes(raw)
	if err != nil || parsed.AccessToken != "access" {
		t.Fatalf("parsed = %#v err = %v", parsed, err)
	}
}

type staticTokenSource struct {
	token *oauth2.Token
}

func (s staticTokenSource) Token() (*oauth2.Token, error) {
	return s.token, nil
}

func TestPersistingTokenSourceKeepsAccessTokenWhenPersistenceFails(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := &persistingTokenSource{
		source: staticTokenSource{token: &oauth2.Token{AccessToken: "new-access", RefreshToken: "old-refresh"}},
		path:   filepath.Join(blocker, "token.json"),
		template: tokenEnvelope{
			RefreshToken: "old-refresh",
		},
	}
	token, err := source.Token()
	if err != nil {
		t.Fatal(err)
	}
	if token.AccessToken != "new-access" {
		t.Fatalf("token = %#v", token)
	}
}

func TestPersistingTokenSourceFailsWhenNewRefreshTokenCannotPersist(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := &persistingTokenSource{
		source: staticTokenSource{token: &oauth2.Token{AccessToken: "new-access", RefreshToken: "new-refresh"}},
		path:   filepath.Join(blocker, "token.json"),
		template: tokenEnvelope{
			RefreshToken: "old-refresh",
		},
	}
	if _, err := source.Token(); err == nil {
		t.Fatal("new refresh token persistence failure unexpectedly succeeded")
	}
}

func TestPersistingTokenSourceUpdatesTemplateAfterPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	source := &persistingTokenSource{
		source: staticTokenSource{token: &oauth2.Token{
			AccessToken:  "access",
			TokenType:    "Bearer",
			RefreshToken: "refresh",
		}},
		path:     path,
		template: tokenEnvelope{RefreshToken: "refresh"},
	}
	if _, err := source.Token(); err != nil {
		t.Fatal(err)
	}
	if source.template.AccessToken != "access" || source.template.AccessTokenAlias != "access" {
		t.Fatalf("template was not updated after persistence: %#v", source.template)
	}
	if _, err := source.Token(); err != nil {
		t.Fatal(err)
	}
}

func TestPersistingTokenSourceSerializesConcurrentTemplateAccess(t *testing.T) {
	dir := t.TempDir()
	source := &persistingTokenSource{
		source: staticTokenSource{token: &oauth2.Token{
			AccessToken:  "access",
			TokenType:    "Bearer",
			RefreshToken: "refresh",
		}},
		path:     filepath.Join(dir, "token.json"),
		template: tokenEnvelope{RefreshToken: "refresh"},
	}
	const callers = 32
	var group sync.WaitGroup
	group.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer group.Done()
			if _, err := source.Token(); err != nil {
				t.Errorf("Token() = %v", err)
			}
		}()
	}
	group.Wait()
	if source.template.AccessToken != "access" || source.template.AccessTokenAlias != "access" {
		t.Fatalf("template = %#v", source.template)
	}
	if data, err := os.ReadFile(source.path); err != nil {
		t.Fatal(err)
	} else if !json.Valid(data) {
		t.Fatalf("persisted token is invalid JSON: %s", data)
	}
}

func readTokenFromBytes(raw tokenEnvelope) (*tokenEnvelope, error) {
	access := firstNonEmpty(raw.AccessToken, raw.AccessTokenAlias)
	if access == "" && raw.RefreshToken == "" {
		return nil, ErrCredentialsMissing
	}
	raw.AccessToken = access
	return &raw, nil
}

func TestForceRefreshDoesNotBindStoredSourceToRequestContext(t *testing.T) {
	calls := 0
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		// Return a token expiring in 1s (inside oauth2's 10s expiry delta) on
		// call 1 so the next Token() triggers a second refresh.
		expiresIn := 1
		if calls > 1 {
			expiresIn = 3600
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "token-" + string(rune('0'+calls)),
			"token_type":    "Bearer",
			"refresh_token": "refresh-1",
			"expires_in":    expiresIn,
		})
	}))
	defer tokenServer.Close()

	cfg := &oauth2.Config{
		ClientID:     "cid",
		ClientSecret: "csecret",
		Endpoint:     oauth2.Endpoint{TokenURL: tokenServer.URL},
	}
	src := &persistingTokenSource{
		source:   cfg.TokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}),
		config:   cfg,
		context:  context.Background(),
		path:     filepath.Join(t.TempDir(), "token.json"),
		template: tokenEnvelope{RefreshToken: "refresh-1", TokenType: "Bearer"},
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	if _, err := src.ForceRefresh(reqCtx); err != nil {
		t.Fatalf("ForceRefresh failed: %v", err)
	}
	// Cancel the original HTTP request context; future refreshes must still succeed.
	cancel()

	tok, err := src.Token()
	if err != nil {
		t.Fatalf("subsequent Token() failed after ForceRefresh request ctx cancelled: %v", err)
	}
	if tok.AccessToken != "token-2" {
		t.Fatalf("expected refreshed token-2, got %q", tok.AccessToken)
	}
}
