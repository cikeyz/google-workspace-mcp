package registry

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

//go:embed manifest.json
var rawManifestJSON []byte

// Manifest captures the Go tool inventory, hosted GA boundary, overlap policy,
// and backend routing metadata for the Google Workspace runtime.
type Manifest struct {
	SchemaVersion  string         `json:"schema_version"`
	Source         SourceMeta     `json:"source"`
	Counts         Counts         `json:"counts"`
	OverlapPolicy  OverlapPolicy  `json:"overlap_policy"`
	RoutingPolicy  RoutingPolicy  `json:"routing_policy"`
	HostedBoundary HostedBoundary `json:"hosted_boundary"`
	LegacyTools    []LegacyTool   `json:"legacy_tools"`
	LegacyPrompts  []LegacyPrompt `json:"legacy_prompts"`
}

// SourceMeta identifies the runtime inventory used to build the manifest.
type SourceMeta struct {
	ServerName     string `json:"server_name"`
	ReleaseVersion string `json:"release_version"`
	RuntimeVersion string `json:"runtime_version"`
	SourceFile     string `json:"source_file"`
	Generator      string `json:"generator"`
}

// Counts records deterministic summary totals across legacy and hosted surfaces.
type Counts struct {
	LegacyTools                      int            `json:"legacy_tools"`
	LegacyPrompts                    int            `json:"legacy_prompts"`
	LegacyStagedWrites               int            `json:"legacy_staged_writes"`
	LegacyStagedWritesWithRevalidate int            `json:"legacy_staged_writes_with_revalidate"`
	LegacyToolsWithHostedOverlap     int            `json:"legacy_tools_with_hosted_overlap"`
	LegacyToolsByService             map[string]int `json:"legacy_tools_by_service"`
	HostedGAProducts                 int            `json:"hosted_ga_products"`
	HostedGAToolsTotal               int            `json:"hosted_ga_tools_total"`
	HostedGAToolsInScope             int            `json:"hosted_ga_tools_in_scope"`
	HostedGAToolsOverlapping         int            `json:"hosted_ga_tools_overlapping"`
	HostedGAToolsUniqueToAdd         int            `json:"hosted_ga_tools_unique_to_add"`
	HostedGAToolsExcluded            int            `json:"hosted_ga_tools_excluded"`
}

// OverlapPolicy documents canonical tool naming and alias prevention rules.
type OverlapPolicy struct {
	PreserveLegacyNames         bool   `json:"preserve_legacy_names"`
	AllowDuplicateHostedAliases bool   `json:"allow_duplicate_hosted_aliases"`
	NewCapabilityNamingPattern  string `json:"new_capability_naming_pattern"`
	PartialOverlapRule          string `json:"partial_overlap_rule"`
	NewToolRule                 string `json:"new_tool_rule"`
}

// RoutingPolicy documents backend preference, fallback boundaries, and provenance fields.
type RoutingPolicy struct {
	PreferredBackendDefault   string   `json:"preferred_backend_default"`
	LocalRestRole             string   `json:"local_rest_role"`
	ReadAutoFallbackAllowedOn []string `json:"read_auto_fallback_allowed_on"`
	AutoFallbackForbiddenOn   []string `json:"auto_fallback_forbidden_on"`
	QuotaRestFallback         string   `json:"quota_rest_fallback"`
	WriteFailoverPolicy       string   `json:"write_failover_policy"`
	ProvenanceFields          []string `json:"provenance_fields"`
}

// HostedBoundary describes the documented GA Google Workspace MCP scope and exclusions.
type HostedBoundary struct {
	VerificationStatus           string                   `json:"verification_status"`
	VerificationNote             string                   `json:"verification_note"`
	DocumentationSources         []string                 `json:"documentation_sources"`
	AccountBoundary              string                   `json:"account_boundary"`
	ExcludedSurfaces             []string                 `json:"excluded_surfaces"`
	GAProducts                   []HostedProduct          `json:"ga_products"`
	ExcludedTools                []ExcludedHostedTool     `json:"excluded_tools"`
	NonGAPreviewServers          []NonGAPreviewServer     `json:"non_ga_preview_servers"`
	UniqueHostedOnlyCapabilities []UniqueHostedCapability `json:"unique_hosted_only_capabilities"`
}

