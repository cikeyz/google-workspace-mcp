package registry

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
)

// ValidateInput validates a decoded JSON object against an MCP tool schema.
// It intentionally implements the JSON Schema keywords used by the checked-in
// registry and discovered hosted schemas, and fails closed for malformed
// object schemas.
func ValidateInput(schema map[string]any, value map[string]any) error {
	if schema == nil {
		return fmt.Errorf("input schema is unavailable")
	}
	return validateSchema(schema, value, "arguments")
}

// ValidateInputForTool validates the canonical argument object and reports a
// stable diagnostic when a caller sends a known compatibility alias. Aliases
// are intentionally recognized only for the named manifest tool. The
// advertised schema remains closed over the canonical argument names.
func ValidateInputForTool(tool LegacyTool, schema map[string]any, value map[string]any) error {
	if schema == nil {
		return fmt.Errorf("input schema is unavailable")
	}
	if properties, ok := schema["properties"].(map[string]any); ok {
		for name := range value {
			if _, known := properties[name]; known {
				continue
			}
			if canonical, deprecated := DeprecatedArgument(tool, name); deprecated {
				return fmt.Errorf("arguments.%s: deprecated field; use %q", name, canonical)
			}
		}
	}
	return ValidateInput(schema, value)
}

// ValidateOutput validates a JSON-compatible tool result against its
// advertised output schema. The value is round-tripped through JSON so custom
// marshalers and concrete Go collection types are checked using the same
// representation that MCP clients receive.
func ValidateOutput(schema map[string]any, value any) error {
	if schema == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal output: %w", err)
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("decode output: %w", err)
	}
	return validateSchema(schema, decoded, "output")
}

// DeprecatedArgument returns the canonical manifest argument for an
// unambiguous hosted or legacy spelling. It does not normalize the input. The
// caller must reject the alias and perform normalization only at the backend
// compatibility boundary.
func DeprecatedArgument(tool LegacyTool, field string) (string, bool) {
	field = strings.TrimSpace(field)
	if field == "" {
		return "", false
	}
	for _, parameter := range tool.Parameters {
		canonical := parameter.Name
		if field == canonical {
			return "", false
		}
		if field == camelCaseArgument(canonical) {
			return canonical, true
		}
		if strings.HasSuffix(canonical, "_") && field == strings.TrimSuffix(canonical, "_") {
			return canonical, true
		}
		if canonical == "max_results" && (field == "page_size" || field == "pageSize" || field == "maxResults") {
			return canonical, true
		}
		if canonical == "q" && field == "query" {
			return canonical, true
		}
		if canonical == "query" && field == "q" {
			return canonical, true
		}
	}
	return "", false
}

func camelCaseArgument(name string) string {
	parts := strings.Split(strings.TrimSuffix(name, "_"), "_")
	if len(parts) == 0 {
		return name
	}
	result := parts[0]
	for _, part := range parts[1:] {
		if part == "" {
			continue
		}
		result += strings.ToUpper(part[:1]) + part[1:]
	}
	return result
}

