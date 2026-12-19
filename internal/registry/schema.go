package registry

import "strings"

// InputSchema converts the deterministic manifest parameter list into the
// draft JSON schema consumed by the MCP SDK. It deliberately keeps the source
// names, including the legacy range_ spelling retained for compatibility.
func InputSchema(tool LegacyTool) map[string]any {
	properties := make(map[string]any, len(tool.Parameters))
	required := make([]string, 0, len(tool.Parameters))
	for _, parameter := range tool.Parameters {
		properties[parameter.Name] = map[string]any{
			"type":        jsonType(parameter.Type),
			"description": parameterDescription(parameter),
		}
		if parameter.Default != nil {
			properties[parameter.Name].(map[string]any)["default"] = parameter.Default
		}
		if parameter.Required {
			required = append(required, parameter.Name)
		}
	}
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func parameterDescription(parameter ParameterSpec) string {
	name := strings.ReplaceAll(parameter.Name, "_", " ")
	name = strings.TrimSpace(name)
	if name == "" {
		name = "parameter"
	}
	label := strings.ToUpper(name[:1]) + name[1:]
	switch jsonType(parameter.Type) {
	case "string":
		return label + " string value."
	case "integer":
		return label + " whole-number value."
	case "number":
		return label + " numeric value."
	case "boolean":
		return label + " flag."
	case "array":
		return label + " list of values."
	case "object":
		return label + " structured value."
	default:
		return label + " value."
	}
}

func jsonType(typeName string) string {
	name := strings.TrimSpace(typeName)
	for _, prefix := range []string{"typing.", "builtins."} {
		if len(name) >= len(prefix) && name[:len(prefix)] == prefix {
			name = name[len(prefix):]
		}
	}
	if strings.Contains(name, "|") {
		for _, part := range strings.Split(name, "|") {
			part = strings.TrimSpace(part)
			if part != "None" && part != "NoneType" {
				return jsonType(part)
			}
		}
	}
	if strings.HasPrefix(name, "Optional[") && strings.HasSuffix(name, "]") {
		return jsonType(name[len("Optional[") : len(name)-1])
	}
	if index := strings.IndexByte(name, '['); index >= 0 {
		name = name[:index]
	}
	switch name {
	case "str", "string":
		return "string"
	case "int", "integer":
		return "integer"
	case "float", "number":
		return "number"
	case "bool", "boolean":
		return "boolean"
	case "list", "List", "tuple", "Sequence":
		return "array"
	case "dict", "Dict", "Mapping":
		return "object"
	default:
		return "object"
	}
}
