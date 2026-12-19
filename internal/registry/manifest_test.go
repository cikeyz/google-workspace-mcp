package registry

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadAndExpectedCounts(t *testing.T) {
	m, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	if m.Source.PythonVersionLabel != "2.6" {
		t.Fatalf("python_version_label = %q, want %q", m.Source.PythonVersionLabel, "2.6")
	}
	if m.Counts.LegacyTools != 90 {
		t.Fatalf("legacy_tools = %d, want 90", m.Counts.LegacyTools)
	}
	if m.Counts.LegacyPrompts != 4 {
		t.Fatalf("legacy_prompts = %d, want 4", m.Counts.LegacyPrompts)
	}
	if m.Counts.LegacyStagedWrites != 38 {
		t.Fatalf("legacy_staged_writes = %d, want 38", m.Counts.LegacyStagedWrites)
	}
	if m.Counts.LegacyStagedWritesWithRevalidate != 28 {
		t.Fatalf("legacy_staged_writes_with_revalidate = %d, want 28", m.Counts.LegacyStagedWritesWithRevalidate)
	}
	if m.Counts.LegacyToolsWithHostedOverlap != 53 {
		t.Fatalf("legacy_tools_with_hosted_overlap = %d, want 53", m.Counts.LegacyToolsWithHostedOverlap)
	}
	if m.Counts.HostedGAProducts != 9 {
		t.Fatalf("hosted_ga_products = %d, want 9", m.Counts.HostedGAProducts)
	}
	if m.Counts.HostedGAToolsTotal != 101 {
		t.Fatalf("hosted_ga_tools_total = %d, want 101", m.Counts.HostedGAToolsTotal)
	}
	if m.Counts.HostedGAToolsInScope != 100 {
		t.Fatalf("hosted_ga_tools_in_scope = %d, want 100", m.Counts.HostedGAToolsInScope)
	}
	if m.Counts.HostedGAToolsOverlapping != 55 {
		t.Fatalf("hosted_ga_tools_overlapping = %d, want 55", m.Counts.HostedGAToolsOverlapping)
	}
	if m.Counts.HostedGAToolsUniqueToAdd != 45 {
		t.Fatalf("hosted_ga_tools_unique_to_add = %d, want 45", m.Counts.HostedGAToolsUniqueToAdd)
	}
	if m.Counts.HostedGAToolsExcluded != 1 {
		t.Fatalf("hosted_ga_tools_excluded = %d, want 1", m.Counts.HostedGAToolsExcluded)
	}

	wantByService := map[string]int{
		"auth":          1,
		"write_control": 3,
		"sheets":        7,
		"drive":         30,
		"docs":          4,
		"forms":         3,
		"gmail":         8,
		"calendar":      10,
		"people":        5,
		"slides":        3,
		"tasks":         6,
		"chat":          7,
		"meet":          2,
		"universal":     1,
	}
	for svc, want := range wantByService {
		if got := m.Counts.LegacyToolsByService[svc]; got != want {
			t.Errorf("service %q count = %d, want %d", svc, got, want)
		}
	}

	wantPrompts := []string{"find_anything", "prep_meeting_brief", "summarize_thread", "triage_inbox"}
	gotPrompts := make([]string, 0, len(m.LegacyPrompts))
	for _, p := range m.LegacyPrompts {
		gotPrompts = append(gotPrompts, p.Name)
	}
	if !slices.Equal(gotPrompts, wantPrompts) {
		t.Fatalf("legacy prompts = %v, want %v", gotPrompts, wantPrompts)
	}
}

func TestHostedBoundaryAndOverlapPolicy(t *testing.T) {
	m, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	// Never claim live hosted access in static manifest metadata.
	if m.HostedBoundary.VerificationStatus != "documented_only" {
		t.Fatalf("verification_status = %q, want %q", m.HostedBoundary.VerificationStatus, "documented_only")
	}
	if m.HostedBoundary.AccountBoundary != "user_level_workspace" {
		t.Fatalf("account_boundary = %q, want %q", m.HostedBoundary.AccountBoundary, "user_level_workspace")
	}

	if !m.OverlapPolicy.PreserveLegacyNames {
		t.Fatal("preserve_legacy_names must be true")
	}
	if m.OverlapPolicy.AllowDuplicateHostedAliases {
		t.Fatal("allow_duplicate_hosted_aliases must be false")
	}

	wantProvenance := []string{"backend", "upstream_tool", "endpoint_mode", "fallback_reason"}
	if !slices.Equal(m.RoutingPolicy.ProvenanceFields, wantProvenance) {
		t.Fatalf("provenance_fields = %v, want %v", m.RoutingPolicy.ProvenanceFields, wantProvenance)
	}

	// Ensure organization-level directory/admin capabilities are excluded.
	foundExcludedDir := false
	for _, ex := range m.HostedBoundary.ExcludedTools {
		if ex.Product == "people" && ex.UpstreamTool == "search_directory_people" {
			foundExcludedDir = true
		}
	}
	if !foundExcludedDir {
		t.Fatal("people:search_directory_people must be explicitly listed in excluded_tools")
	}

	for _, cap := range m.HostedBoundary.UniqueHostedOnlyCapabilities {
		if cap.UpstreamTool == "search_directory_people" || strings.Contains(cap.ProposedName, "directory") || strings.Contains(cap.ProposedName, "admin") || strings.Contains(cap.ProposedName, "vault") {
			t.Errorf("organization-level tool leaked into unique_hosted_only_capabilities: %+v", cap)
		}
	}

	for _, prod := range m.HostedBoundary.GAProducts {
		sum := prod.OverlappingToolCount + prod.HostedOnlyToolCount + prod.ExcludedToolCount
		if sum != prod.GAToolCount {
			t.Errorf("product %s accounting mismatch: %d+%d+%d != %d", prod.Product, prod.OverlappingToolCount, prod.HostedOnlyToolCount, prod.ExcludedToolCount, prod.GAToolCount)
		}
		if prod.Product == "people" && prod.V1SelfEndpoint != nil {
			t.Errorf("people product should not declare v1self_endpoint")
		}
		if prod.Product != "people" && (prod.V1SelfEndpoint == nil || *prod.V1SelfEndpoint == "") {
			t.Errorf("product %s should declare v1self_endpoint", prod.Product)
		}
	}
}

