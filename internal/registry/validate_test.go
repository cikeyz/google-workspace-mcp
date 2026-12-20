package registry

import "testing"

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
