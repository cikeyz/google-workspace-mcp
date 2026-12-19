package state

import (
	"os"
	"path/filepath"
	"strings"
)

type Paths struct {
	Home, Token, ClientSecret, PendingAuth, Downloads, AuditLog string
}

// Home resolves the state root without opening or reading credential files.
// GOOGLE_WORKSPACE_HOME is preferred for the Go runtime, while HERMES_HOME is
// retained as the compatibility fallback used by the Python server.
func Home(executable string) string {
	for _, key := range []string{"GOOGLE_WORKSPACE_HOME", "HERMES_HOME"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	if executable == "" {
		executable = os.Args[0]
	}
	base, err := filepath.Abs(executable)
	if err != nil {
		base = executable
	}
	return filepath.Join(filepath.Dir(base), "state")
}

func Resolve(executable string) Paths {
	home := Home(executable)
	token := filepath.Join(home, "google_token.json")
	clientSecret := filepath.Join(home, "google_client_secret.json")
	downloads := filepath.Join(home, "downloads", "google")
	if value := strings.TrimSpace(os.Getenv("GOOGLE_TOKEN_PATH")); value != "" {
		token = value
	}
	if value := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET_PATH")); value != "" {
		clientSecret = value
	}
	if value := strings.TrimSpace(os.Getenv("GOOGLE_DOWNLOAD_DIR")); value != "" {
		downloads = value
	}
	return Paths{
		Home:         home,
		Token:        token,
		ClientSecret: clientSecret,
		PendingAuth:  filepath.Join(home, "google_oauth_pending.json"),
		Downloads:    downloads,
		AuditLog:     filepath.Join(home, "logs", "google-write-audit.jsonl"),
	}
}
