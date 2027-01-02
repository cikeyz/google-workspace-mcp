package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var ErrCredentialsMissing = errors.New("google workspace credentials are missing")

type clientSecretEnvelope struct {
	Installed *oauthClient `json:"installed"`
	Web       *oauthClient `json:"web"`
}

type oauthClient struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	TokenURI     string `json:"token_uri"`
}

type tokenEnvelope struct {
	AccessToken      string   `json:"token"`
	AccessTokenAlias string   `json:"access_token"`
	TokenType        string   `json:"token_type"`
	RefreshToken     string   `json:"refresh_token"`
	Expiry           string   `json:"expiry"`
	TokenURI         string   `json:"token_uri"`
	ClientID         string   `json:"client_id"`
	ClientSecret     string   `json:"client_secret"`
	Scopes           []string `json:"scopes"`
}

// LoadTokenSource reads the existing OAuth credential files from
// the resolved state directory. It never logs token or client-secret values.
func LoadTokenSource(ctx context.Context, paths state.Paths) (oauth2.TokenSource, error) {
	secret, err := readClient(paths.ClientSecret)
	if err != nil {
		return nil, err
	}
	token, err := readToken(paths.Token)
	if err != nil {
		return nil, err
	}
	config := &oauth2.Config{
		ClientID:     firstNonEmpty(secret.ClientID, token.ClientID),
		ClientSecret: firstNonEmpty(secret.ClientSecret, token.ClientSecret),
		Endpoint: oauth2.Endpoint{
			AuthURL:  "https://accounts.google.com/o/oauth2/auth",
			TokenURL: firstNonEmpty(secret.TokenURI, token.TokenURI, google.Endpoint.TokenURL),
		},
		Scopes: token.Scopes,
	}
	if config.ClientID == "" || config.ClientSecret == "" || token.RefreshToken == "" {
		return nil, fmt.Errorf("%w: incomplete OAuth client or refresh token", ErrCredentialsMissing)
	}
	return &persistingTokenSource{
		source:   config.TokenSource(ctx, token.OAuthToken()),
		config:   config,
		context:  ctx,
		path:     paths.Token,
		template: *token,
	}, nil
}

func readClient(path string) (*oauthClient, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read OAuth client metadata: %w", err)
	}
	var envelope clientSecretEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("decode OAuth client metadata: %w", err)
	}
	client := envelope.Installed
	if client == nil {
		client = envelope.Web
	}
	if client == nil {
		return nil, fmt.Errorf("%w: client metadata has no installed or web client", ErrCredentialsMissing)
	}
	return client, nil
}

func readToken(path string) (*tokenEnvelope, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read OAuth token: %w", err)
	}
	var raw tokenEnvelope
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode OAuth token: %w", err)
	}
	access := firstNonEmpty(raw.AccessToken, raw.AccessTokenAlias)
	if access == "" && raw.RefreshToken == "" {
		return nil, fmt.Errorf("%w: token has no access or refresh token", ErrCredentialsMissing)
	}
	raw.AccessToken = access
	if raw.TokenType == "" {
		raw.TokenType = "Bearer"
	}
	if raw.Expiry == "" {
		raw.Expiry = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	}
	return &raw, nil
}

func (t *tokenEnvelope) OAuthToken() *oauth2.Token {
	expiry, err := time.Parse(time.RFC3339, strings.TrimSpace(t.Expiry))
	if err != nil {
		expiry = time.Now().UTC().Add(-time.Minute)
	}
	return &oauth2.Token{AccessToken: t.AccessToken, TokenType: t.TokenType, RefreshToken: t.RefreshToken, Expiry: expiry}
}

type persistingTokenSource struct {
	mu       sync.Mutex
	source   oauth2.TokenSource
	config   *oauth2.Config
	context  context.Context
	path     string
	template tokenEnvelope
}

func (s *persistingTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, err := s.source.Token()
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, errors.New("OAuth token source returned an empty token")
	}
	return s.persistLocked(token)
}

// ForceRefresh invalidates the cached access token and obtains a new one from
// the refresh token. Google can revoke an access token before its recorded
// expiry, so an HTTP 401 must be able to recover without waiting for expiry.
func (s *persistingTokenSource) ForceRefresh(ctx context.Context) (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config == nil {
		return nil, errors.New("OAuth token source cannot force refresh")
	}
	if ctx == nil {
		ctx = s.context
	}
	if ctx == nil {
		ctx = context.Background()
	}
	seed := s.template.OAuthToken()
	seed.Expiry = time.Time{}
	seed.AccessToken = ""
	refreshed, err := s.config.TokenSource(ctx, seed).Token()
	if err != nil {
		return nil, err
	}
	if refreshed == nil {
		return nil, errors.New("OAuth token refresh returned an empty token")
	}
	// Replace the cached source with a long-lived context so future refreshes
	// never inherit a request-scoped context that cancels after this HTTP call.
	baseCtx := s.context
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	s.source = s.config.TokenSource(baseCtx, refreshed)
	return s.persistLocked(refreshed)
}

func (s *persistingTokenSource) persistLocked(token *oauth2.Token) (*oauth2.Token, error) {
	payload := s.template
	payload.AccessToken = token.AccessToken
	payload.AccessTokenAlias = token.AccessToken
	payload.TokenType = token.TokenType
	if token.RefreshToken != "" {
		payload.RefreshToken = token.RefreshToken
	}
	if !token.Expiry.IsZero() {
		payload.Expiry = token.Expiry.UTC().Format(time.RFC3339)
	}
	if tokenEnvelopeMatches(s.template, payload) {
		return token, nil
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return token, fmt.Errorf("encode refreshed OAuth token: %w", err)
	}
	// Refreshes use the same locked, same-directory atomic publication as
	// the explicit OAuth setup commands. A refreshed access token remains
	// usable in memory when persistence is temporarily unavailable. A newly
	// issued refresh token is different because losing it can strand the
	// account, so that failure remains fatal.
	persisted := false
	if err := writePrivateFile(s.path, append(data, '\n')); err != nil {
		if token.RefreshToken != "" && token.RefreshToken != s.template.RefreshToken {
			return token, fmt.Errorf("persist refreshed OAuth token: %w", err)
		}
		slog.Warn("could not persist refreshed OAuth token; continuing with in-memory token", "path", s.path, "error", err)
	} else {
		persisted = true
	}
	if persisted {
		s.template = payload
	}
	return token, nil
}

func tokenEnvelopeMatches(left, right tokenEnvelope) bool {
	return left.AccessToken == right.AccessToken &&
		left.AccessTokenAlias == right.AccessTokenAlias &&
		left.TokenType == right.TokenType &&
		left.RefreshToken == right.RefreshToken &&
		left.Expiry == right.Expiry
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
