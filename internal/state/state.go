package state

import (
	"os"
	"path/filepath"
	"strings"
)

type Paths struct {
	Home, Token, ClientSecret, Downloads, AuditLog string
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
	return Paths{
		Home:         home,
		Token:        filepath.Join(home, "google_token.json"),
		ClientSecret: filepath.Join(home, "google_client_secret.json"),
		Downloads:    filepath.Join(home, "downloads", "google"),
		AuditLog:     filepath.Join(home, "logs", "google-write-audit.jsonl"),
	}
}
