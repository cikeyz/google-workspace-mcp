package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const authPendingTTL = 10 * time.Minute

// WorkspaceScopes is the full user-level scope set used by the original
// Google Workspace server. The Go runtime owns the setup flow now, while the
// token file remains compatible with existing deployments.
var WorkspaceScopes = []string{
	"https://www.googleapis.com/auth/gmail.readonly",
	"https://www.googleapis.com/auth/gmail.send",
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.settings.basic",
	"https://www.googleapis.com/auth/calendar",
	"https://www.googleapis.com/auth/drive",
	"https://www.googleapis.com/auth/contacts.readonly",
	"https://www.googleapis.com/auth/spreadsheets",
	"https://www.googleapis.com/auth/documents",
	"https://www.googleapis.com/auth/forms.body",
	"https://www.googleapis.com/auth/forms.responses.readonly",
	"https://www.googleapis.com/auth/presentations",
	"https://www.googleapis.com/auth/tasks",
	"https://www.googleapis.com/auth/chat.messages",
	"https://www.googleapis.com/auth/chat.spaces",
	"https://www.googleapis.com/auth/chat.memberships",
	"https://www.googleapis.com/auth/chat.spaces.readonly",
	"https://www.googleapis.com/auth/chat.memberships.readonly",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/chat.users.readstate",
	"https://www.googleapis.com/auth/chat.users.spacesettings",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/meetings.space.created",
	"https://www.googleapis.com/auth/meetings.space.readonly",
}

type pendingAuth struct {
	State       string    `json:"state"`
	Verifier    string    `json:"code_verifier"`
	RedirectURI string    `json:"redirect_uri"`
	CreatedAt   time.Time `json:"created_at"`
}

// RedirectURI returns the configured OAuth callback. Google deprecated OOB
// callbacks, so the default is the same localhost copy-and-paste flow used by
// the previous implementation.
func RedirectURI() string {
	if value := strings.TrimSpace(os.Getenv("GOOGLE_REDIRECT_URI")); value != "" {
		return value
	}
	return "http://localhost:1"
}