func TestLookupHelpersAndHardeningInvariants(t *testing.T) {
	m, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	upload, ok := m.ToolByName("google_drive_upload")
	if !ok {
		t.Fatal("google_drive_upload not found")
	}
	if !upload.StagedWrite.CallsStage || !upload.StagedWrite.HasRevalidate {
		t.Fatalf("google_drive_upload expected staged+revalidate, got %+v", upload.StagedWrite)
	}
	for _, inv := range []string{"private_snapshot", "sha256_checksum", "rfc3339_timestamps"} {
		if !slices.Contains(upload.StagedWrite.SafetyInvariants, inv) {
			t.Errorf("google_drive_upload missing safety invariant %q in %v", inv, upload.StagedWrite.SafetyInvariants)
		}
	}

	share, ok := m.ToolByName("google_drive_share")
	if !ok {
		t.Fatal("google_drive_share not found")
	}
	if !slices.Contains(share.StagedWrite.SafetyInvariants, "explicit_public_link_ack") {
		t.Errorf("google_drive_share missing explicit_public_link_ack invariant: %v", share.StagedWrite.SafetyInvariants)
	}

	commit, ok := m.ToolByName("google_write_commit")
	if !ok {
		t.Fatal("google_write_commit not found")
	}
	if !slices.Contains(commit.StagedWrite.SafetyInvariants, "cron_fail_closed") {
		t.Errorf("google_write_commit missing cron_fail_closed invariant: %v", commit.StagedWrite.SafetyInvariants)
	}

	if _, ok := m.PromptByName("triage_inbox"); !ok {
		t.Fatal("prompt triage_inbox not found")
	}
	if got := len(m.ToolsByService("drive")); got != 30 {
		t.Fatalf("drive tool count = %d, want 30", got)
	}
	if _, ok := m.HostedCapabilityByName("google_gmail_reply"); !ok {
		t.Fatal("hosted capability google_gmail_reply not found")
	}
}

func TestInputSchemaNormalizesPythonUnions(t *testing.T) {
	m, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	metadata, ok := m.ToolByName("google_sheets_metadata")
	if !ok {
		t.Fatal("metadata tool missing")
	}
	schema := InputSchema(metadata)
	ranges := schema["properties"].(map[string]any)["ranges"].(map[string]any)
	if ranges["type"] != "array" {
		t.Fatalf("ranges type = %#v", ranges["type"])
	}
	tasks, ok := m.ToolByName("google_tasks_list")
	if !ok {
		t.Fatal("tasks tool missing")
	}
	showCompleted := InputSchema(tasks)["properties"].(map[string]any)["show_completed"].(map[string]any)
	if showCompleted["type"] != "boolean" {
		t.Fatalf("show_completed type = %#v", showCompleted["type"])
	}
}

func TestManifestDeterminismAgainstPythonSource(t *testing.T) {
	raw := RawManifestJSON()
	if bytes.Contains(raw, []byte("\r\n")) {
		t.Fatal("embedded manifest.json must use LF line endings")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	serverPath := filepath.Join(repoRoot, "server.py")
	scriptPath := filepath.Join(repoRoot, "scripts", "google-workspace-manifest.py")
	if _, err := os.Stat(serverPath); err != nil {
		t.Skipf("server.py not present at %s: %v", serverPath, err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Skipf("generator script not present at %s: %v", scriptPath, err)
	}

	pythonBin := findPython()
	if pythonBin == "" {
		t.Skip("python3/python not available in PATH")
	}

	runOnce := func() []byte {
		cmd := exec.Command(pythonBin, scriptPath, "--server", serverPath, "--stdout")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("manifest generator failed: %v\n%s", err, string(out))
		}
		return bytes.ReplaceAll(out, []byte("\r\n"), []byte("\n"))
	}

	first := runOnce()
	second := runOnce()
	if !bytes.Equal(first, second) {
		t.Fatal("manifest generator output is not deterministic across two consecutive runs")
	}
	if !bytes.Equal(first, raw) {
		t.Fatal("embedded internal/registry/manifest.json does not match regenerated output from server.py")
	}
}

func findPython() string {
	for _, name := range []string{"python3", "python"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}
