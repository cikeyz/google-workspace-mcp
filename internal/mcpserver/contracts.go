package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultToolTimeout = 2 * time.Minute

func boundedToolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultToolTimeout)
}

type toolErrorEnvelope struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
	Operation         string `json:"operation,omitempty"`
	Backend           string `json:"backend,omitempty"`
}

func toolError(err error) *mcp.CallToolResult { return toolErrorFor("", err) }

func toolErrorFor(operation string, err error) *mcp.CallToolResult {
	envelope := classifyToolError(operation, err)
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: envelope.Message}},
		StructuredContent: envelope,
	}
}

func decodeObjectArguments(raw json.RawMessage) (map[string]any, error) {
	arguments := map[string]any{}
	if len(raw) == 0 {
		return arguments, nil
	}
	if err := json.Unmarshal(raw, &arguments); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if arguments == nil {
		return nil, errors.New("invalid arguments: expected an object")
	}
	return arguments, nil
}

func classifyToolError(operation string, err error) toolErrorEnvelope {
	message := "tool failed"
	if err != nil {
		message = err.Error()
	}
	lower := strings.ToLower(message)
	envelope := toolErrorEnvelope{Code: "INTERNAL_ERROR", Message: message, Operation: operation}
	switch {
	case strings.Contains(lower, "schema unavailable"):
		envelope.Code = "SCHEMA_UNAVAILABLE"
		envelope.Retryable = true
	case errors.Is(err, services.ErrHostedCircuitOpen) || strings.Contains(lower, "circuit breaker is open"):
		envelope.Code = "UPSTREAM_UNAVAILABLE"
		envelope.Retryable = true
	case strings.Contains(lower, "unknown outcome") || strings.Contains(lower, "remote mutation outcome"):
		envelope.Code = "UNKNOWN_WRITE_OUTCOME"
	case strings.Contains(lower, "belongs to a different owner") || strings.Contains(lower, "permission denied"):
		envelope.Code = "PERMISSION_DENIED"
	case strings.Contains(lower, "invalid arguments"), strings.Contains(lower, "request parameters are required"), strings.Contains(lower, "unknown field"), strings.Contains(lower, "expected "), strings.Contains(lower, " is required"), strings.Contains(lower, "must be "), strings.Contains(lower, "maximum is"), strings.Contains(lower, "duplicated in the batch"):
		envelope.Code = "INVALID_ARGUMENT"
	case strings.Contains(lower, "destructive_acknowledged"), strings.Contains(lower, "approval required"), strings.Contains(lower, "must be staged"):
		envelope.Code = "APPROVAL_REQUIRED"
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "http 429"), strings.Contains(lower, " 429 "):
		envelope.Code = "RATE_LIMITED"
		envelope.Retryable = true
	case strings.Contains(lower, "http 401"), strings.Contains(lower, "http 403"), strings.Contains(lower, "unauthorized"), strings.Contains(lower, "forbidden"), strings.Contains(lower, "permission denied"):
		envelope.Code = "PERMISSION_DENIED"
	case strings.Contains(lower, "http 400"), strings.Contains(lower, "http 422"), strings.Contains(lower, "bad request"):
		envelope.Code = "INVALID_ARGUMENT"
	case errors.Is(err, services.ErrUnavailable), strings.Contains(lower, "unavailable"):
		envelope.Code = "UPSTREAM_UNAVAILABLE"
		envelope.Retryable = true
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(lower, "deadline exceeded"):
		envelope.Code = "TIMEOUT"
		envelope.Retryable = true
	case errors.Is(err, context.Canceled), strings.Contains(lower, "context canceled"):
		envelope.Code = "CANCELLED"
	}
	var retry interface{ RetryAfterDuration() time.Duration }
	if errors.As(err, &retry) {
		if duration := retry.RetryAfterDuration(); duration > 0 {
			envelope.RetryAfterSeconds = int64((duration + time.Second - 1) / time.Second)
			envelope.Retryable = true
		}
	}
	return envelope
}

func outputSchemaFor(descriptor registry.LegacyTool) map[string]any {
	base := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema"}
	switch strings.ToLower(strings.TrimSpace(descriptor.ReturnType)) {
	case "list", "array":
		base["type"] = "array"
		base["items"] = map[string]any{}
		return base
	case "dict", "object":
		base["type"] = "object"
		base["additionalProperties"] = true
		return base
	case "str", "string":
		base["type"] = "string"
		return base
	case "bool", "boolean":
		base["type"] = "boolean"
		return base
	case "int", "integer":
		base["type"] = "integer"
		return base
	case "float", "number":
		base["type"] = "number"
		return base
	default:
		return nil
	}
}