// HostedProduct summarizes one GA Google Workspace MCP server.
type HostedProduct struct {
	Product              string  `json:"product"`
	BaseURL              string  `json:"base_url"`
	V1Endpoint           string  `json:"v1_endpoint"`
	V1SelfEndpoint       *string `json:"v1self_endpoint"`
	SupportsElicitation  bool    `json:"supports_elicitation"`
	GAToolCount          int     `json:"ga_tool_count"`
	InScopeToolCount     int     `json:"in_scope_tool_count"`
	OverlappingToolCount int     `json:"overlapping_tool_count"`
	HostedOnlyToolCount  int     `json:"hosted_only_tool_count"`
	ExcludedToolCount    int     `json:"excluded_tool_count"`
}

// ExcludedHostedTool records a GA hosted tool excluded by the account boundary.
type ExcludedHostedTool struct {
	Product      string   `json:"product"`
	UpstreamTool string   `json:"upstream_tool"`
	Mutability   string   `json:"mutability"`
	Endpoints    []string `json:"endpoints"`
	Reason       string   `json:"reason"`
	Note         string   `json:"note"`
}

// NonGAPreviewServer records hosted preview servers intentionally kept outside the GA boundary.
type NonGAPreviewServer struct {
	Product              string `json:"product"`
	V1Endpoint           string `json:"v1_endpoint"`
	Status               string `json:"status"`
	IncludedInGABoundary bool   `json:"included_in_ga_boundary"`
	Note                 string `json:"note"`
}

// UniqueHostedCapability describes a documented GA hosted-only tool planned for later addition.
type UniqueHostedCapability struct {
	ProposedName       string   `json:"proposed_name"`
	Product            string   `json:"product"`
	UpstreamTool       string   `json:"upstream_tool"`
	Mutability         string   `json:"mutability"`
	Endpoints          []string `json:"endpoints"`
	RequiresV1Endpoint bool     `json:"requires_v1_endpoint"`
	PreferredBackend   string   `json:"preferred_backend"`
	StagePolicy        string   `json:"stage_policy"`
	Notes              string   `json:"notes"`
}

// LegacyTool describes one tool preserved from the original public surface.
type LegacyTool struct {
	Name              string          `json:"name"`
	Title             string          `json:"title"`
	Service           string          `json:"service"`
	SourceLine        int             `json:"source_line"`
	Summary           string          `json:"summary"`
	Mutability        string          `json:"mutability"`
	Annotations       ToolAnnotations `json:"annotations"`
	StagedWrite       StagedWriteInfo `json:"staged_write"`
	LocalRestServices []string        `json:"local_rest_services"`
	ReturnType        string          `json:"return_type"`
	Parameters        []ParameterSpec `json:"parameters"`
	Routing           ToolRouting     `json:"routing"`
}

// ToolAnnotations mirrors MCP ToolAnnotations from the original public surface.
type ToolAnnotations struct {
	ReadOnly    bool `json:"read_only"`
	Destructive bool `json:"destructive"`
	Idempotent  bool `json:"idempotent"`
	OpenWorld   bool `json:"open_world"`
}

// StagedWriteInfo captures AST-inferred staging and safety behavior.
type StagedWriteInfo struct {
	Mode             string   `json:"mode"`
	CallsStage       bool     `json:"calls_stage"`
	HasRevalidate    bool     `json:"has_revalidate"`
	SafetyInvariants []string `json:"safety_invariants"`
}

// ParameterSpec describes a tool or prompt parameter from the compatibility manifest.
type ParameterSpec struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Default  any    `json:"default,omitempty"`
}

// ToolRouting captures canonical backend routing and hosted overlap metadata.
type ToolRouting struct {
	PreferredBackend  string             `json:"preferred_backend"`
	FallbackBackend   *string            `json:"fallback_backend"`
	FallbackPolicy    string             `json:"fallback_policy"`
	OverlapStatus     string             `json:"overlap_status"`
	HostedEquivalents []HostedEquivalent `json:"hosted_equivalents"`
	Notes             string             `json:"notes"`
}

// HostedEquivalent links a legacy tool to one overlapping GA hosted tool.
type HostedEquivalent struct {
	Product   string   `json:"product"`
	Tool      string   `json:"tool"`
	Endpoints []string `json:"endpoints"`
}

// LegacyPrompt describes one prompt preserved from the original public surface.
type LegacyPrompt struct {
	Name       string          `json:"name"`
	SourceLine int             `json:"source_line"`
	Summary    string          `json:"summary"`
	ReturnType string          `json:"return_type"`
	Parameters []ParameterSpec `json:"parameters"`
}

