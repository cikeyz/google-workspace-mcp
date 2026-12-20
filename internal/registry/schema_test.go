package registry

import "testing"

func TestInputSchemaPreservesLegacyParameters(t *testing.T) {
	schema := InputSchema(LegacyTool{Parameters: []ParameterSpec{{Name: "range_", Type: "str", Required: true}, {Name: "full", Type: "bool", Default: false}, {Name: "values", Type: "List[str]"}}})
	if got := schema["$schema"]; got != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("schema dialect = %#v", got)
	}
	if got := schema["additionalProperties"]; got != false {
		t.Fatalf("additionalProperties = %#v", got)
	}
	properties := schema["properties"].(map[string]any)
	if properties["range_"] == nil || properties["full"] == nil {
		t.Fatalf("properties = %#v", properties)
	}
	if got := properties["range_"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("range_ type = %#v", got)
	}
	if got := properties["range_"].(map[string]any)["description"]; got != "Range string value." {
		t.Fatalf("range_ description = %#v", got)
	}
	if got := properties["full"].(map[string]any)["default"]; got != false {
		t.Fatalf("full default = %#v", got)
	}
	values := properties["values"].(map[string]any)
	if got := values["items"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("values item type = %#v", got)
	}
}

func TestInputSchemaOmitsUnknownArrayItems(t *testing.T) {
	schema := InputSchema(LegacyTool{Parameters: []ParameterSpec{
		{Name: "untyped", Type: "list"},
		{Name: "unknown", Type: "List[CustomValue]"},
		{Name: "known", Type: "List[str]"},
	}})
	properties := schema["properties"].(map[string]any)
	for _, name := range []string{"untyped", "unknown"} {
		property := properties[name].(map[string]any)
		if _, ok := property["items"]; ok {
			t.Fatalf("%s schema unexpectedly claims unknown items: %#v", name, property)
		}
	}
	known := properties["known"].(map[string]any)
	if got := known["items"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("known item type = %#v", got)
	}
}

func TestInputSchemaAdvertisesMutationIdempotencyKey(t *testing.T) {
	schema := InputSchema(LegacyTool{Mutability: "write", Parameters: []ParameterSpec{{Name: "name", Type: "str"}}})
	properties := schema["properties"].(map[string]any)
	key, ok := properties["idempotency_key"].(map[string]any)
	if !ok || key["type"] != "string" || key["maxLength"] != 200 {
		t.Fatalf("idempotency_key schema = %#v", properties["idempotency_key"])
	}
}

func TestInputSchemaAddsToolSpecificDriveDescriptions(t *testing.T) {
	schema := InputSchema(LegacyTool{Name: "google_drive_upload", Mutability: "write", Parameters: []ParameterSpec{{Name: "source", Type: "str"}}})
	properties := schema["properties"].(map[string]any)
	description := properties["source"].(map[string]any)["description"]
	if description != "Local filesystem path to the file. The daemon reads this path only when the staged mutation is committed." {
		t.Fatalf("source description = %#v", description)
	}
}
