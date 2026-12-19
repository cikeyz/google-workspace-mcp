package auth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
)

func TestLoadTokenSourceReadsPythonCompatibleFiles(t *testing.T) {
	dir := t.TempDir()
	paths := state.Paths{Home: dir, Token: filepath.Join(dir, "google_token.json"), ClientSecret: filepath.Join(dir, "google_client_secret.json")}
	if err := os.WriteFile(paths.ClientSecret, []byte(`{"installed":{"client_id":"client-id","client_secret":"client-secret","token_uri":"https://oauth.example/token"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Token, []byte(`{"token":"access","refresh_token":"refresh","scopes":["scope-a"]}`), 0o600); err != nil {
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

func readTokenFromBytes(raw tokenEnvelope) (*tokenEnvelope, error) {
	access := firstNonEmpty(raw.AccessToken, raw.AccessTokenAlias)
	if access == "" && raw.RefreshToken == "" {
		return nil, ErrCredentialsMissing
	}
	raw.AccessToken = access
	return &raw, nil
}