func validateSchema(schema map[string]any, value any, path string) error {
	if schema == nil {
		return fmt.Errorf("%s: schema is unavailable", path)
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		var failures []string
		for _, candidate := range oneOf {
			candidateSchema, ok := candidate.(map[string]any)
			if !ok {
				continue
			}
			if err := validateSchema(candidateSchema, value, path); err == nil {
				return nil
			} else {
				failures = append(failures, err.Error())
			}
		}
		return fmt.Errorf("%s: value does not match any allowed schema", path)
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		for _, candidate := range anyOf {
			candidateSchema, ok := candidate.(map[string]any)
			if ok && validateSchema(candidateSchema, value, path) == nil {
				return nil
			}
		}
		return fmt.Errorf("%s: value does not match any allowed schema", path)
	}
	if enum := schemaValues(schema["enum"]); len(enum) > 0 {
		matched := false
		for _, allowed := range enum {
			if jsonEqual(allowed, value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value is not one of the allowed values", path)
		}
	}
	if typeNames := schemaValues(schema["type"]); len(typeNames) > 0 {
		matched := false
		for _, typeName := range typeNames {
			if name, ok := typeName.(string); ok && matchesType(name, value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: expected %v", path, typeNames)
		}
	}
	switch typed := value.(type) {
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		for _, name := range requiredNames(schema["required"]) {
			if _, present := typed[name]; !present || typed[name] == nil {
				return fmt.Errorf("%s.%s: required value is missing", path, name)
			}
		}
		additionalAllowed := true
		additionalSchema, hasAdditionalSchema := map[string]any(nil), false
		if flag, exists := schema["additionalProperties"]; exists {
			if allowed, ok := flag.(bool); ok {
				additionalAllowed = allowed
			} else if candidate, ok := flag.(map[string]any); ok {
				additionalSchema, hasAdditionalSchema = candidate, true
			}
		}
		for key, item := range typed {
			propertySchema, known := properties[key].(map[string]any)
			if !known {
				if hasAdditionalSchema {
					if err := validateSchema(additionalSchema, item, path+"."+key); err != nil {
						return err
					}
					continue
				}
				if !additionalAllowed {
					return fmt.Errorf("%s.%s: unknown field %q", path, key, key)
				}
				continue
			}
			if err := validateSchema(propertySchema, item, path+"."+key); err != nil {
				return err
			}
		}
	case []any:
		if minimum, ok := numericValue(schema["minItems"]); ok && float64(len(typed)) < minimum {
			return fmt.Errorf("%s: must contain at least %.0f items", path, minimum)
		}
		if maximum, ok := numericValue(schema["maxItems"]); ok && float64(len(typed)) > maximum {
			return fmt.Errorf("%s: must contain at most %.0f items", path, maximum)
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for index, item := range typed {
				if err := validateSchema(itemSchema, item, fmt.Sprintf("%s[%d]", path, index)); err != nil {
					return err
				}
			}
		}
	case string:
		if minimum, ok := numericValue(schema["minLength"]); ok && float64(len([]rune(typed))) < minimum {
			return fmt.Errorf("%s: must contain at least %.0f characters", path, minimum)
		}
		if maximum, ok := numericValue(schema["maxLength"]); ok && float64(len([]rune(typed))) > maximum {
			return fmt.Errorf("%s: must contain at most %.0f characters", path, maximum)
		}
		if pattern, ok := schema["pattern"].(string); ok && pattern != "" {
			expression, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("%s: schema pattern is invalid", path)
			}
			if !expression.MatchString(typed) {
				return fmt.Errorf("%s: value does not match the required pattern", path)
			}
		}
	case float64:
		if minimum, ok := numericValue(schema["minimum"]); ok && typed < minimum {
			return fmt.Errorf("%s: must be at least %v", path, minimum)
		}
		if maximum, ok := numericValue(schema["maximum"]); ok && typed > maximum {
			return fmt.Errorf("%s: must be at most %v", path, maximum)
		}
	}
	return nil
}

func schemaValues(value any) []any {
	switch values := value.(type) {
	case []any:
		return values
	case []string:
		result := make([]any, len(values))
		for index, item := range values {
			result[index] = item
		}
		return result
	default:
		if value == nil {
			return nil
		}
		return []any{value}
	}
}

func requiredNames(value any) []string {
	switch required := value.(type) {
	case []string:
		return required
	case []any:
		names := make([]string, 0, len(required))
		for _, item := range required {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
		return names
	default:
		return nil
	}
}

func matchesType(typeName string, value any) bool {
	switch typeName {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		number, ok := numericValue(value)
		return ok && !math.IsNaN(number) && !math.IsInf(number, 0)
	case "integer":
		number, ok := numericValue(value)
		return ok && !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number
	case "null":
		return value == nil
	default:
		return true
	}
}

func numericValue(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case float32:
		return float64(number), true
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case jsonNumber:
		parsed, err := number.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

// jsonNumber keeps this package independent of encoding/json's decoder type.
type jsonNumber interface {
	Float64() (float64, error)
}

func jsonEqual(left, right any) bool {
	if reflect.DeepEqual(left, right) {
		return true
	}
	if leftNumber, ok := numericValue(left); ok {
		if rightNumber, ok := numericValue(right); ok {
			return leftNumber == rightNumber
		}
	}
	return strings.TrimSpace(fmt.Sprint(left)) == strings.TrimSpace(fmt.Sprint(right))
}
