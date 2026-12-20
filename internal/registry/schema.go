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
			"description": parameterDescriptionForTool(tool.Name, parameter),
		}
		if jsonType(parameter.Type) == "array" {
			if itemType, ok := arrayItemTypeKnown(parameter.Type); ok {
				properties[parameter.Name].(map[string]any)["items"] = map[string]any{"type": itemType}
			}
		}
		if parameter.Default != nil {
			properties[parameter.Name].(map[string]any)["default"] = parameter.Default
		}
		if parameter.Required {
			required = append(required, parameter.Name)
		}
	}
	if tool.Mutability == "write" || tool.StagedWrite.CallsStage {
		properties["idempotency_key"] = map[string]any{
			"type":        "string",
			"description": "Optional caller-supplied key for safe mutation retries. Reusing a key for the same caller returns a duplicate error instead of staging a second mutation.",
			"minLength":   1,
			"maxLength":   200,
		}
	}
	// Tool inputs are closed at the top level. This lets MCP clients catch
	// misspelled arguments before a request reaches a hosted connector or the
	// local REST fallback. Hosted schema discovery can still add known optional
	// properties in mcpserver.mergeDiscoveredSchema.
	schema := map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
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
	switch {
	case strings.HasSuffix(parameter.Name, "_id") || parameter.Name == "resource_name":
		return label + " resource identifier."
	case strings.Contains(parameter.Name, "path"):
		return label + " local filesystem path."
	case parameter.Name == "page_token":
		return "Page cursor returned by the previous result."
	case parameter.Name == "max_results" || parameter.Name == "max_chars" || parameter.Name == "max_body_chars":
		return label + " result limit."
	case parameter.Name == "query" || parameter.Name == "q":
		return "Search query or filter expression."
	case parameter.Name == "values":
		return "Rows or values to write."
	case parameter.Name == "requests":
		return "Ordered API batch requests to apply."
	case strings.HasSuffix(parameter.Name, "_acknowledged"):
		return "Explicit acknowledgement for this potentially destructive operation."
	}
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

func parameterDescriptionForTool(toolName string, parameter ParameterSpec) string {
	switch {
	case toolName == "google_drive_create_file" && parameter.Name == "content":
		return "UTF-8 text content for the new Drive file. Use with mime_type, and omit source."
	case toolName == "google_drive_create_file" && parameter.Name == "mime_type":
		return "MIME type for content, required when content is supplied, for example text/plain."
	case (toolName == "google_drive_upload" || toolName == "google_drive_replace_content") && parameter.Name == "source":
		return "Local filesystem path to the file. The daemon reads this path only when the staged mutation is committed."
	case toolName == "google_drive_search" && parameter.Name == "query":
		return "Google Drive v3 query expression, for example name contains 'report' and trashed = false."
	case toolName == "google_drive_search" && parameter.Name == "max_results":
		return "Maximum files per page. Page size 1 uses the local REST path for reliable cursor pagination."
	default:
		return parameterDescription(parameter)
	}
}

func arrayItemType(typeName string) string {
	itemType, ok := arrayItemTypeKnown(typeName)
	if !ok {
		return "object"
	}
	return itemType
}

func arrayItemTypeKnown(typeName string) (string, bool) {
	name := strings.TrimSpace(typeName)
	if start := strings.IndexByte(name, '['); start >= 0 && strings.HasSuffix(name, "]") {
		inner := name[start+1 : len(name)-1]
		if inner != "" {
			itemType, known := knownJSONType(inner)
			if known {
				return itemType, true
			}
		}
	}
	return "", false
}

func jsonType(typeName string) string {
	typ, _ := knownJSONType(typeName)
	return typ
}

// knownJSONType maps the type names used by the manifest. The bool is false
// for an unrecognized type, which lets array schemas omit an items claim when
// the element type is unavailable instead of silently treating it as object.
func knownJSONType(typeName string) (string, bool) {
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
				return knownJSONType(part)
			}
		}
	}
	if strings.HasPrefix(name, "Optional[") && strings.HasSuffix(name, "]") {
		return knownJSONType(name[len("Optional[") : len(name)-1])
	}
	if index := strings.IndexByte(name, '['); index >= 0 {
		name = name[:index]
	}
	switch name {
	case "str", "string":
		return "string", true
	case "int", "integer":
		return "integer", true
	case "float", "number":
		return "number", true
	case "bool", "boolean":
		return "boolean", true
	case "list", "List", "tuple", "Sequence":
		return "array", true
	case "dict", "Dict", "Mapping":
		return "object", true
	default:
		return "object", false
	}
}
