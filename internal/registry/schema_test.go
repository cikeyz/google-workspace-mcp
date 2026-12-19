package registry

import "testing"

func TestInputSchemaPreservesLegacyParameters(t *testing.T) {
	schema := InputSchema(LegacyTool{Parameters: []ParameterSpec{{Name: "range_", Type: "str", Required: true}, {Name: "full", Type: "bool", Default: false}, {Name: "values", Type: "List[str]"}}})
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
