package auth

import (
	"bytes"
	"context"
	"encoding/json"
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
