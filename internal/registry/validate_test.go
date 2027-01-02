package registry

import (
	"strings"
	"testing"
)

func TestValidateInputEnforcesRequiredTypesAndUnknownFields(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"file_id":   map[string]any{"type": "string", "minLength": float64(1)},
			"page_size": map[string]any{"type": "integer", "minimum": float64(1), "maximum": float64(100)},
		},
		"required": []string{"file_id"},
	}
	if err := ValidateInput(schema, map[string]any{"file_id": "file-1", "page_size": float64(20)}); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	for name, input := range map[string]map[string]any{
		"missing required": {"page_size": float64(20)},
		"wrong type":       {"file_id": float64(1)},
		"unknown field":    {"file_id": "file-1", "extra": true},
		"out of range":     {"file_id": "file-1", "page_size": float64(101)},
	} {
		if err := ValidateInput(schema, input); err == nil {
			t.Fatalf("%s input unexpectedly accepted", name)
		}
	}
}

func TestValidateInputChecksNestedArrayItems(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"values": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
		"additionalProperties": false,
	}
	if err := ValidateInput(schema, map[string]any{"values": []any{"a", "b"}}); err != nil {
		t.Fatalf("valid array rejected: %v", err)
	}
	if err := ValidateInput(schema, map[string]any{"values": []any{"a", float64(2)}}); err == nil {
		t.Fatal("invalid array item accepted")
	}
}

func TestValidateInputAcceptsNativeIntegerValues(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"count": map[string]any{"type": "integer", "minimum": 1},
		},
		"additionalProperties": false,
	}
	if err := ValidateInput(schema, map[string]any{"count": 3}); err != nil {
		t.Fatalf("native integer rejected: %v", err)
	}
	if err := ValidateInput(schema, map[string]any{"count": 3.5}); err == nil {
		t.Fatal("fractional number accepted as integer")
	}
}

func TestValidateInputForToolRejectsKnownCompatibilityAliases(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := manifest.ToolByName("google_sheets_read")
	if !ok {
		t.Fatal("google_sheets_read missing from manifest")
	}
	schema := InputSchema(tool)
	if canonical, deprecated := DeprecatedArgument(tool, "range"); !deprecated || canonical != "range_" {
		t.Fatalf("range alias = %q, deprecated=%v", canonical, deprecated)
	}
	err = ValidateInputForTool(tool, schema, map[string]any{"spreadsheet_id": "sheet", "range": "A1"})
	if err == nil || !strings.Contains(err.Error(), "deprecated field") || !strings.Contains(err.Error(), "range_") {
		t.Fatalf("alias error = %v", err)
	}
	if err := ValidateInputForTool(tool, schema, map[string]any{"spreadsheet_id": "sheet", "range_": "A1"}); err != nil {
		t.Fatalf("canonical argument rejected: %v", err)
	}
}

func TestValidateOutputChecksJSONRepresentation(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}, "required": []string{"ok"}, "additionalProperties": false}
	if err := ValidateOutput(schema, map[string]any{"ok": true}); err != nil {
		t.Fatalf("valid output rejected: %v", err)
	}
	if err := ValidateOutput(schema, map[string]any{"ok": "yes"}); err == nil {
		t.Fatal("invalid output accepted")
	}
}

func TestValidateInputEnumRejectsTypeConfusion(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"level": map[string]any{"enum": []any{1, 2, 3}},
			"flag":  map[string]any{"enum": []any{true}},
		},
	}
	if err := ValidateInput(schema, map[string]any{"level": 2, "flag": true}); err != nil {
		t.Fatalf("valid enum rejected: %v", err)
	}
	if err := ValidateInput(schema, map[string]any{"level": "2"}); err == nil {
		t.Fatal("string '2' bypassed integer enum")
	}
	if err := ValidateInput(schema, map[string]any{"flag": "true"}); err == nil {
		t.Fatal("string 'true' bypassed boolean enum")
	}
}