// RawManifestJSON returns a copy of the embedded deterministic manifest bytes.
func RawManifestJSON() []byte {
	out := make([]byte, len(rawManifestJSON))
	copy(out, rawManifestJSON)
	return out
}

var (
	cachedManifestOnce sync.Once
	cachedManifest     *Manifest
	cachedManifestErr  error
)

// Load returns the validated embedded compatibility manifest, parsed once.
func Load() (*Manifest, error) {
	cachedManifestOnce.Do(func() {
		cachedManifest, cachedManifestErr = Parse(rawManifestJSON)
	})
	return cachedManifest, cachedManifestErr
}

// Parse unmarshals and validates manifest JSON bytes.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse registry manifest: %w", err)
	}
	if err := Validate(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks internal consistency of counts, names, routing, and boundaries.
func Validate(m *Manifest) error {
	if m == nil {
		return errors.New("manifest is nil")
	}
	if m.SchemaVersion == "" {
		return errors.New("manifest schema_version is empty")
	}
	if len(m.LegacyTools) != m.Counts.LegacyTools {
		return fmt.Errorf("legacy_tools count mismatch: len=%d counts=%d", len(m.LegacyTools), m.Counts.LegacyTools)
	}
	if len(m.LegacyPrompts) != m.Counts.LegacyPrompts {
		return fmt.Errorf("legacy_prompts count mismatch: len=%d counts=%d", len(m.LegacyPrompts), m.Counts.LegacyPrompts)
	}
	if len(m.HostedBoundary.GAProducts) != m.Counts.HostedGAProducts {
		return fmt.Errorf("hosted_ga_products count mismatch: len=%d counts=%d", len(m.HostedBoundary.GAProducts), m.Counts.HostedGAProducts)
	}
	if len(m.HostedBoundary.UniqueHostedOnlyCapabilities) != m.Counts.HostedGAToolsUniqueToAdd {
		return fmt.Errorf("unique_hosted_only_capabilities count mismatch: len=%d counts=%d", len(m.HostedBoundary.UniqueHostedOnlyCapabilities), m.Counts.HostedGAToolsUniqueToAdd)
	}
	if len(m.HostedBoundary.ExcludedTools) != m.Counts.HostedGAToolsExcluded {
		return fmt.Errorf("excluded_tools count mismatch: len=%d counts=%d", len(m.HostedBoundary.ExcludedTools), m.Counts.HostedGAToolsExcluded)
	}

	toolNames := make(map[string]struct{}, len(m.LegacyTools))
	serviceCounts := make(map[string]int)
	stagedCount := 0
	revalidateCount := 0
	overlapLegacyCount := 0
	hostedOverlapSeen := make(map[string]struct{})

	validBackends := []string{"hosted_mcp", "local_rest", "local_control"}
	validMutability := []string{"read", "write", "local_write", "control"}

	for _, t := range m.LegacyTools {
		if t.Name == "" || t.Service == "" {
			return fmt.Errorf("invalid legacy tool entry: %+v", t)
		}
		if _, dup := toolNames[t.Name]; dup {
			return fmt.Errorf("duplicate legacy tool name: %s", t.Name)
		}
		toolNames[t.Name] = struct{}{}
		serviceCounts[t.Service]++

		if !slices.Contains(validMutability, t.Mutability) {
			return fmt.Errorf("tool %s has invalid mutability %q", t.Name, t.Mutability)
		}
		if !slices.Contains(validBackends, t.Routing.PreferredBackend) {
			return fmt.Errorf("tool %s has invalid preferred_backend %q", t.Name, t.Routing.PreferredBackend)
		}
		if t.Routing.FallbackPolicy == "" {
			return fmt.Errorf("tool %s missing fallback_policy", t.Name)
		}
		if t.StagedWrite.CallsStage {
			stagedCount++
			if !strings.Contains(t.Routing.FallbackPolicy, "no_auto_write_failover") {
				return fmt.Errorf("staged write tool %s must forbid auto write failover", t.Name)
			}
		}
		if t.StagedWrite.HasRevalidate {
			revalidateCount++
		}
		if t.Routing.OverlapStatus != "local_only" {
			overlapLegacyCount++
			if len(t.Routing.HostedEquivalents) == 0 {
				return fmt.Errorf("overlapping tool %s has no hosted_equivalents", t.Name)
			}
			for _, eq := range t.Routing.HostedEquivalents {
				key := eq.Product + ":" + eq.Tool
				if _, dup := hostedOverlapSeen[key]; dup {
					return fmt.Errorf("duplicate hosted equivalent mapping: %s", key)
				}
				hostedOverlapSeen[key] = struct{}{}
			}
		}
	}

	if stagedCount != m.Counts.LegacyStagedWrites {
		return fmt.Errorf("staged write count mismatch: got=%d counts=%d", stagedCount, m.Counts.LegacyStagedWrites)
	}
	if revalidateCount != m.Counts.LegacyStagedWritesWithRevalidate {
		return fmt.Errorf("revalidate count mismatch: got=%d counts=%d", revalidateCount, m.Counts.LegacyStagedWritesWithRevalidate)
	}
	if overlapLegacyCount != m.Counts.LegacyToolsWithHostedOverlap {
		return fmt.Errorf("overlapping legacy count mismatch: got=%d counts=%d", overlapLegacyCount, m.Counts.LegacyToolsWithHostedOverlap)
	}
	if len(hostedOverlapSeen) != m.Counts.HostedGAToolsOverlapping {
		return fmt.Errorf("hosted overlapping tool count mismatch: got=%d counts=%d", len(hostedOverlapSeen), m.Counts.HostedGAToolsOverlapping)
	}

	for svc, want := range m.Counts.LegacyToolsByService {
		if got := serviceCounts[svc]; got != want {
			return fmt.Errorf("service %s count mismatch: got=%d counts=%d", svc, got, want)
		}
	}

	promptNames := make(map[string]struct{}, len(m.LegacyPrompts))
	for _, p := range m.LegacyPrompts {
		if p.Name == "" {
			return errors.New("prompt entry has empty name")
		}
		if _, dup := promptNames[p.Name]; dup {
			return fmt.Errorf("duplicate prompt name: %s", p.Name)
		}
		promptNames[p.Name] = struct{}{}
	}

	uniqueProposed := make(map[string]struct{}, len(m.HostedBoundary.UniqueHostedOnlyCapabilities))
	for _, cap := range m.HostedBoundary.UniqueHostedOnlyCapabilities {
		if !strings.HasPrefix(cap.ProposedName, "google_") {
			return fmt.Errorf("unique hosted capability %q must start with google_", cap.ProposedName)
		}
		if _, collides := toolNames[cap.ProposedName]; collides {
			return fmt.Errorf("unique hosted capability %q collides with legacy tool", cap.ProposedName)
		}
		if _, dup := uniqueProposed[cap.ProposedName]; dup {
			return fmt.Errorf("duplicate unique hosted capability %q", cap.ProposedName)
		}
		uniqueProposed[cap.ProposedName] = struct{}{}
		key := cap.Product + ":" + cap.UpstreamTool
		if _, dup := hostedOverlapSeen[key]; dup {
			return fmt.Errorf("hosted tool %s listed as both overlapping and unique", key)
		}
	}

	return nil
}

// ToolByName looks up a legacy tool by exact canonical name.
func (m *Manifest) ToolByName(name string) (LegacyTool, bool) {
	for _, t := range m.LegacyTools {
		if t.Name == name {
			return t, true
		}
	}
	return LegacyTool{}, false
}

// PromptByName looks up a legacy prompt by exact name.
func (m *Manifest) PromptByName(name string) (LegacyPrompt, bool) {
	for _, p := range m.LegacyPrompts {
		if p.Name == name {
			return p, true
		}
	}
	return LegacyPrompt{}, false
}

// ToolsByService returns all legacy tools belonging to a service group.
func (m *Manifest) ToolsByService(service string) []LegacyTool {
	var out []LegacyTool
	for _, t := range m.LegacyTools {
		if t.Service == service {
			out = append(out, t)
		}
	}
	return out
}

// HostedCapabilityByName looks up a planned hosted-only capability by proposed canonical name.
func (m *Manifest) HostedCapabilityByName(proposedName string) (UniqueHostedCapability, bool) {
	for _, cap := range m.HostedBoundary.UniqueHostedOnlyCapabilities {
		if cap.ProposedName == proposedName {
			return cap, true
		}
	}
	return UniqueHostedCapability{}, false
}
