package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePrefersGoogleWorkspaceHome(t *testing.T) {
	googleHome := filepath.Join(t.TempDir(), "google-state")
	hermesHome := filepath.Join(t.TempDir(), "legacy-state")
	t.Setenv("GOOGLE_WORKSPACE_HOME", "  "+googleHome+"  ")
	t.Setenv("HERMES_HOME", hermesHome)

	paths := Resolve(filepath.Join(t.TempDir(), "bin", "google-workspace.exe"))
	if paths.Home != googleHome {
		t.Fatalf("home = %q, want %q", paths.Home, googleHome)
	}
	if paths.Token != filepath.Join(paths.Home, "google_token.json") {
		t.Fatalf("token = %q", paths.Token)
	}
	if paths.ClientSecret != filepath.Join(paths.Home, "google_client_secret.json") {
		t.Fatalf("client secret = %q", paths.ClientSecret)
	}
	if paths.PendingAuth != filepath.Join(paths.Home, "google_oauth_pending.json") {
		t.Fatalf("pending auth = %q", paths.PendingAuth)
	}
	if paths.Downloads != filepath.Join(paths.Home, "downloads", "google") {
		t.Fatalf("downloads = %q", paths.Downloads)
	}
	if paths.AuditLog != filepath.Join(paths.Home, "logs", "google-write-audit.jsonl") {
		t.Fatalf("audit log = %q", paths.AuditLog)
	}
}

func TestResolveUsesHermesHomeWhenGoogleHomeIsEmpty(t *testing.T) {
	os.Unsetenv("GOOGLE_WORKSPACE_HOME")
	hermesHome := filepath.Join(t.TempDir(), "legacy-state")
	t.Setenv("HERMES_HOME", hermesHome)
	if got := Home(filepath.Join(t.TempDir(), "google-workspace.exe")); got != hermesHome {
		t.Fatalf("home = %q, want %q", got, hermesHome)
	}
}

func TestResolveDefaultsBesideExecutableWithoutReadingCredentials(t *testing.T) {
	os.Unsetenv("GOOGLE_WORKSPACE_HOME")
	os.Unsetenv("HERMES_HOME")
	executable := filepath.Join(t.TempDir(), "bin", "google-workspace.exe")
	want := filepath.Join(filepath.Dir(executable), "state")
	paths := Resolve(executable)
	if paths.Home != want {
		t.Fatalf("home = %q, want %q", paths.Home, want)
	}
	if _, err := os.Stat(paths.Token); !os.IsNotExist(err) {
		t.Fatalf("token was accessed or unexpectedly exists, stat error = %v", err)
	}
}

func TestResolveHonorsPathOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOOGLE_WORKSPACE_HOME", filepath.Join(dir, "state"))
	t.Setenv("GOOGLE_TOKEN_PATH", filepath.Join(dir, "token.json"))
	t.Setenv("GOOGLE_CLIENT_SECRET_PATH", filepath.Join(dir, "client.json"))
	t.Setenv("GOOGLE_DOWNLOAD_DIR", filepath.Join(dir, "downloads"))
	paths := Resolve(filepath.Join(dir, "google-workspace.exe"))
	if paths.Token != filepath.Join(dir, "token.json") || paths.ClientSecret != filepath.Join(dir, "client.json") || paths.Downloads != filepath.Join(dir, "downloads") {
		t.Fatalf("paths = %#v", paths)
	}
}
