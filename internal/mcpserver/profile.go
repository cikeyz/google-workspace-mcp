package mcpserver

import (
	"os"
	"strings"
)

// ExposureProfile controls which compatibility tools are advertised. The
// default full profile preserves the complete public surface. Profiles only
// change discovery and registration, not the underlying execution contracts.
type ExposureProfile string

const (
	ProfileFull    ExposureProfile = "full"
	ProfileCompact ExposureProfile = "compact"
)

const exposureProfileEnv = "GOOGLE_WORKSPACE_MCP_PROFILE"

var compactToolNames = map[string]struct{}{
	"google_auth_status":            {},
	"google_universal_search":       {},
	"google_drive_search":           {},
	"google_drive_get":              {},
	"google_gmail_search":           {},
	"google_gmail_thread_get":       {},
	"google_calendar_list":          {},
	"google_calendar_get":           {},
	"google_people_search_contacts": {},
	"google_workspace_batch_read":   {},
	"google_write_list_staged":      {},
	"google_write_cancel":           {},
	"google_write_commit":           {},
}

// CurrentExposureProfile reads the profile once during server construction.
// Unknown values fail closed to the full compatibility profile so existing
// deployments remain unchanged when they contain an old environment value.
func CurrentExposureProfile() ExposureProfile {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(exposureProfileEnv)))
	if value == "compact" {
		return ProfileCompact
	}
	if strings.HasPrefix(value, "service:") && len(value) > len("service:") {
		return ExposureProfile(value)
	}
	return ProfileFull
}

func toolAllowedByProfile(profile ExposureProfile, name string) bool {
	if profile == ProfileFull || name == "google_auth_status" || strings.HasPrefix(name, "google_write_") {
		return true
	}
	if profile == ProfileCompact {
		_, ok := compactToolNames[name]
		return ok
	}
	if strings.HasPrefix(string(profile), "service:") {
		services := strings.Split(strings.TrimPrefix(string(profile), "service:"), ",")
		for _, service := range services {
			service = strings.TrimSpace(service)
			if service != "" && strings.HasPrefix(name, "google_"+service+"_") {
				return true
			}
		}
		return false
	}
	return true
}