// StoreClientSecret validates and copies a Google OAuth client JSON file into
// the configured state home with private file permissions.
func StoreClientSecret(paths state.Paths, source string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read OAuth client secret: %w", err)
	}
	var envelope struct {
		Installed json.RawMessage `json:"installed"`
		Web       json.RawMessage `json:"web"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("decode OAuth client secret: %w", err)
	}
	if len(envelope.Installed) == 0 && len(envelope.Web) == 0 {
		return errors.New("OAuth client secret must contain an installed or web client")
	}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return fmt.Errorf("create state home: %w", err)
	}
	if err := writePrivateFile(paths.ClientSecret, data); err != nil {
		return fmt.Errorf("store OAuth client secret: %w", err)
	}
	return nil
}

// AuthorizationURL creates and persists a short-lived PKCE session, then
// returns the URL for the user to open in a browser.
func AuthorizationURL(paths state.Paths) (string, error) {
	data, err := os.ReadFile(paths.ClientSecret)
	if err != nil {
		return "", fmt.Errorf("read OAuth client secret: %w", err)
	}
	config, err := google.ConfigFromJSON(data, WorkspaceScopes...)
	if err != nil {
		return "", fmt.Errorf("decode OAuth client secret: %w", err)
	}
	config.RedirectURL = RedirectURI()
	stateValue, err := randomURLValue(24)
	if err != nil {
		return "", fmt.Errorf("create OAuth state: %w", err)
	}
	verifier := oauth2.GenerateVerifier()
	pending := pendingAuth{State: stateValue, Verifier: verifier, RedirectURI: config.RedirectURL, CreatedAt: time.Now().UTC()}
	payload, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode pending OAuth session: %w", err)
	}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return "", fmt.Errorf("create state home: %w", err)
	}
	if err := writePrivateFile(paths.PendingAuth, append(payload, '\n')); err != nil {
		return "", fmt.Errorf("store pending OAuth session: %w", err)
	}
	return config.AuthCodeURL(stateValue, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier)), nil
}

// ExchangeAuthCode accepts either a raw code or a complete redirect URL and
// writes the compatible authorized-user token payload.
func ExchangeAuthCode(ctx context.Context, paths state.Paths, input string) error {
	pending, err := loadPending(paths)
	if err != nil {
		return err
	}
	trimmedInput := strings.TrimSpace(input)
	callbackURL := strings.HasPrefix(trimmedInput, "http://") || strings.HasPrefix(trimmedInput, "https://")
	if callbackURL {
		if err := validateCallbackRedirect(trimmedInput, pending.RedirectURI); err != nil {
			return err
		}
	}
	code, returnedState, grantedScopes, err := parseCallback(trimmedInput)
	if err != nil {
		return err
	}
	if callbackURL && (returnedState == "" || returnedState != pending.State) {
		return errors.New("OAuth state mismatch, run auth-url again")
	}
	data, err := os.ReadFile(paths.ClientSecret)
	if err != nil {
		return fmt.Errorf("read OAuth client secret: %w", err)
	}
	config, err := google.ConfigFromJSON(data, WorkspaceScopes...)
	if err != nil {
		return fmt.Errorf("decode OAuth client secret: %w", err)
	}
	config.RedirectURL = pending.RedirectURI
	token, err := config.Exchange(ctx, code, oauth2.VerifierOption(pending.Verifier))
	if err != nil {
		return fmt.Errorf("exchange OAuth code: %w", err)
	}
	if token.RefreshToken == "" {
		return errors.New("OAuth exchange returned no refresh token, run auth-url again with consent")
	}
	var client struct {
		Installed *oauthClient `json:"installed"`
		Web       *oauthClient `json:"web"`
	}
	if err := json.Unmarshal(data, &client); err != nil {
		return fmt.Errorf("decode OAuth client metadata: %w", err)
	}
	clientInfo := client.Installed
	if clientInfo == nil {
		clientInfo = client.Web
	}
	if len(grantedScopes) == 0 {
		grantedScopes = append([]string(nil), WorkspaceScopes...)
	}
	payload := tokenEnvelope{
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		Expiry:       token.Expiry.UTC().Format(time.RFC3339),
		TokenURI:     clientInfo.TokenURI,
		ClientID:     clientInfo.ClientID,
		ClientSecret: clientInfo.ClientSecret,
		Scopes:       grantedScopes,
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode OAuth token: %w", err)
	}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return fmt.Errorf("create state home: %w", err)
	}
	if err := writePrivateFile(paths.Token, append(encoded, '\n')); err != nil {
		return fmt.Errorf("store OAuth token: %w", err)
	}
	_ = os.Remove(paths.PendingAuth)
	return nil
}

// validateCallbackRedirect binds a pasted OAuth callback to the redirect URI
// that created the pending PKCE flow. Query parameters are intentionally
// ignored because Google adds code, state, and scope to the callback URL.
func validateCallbackRedirect(callback, expected string) error {
	callbackURL, err := url.Parse(callback)
	if err != nil {
		return fmt.Errorf("parse OAuth callback URL: %w", err)
	}
	expectedURL, err := url.Parse(expected)
	if err != nil {
		return fmt.Errorf("parse pending OAuth redirect URI: %w", err)
	}
	if callbackURL.Scheme != expectedURL.Scheme || callbackURL.Host != expectedURL.Host || callbackURL.EscapedPath() != expectedURL.EscapedPath() || callbackURL.Fragment != expectedURL.Fragment {
		return errors.New("OAuth callback redirect URI mismatch, run auth-url again")
	}
	return nil
}

func Check(ctx context.Context, paths state.Paths) error {
	source, err := LoadTokenSource(ctx, paths)
	if err != nil {
		return err
	}
	_, err = source.Token()
	return err
}

func loadPending(paths state.Paths) (pendingAuth, error) {
	data, err := os.ReadFile(paths.PendingAuth)
	if err != nil {
		return pendingAuth{}, errors.New("no pending OAuth session, run auth-url first")
	}
	var pending pendingAuth
	if err := json.Unmarshal(data, &pending); err != nil {
		return pendingAuth{}, fmt.Errorf("decode pending OAuth session: %w", err)
	}
	if pending.State == "" || pending.Verifier == "" || pending.RedirectURI == "" {
		return pendingAuth{}, errors.New("pending OAuth session is incomplete, run auth-url again")
	}
	if time.Since(pending.CreatedAt) > authPendingTTL {
		_ = os.Remove(paths.PendingAuth)
		return pendingAuth{}, errors.New("pending OAuth session expired, run auth-url again")
	}
	return pending, nil
}

func parseCallback(input string) (string, string, []string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", "", nil, errors.New("OAuth code or callback URL is required")
	}
	if !strings.HasPrefix(input, "http://") && !strings.HasPrefix(input, "https://") {
		return input, "", nil, nil
	}
	parsed, err := url.Parse(input)
	if err != nil {
		return "", "", nil, fmt.Errorf("parse OAuth callback URL: %w", err)
	}
	query := parsed.Query()
	code := query.Get("code")
	if code == "" {
		return "", "", nil, errors.New("OAuth callback URL has no code parameter")
	}
	scopes := strings.Fields(query.Get("scope"))
	return code, query.Get("state"), scopes, nil
}

func randomURLValue(size int) (string, error) {
	if size < 16 {
		size = 16
	}
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(10 * time.Second)
	for {
		lock, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_ = lock.Close()
			defer os.Remove(lockPath)
			break
		}
		if !os.IsExist(err) {
			return fmt.Errorf("create credential file lock: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > 10*time.Minute {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return errors.New("credential file is locked by another process")
		}
		time.Sleep(25 * time.Millisecond)
	}
	temporary := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(temporary)
		}
	}()
	if err := os.Rename(temporary, path); err == nil {
		published = true
		return nil
	} else if _, statErr := os.Stat(path); statErr != nil {
		if os.IsNotExist(statErr) {
			return fmt.Errorf("publish credential file: %w", err)
		}
		return fmt.Errorf("inspect existing credential file: %w", statErr)
	} else {
		// If direct publication failed while the target exists, move the old
		// credential to a same-directory backup first, then restore it if the
		// new publication fails. Never delete the only valid token.
		backup := fmt.Sprintf("%s.bak-%d", path, os.Getpid())
		if backupErr := os.Rename(path, backup); backupErr != nil {
			return fmt.Errorf("preserve existing credential file: %w", backupErr)
		}
		if publishErr := os.Rename(temporary, path); publishErr != nil {
			_ = os.Rename(backup, path)
			return fmt.Errorf("publish credential file: %w", publishErr)
		}
		if removeErr := os.Remove(backup); removeErr != nil {
			return fmt.Errorf("remove credential backup: %w", removeErr)
		}
		published = true
	}
	return nil
}
