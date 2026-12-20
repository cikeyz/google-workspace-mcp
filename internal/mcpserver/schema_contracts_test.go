package mcpserver

import (
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
)

func TestMergeDiscoveredSchemaDoesNotAddHostedAliases(t *testing.T) {
	static := registry.InputSchema(registry.LegacyTool{Parameters: []registry.ParameterSpec{{Name: "range_", Type: "str"}}})
	merged := mergeDiscoveredSchema(static, map[string]any{
		"type": "object",
		"properties": map[string]any{
			"range": map[string]any{"type": "string"},
		},
	})
	properties := merged["properties"].(map[string]any)
	if _, ok := properties["range"]; ok {
		t.Fatalf("hosted alias leaked into canonical schema: %#v", properties)
	}
	if _, ok := properties["range_"]; !ok {
		t.Fatalf("canonical legacy argument missing: %#v", properties)
	}
	if merged["additionalProperties"] != false {
		t.Fatalf("canonical schema opened by discovery: %#v", merged)
	}
}

func TestHostedDiscoverySchemaIsClosed(t *testing.T) {
	schema := ensureObjectInputSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": true,
		"properties": map[string]any{
			"subject": map[string]any{"type": "string"},
		},
	})
	if schema["additionalProperties"] != false {
		t.Fatalf("hosted schema allows unknown fields: %#v", schema)
	}
}

func TestDriveSchemasExposeCanonicalFieldsAndNormalizeAliases(t *testing.T) {
	manifest, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"google_drive_create_file":     {"content", "text_content"},
		"google_drive_upload":          {"source", "local_path"},
		"google_drive_replace_content": {"source", "local_path"},
	} {
		canonical, legacy := pair[0], pair[1]
		descriptor, ok := manifest.ToolByName(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		properties := registry.InputSchema(descriptor)["properties"].(map[string]any)
		if _, ok := properties[canonical]; !ok {
			t.Fatalf("%s does not advertise canonical %s: %#v", name, canonical, properties)
		}
		if _, ok := properties[legacy]; ok {
			t.Fatalf("%s advertises deprecated %s: %#v", name, legacy, properties)
		}
		normalized, err := normalizeCompatibilityArguments(descriptor, map[string]any{legacy: "fixture"})
		if err != nil {
			t.Fatalf("normalize %s: %v", name, err)
		}
		if normalized[canonical] != "fixture" {
			t.Fatalf("normalized %s = %#v", name, normalized)
		}
		if _, ok := normalized[legacy]; ok {
			t.Fatalf("legacy field survived normalization: %#v", normalized)
		}
	}
}
