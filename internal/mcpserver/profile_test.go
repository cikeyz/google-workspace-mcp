package mcpserver

import "testing"

func TestFullExposureProfileAllowsCompatibilitySurface(t *testing.T) {
	for _, name := range []string{"google_drive_search", "google_forms_create", "google_write_commit"} {
		if !toolAllowedByProfile(ProfileFull, name) {
			t.Fatalf("full profile rejected %q", name)
		}
	}
}

func TestCompactExposureProfileKeepsControlTools(t *testing.T) {
	for _, name := range []string{"google_universal_search", "google_drive_search", "google_write_commit"} {
		if !toolAllowedByProfile(ProfileCompact, name) {
			t.Fatalf("compact profile rejected %q", name)
		}
	}
	if toolAllowedByProfile(ProfileCompact, "google_forms_create") {
		t.Fatal("compact profile exposed an unrelated mutation")
	}
}

func TestServiceExposureProfileMatchesServicePrefix(t *testing.T) {
	profile := ExposureProfile("service:drive")
	if !toolAllowedByProfile(profile, "google_auth_status") {
		t.Fatal("service profile hid auth status")
	}
	if !toolAllowedByProfile(profile, "google_drive_search") {
		t.Fatal("drive profile rejected a Drive tool")
	}
	if toolAllowedByProfile(profile, "google_gmail_search") {
		t.Fatal("drive profile exposed a Gmail tool")
	}
	if !toolAllowedByProfile(profile, "google_write_cancel") {
		t.Fatal("service profile hid write control")
	}
}

func TestBatchToolFollowsExposureProfile(t *testing.T) {
	if !toolAllowedByProfile(ProfileFull, "google_workspace_batch_read") {
		t.Fatal("full profile rejected batch reads")
	}
	if !toolAllowedByProfile(ProfileCompact, "google_workspace_batch_read") {
		t.Fatal("compact profile rejected batch reads")
	}
	if toolAllowedByProfile(ExposureProfile("service:drive"), "google_workspace_batch_read") {
		t.Fatal("service profile exposed cross-service batch reads")
	}
}

func TestServiceExposureProfileSupportsMultipleServices(t *testing.T) {
	profile := ExposureProfile("service:drive,gmail")
	for _, name := range []string{"google_drive_search", "google_gmail_search"} {
		if !toolAllowedByProfile(profile, name) {
			t.Fatalf("multi-service profile rejected %q", name)
		}
	}
	if toolAllowedByProfile(profile, "google_calendar_list") {
		t.Fatal("multi-service profile exposed Calendar")
	}
}
