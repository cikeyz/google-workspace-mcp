package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/fallback"
	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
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
	Hint              string `json:"hint,omitempty"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
	Operation         string `json:"operation,omitempty"`
	Backend           string `json:"backend,omitempty"`
}

const (
	toolErrorInvalidArgument   = "INVALID_ARGUMENT"
	toolErrorNotFound          = "NOT_FOUND"
	toolErrorPermissionDenied  = "PERMISSION_DENIED"
	toolErrorRateLimited       = "RATE_LIMITED"
	toolErrorApprovalRequired  = "APPROVAL_REQUIRED"
	toolErrorUnknownWrite      = "UNKNOWN_WRITE_OUTCOME"
	toolErrorInternal          = "INTERNAL_ERROR"
	toolErrorUnavailable       = "UPSTREAM_UNAVAILABLE"
	toolErrorTimeout           = "TIMEOUT"
	toolErrorCancelled         = "CANCELLED"
	toolErrorSchemaUnavailable = "SCHEMA_UNAVAILABLE"
)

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
	envelope := toolErrorEnvelope{Code: toolErrorInternal, Message: message, Operation: operation}
	switch {
	case strings.Contains(lower, "tool output validation failed"):
		// The server produced a value that violated its own advertised
		// contract. This is an internal defect, not caller input.
		envelope.Code = toolErrorInternal
	case strings.Contains(lower, "schema unavailable"):
		envelope.Code = toolErrorSchemaUnavailable
		envelope.Retryable = true
	case errors.Is(err, staging.ErrUnknownOutcome):
		envelope.Code = toolErrorUnknownWrite
	case errors.Is(err, staging.ErrNotFound):
		envelope.Code = toolErrorNotFound
	case errors.Is(err, staging.ErrDuplicate):
		envelope.Code = toolErrorInvalidArgument
	case errors.Is(err, staging.ErrOwner):
		envelope.Code = toolErrorPermissionDenied
	case errors.Is(err, services.ErrWriteRequiresStage):
		envelope.Code = toolErrorApprovalRequired
	case errors.Is(err, services.ErrHostedCircuitOpen) || strings.Contains(lower, "circuit breaker is open"):
		envelope.Code = toolErrorUnavailable
		envelope.Retryable = true
	case classifyAPIError(&envelope, err):
		// Classified from upstream API status.
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(lower, "deadline exceeded"):
		envelope.Code = toolErrorTimeout
		envelope.Retryable = true
	case errors.Is(err, context.Canceled), strings.Contains(lower, "context canceled"):
		envelope.Code = toolErrorCancelled
	case errors.Is(err, services.ErrUnavailable), strings.Contains(lower, "unavailable"):
		envelope.Code = toolErrorUnavailable
		envelope.Retryable = true
	case classifyFallbackError(&envelope, err):
		// Classified from fallback policy.
	case strings.Contains(lower, "unknown outcome") || strings.Contains(lower, "remote mutation outcome"):
		envelope.Code = toolErrorUnknownWrite
	case strings.Contains(lower, "approval required"), strings.Contains(lower, "destructive_acknowledged"), strings.Contains(lower, "must be staged"):
		envelope.Code = toolErrorApprovalRequired
	case strings.Contains(lower, "deprecated field"), strings.Contains(lower, "invalid arguments"), strings.Contains(lower, "request parameters are required"), strings.Contains(lower, "unknown field"), strings.Contains(lower, "expected "), strings.Contains(lower, " is required"), strings.Contains(lower, "must be "), strings.Contains(lower, "maximum is"), strings.Contains(lower, "duplicated in the batch"):
		envelope.Code = toolErrorInvalidArgument
	case strings.Contains(lower, "unknown workspace tool"), strings.Contains(lower, "batch supports known read-only tools only"):
		envelope.Code = toolErrorInvalidArgument
	case strings.Contains(lower, "not found") && !strings.Contains(lower, "method not found"):
		envelope.Code = toolErrorNotFound
	case strings.Contains(lower, "belongs to a different owner") || strings.Contains(lower, "permission denied") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "unauthorized"):
		envelope.Code = toolErrorPermissionDenied
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "http 429"), strings.Contains(lower, " 429 "):
		envelope.Code = toolErrorRateLimited
		envelope.Retryable = true
	case strings.Contains(lower, "http 400"), strings.Contains(lower, "http 422"), strings.Contains(lower, "bad request"):
		envelope.Code = toolErrorInvalidArgument
	}
	var retry interface{ RetryAfterDuration() time.Duration }
	if errors.As(err, &retry) {
		if duration := retry.RetryAfterDuration(); duration > 0 {
			envelope.RetryAfterSeconds = int64((duration + time.Second - 1) / time.Second)
			envelope.Retryable = true
		}
	}
	if envelope.Hint == "" {
		envelope.Hint = toolErrorHint(envelope)
	}
	return envelope
}

func toolErrorHint(envelope toolErrorEnvelope) string {
	switch envelope.Code {
	case toolErrorInvalidArgument:
		return "Check the tool inputSchema for required fields, types, and allowed values."
	case toolErrorApprovalRequired:
		return "Stage the mutation, call google_write_approve(operation_id) if required, then google_write_commit(operation_id)."
	case toolErrorRateLimited:
		if envelope.RetryAfterSeconds > 0 {
			return fmt.Sprintf("Wait %d seconds before retrying.", envelope.RetryAfterSeconds)
		}
		return "Wait briefly and retry with lower concurrency."
	case toolErrorNotFound:
		return "Verify the resource ID or operation_id exists and belongs to the active account."
	case toolErrorPermissionDenied:
		return "Check OAuth scopes via google_auth_status or confirm the caller owns the staged operation."
	case toolErrorUnknownWrite:
		return "Do not automatically replay this mutation; inspect the target Workspace resource first."
	case toolErrorSchemaUnavailable:
		return "Retry after hosted schema discovery completes or use an equivalent local tool."
	case toolErrorTimeout, toolErrorUnavailable:
		if strings.Contains(strings.ToLower(envelope.Message), "not configured") {
			return "Configure Google OAuth credentials and verify with google_auth_status before retrying."
		}
		return "Transient backend failure; retry the read or inspect state before re-staging a write."
	default:
		return ""
	}
}

func classifyAPIError(envelope *toolErrorEnvelope, err error) bool {
	var apiErr *googleapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		var hostedErr *hosted.HTTPError
		if !errors.As(err, &hostedErr) || hostedErr == nil {
			return false
		}
		return classifyHTTPStatus(envelope, hostedErr.StatusCode)
	}
	switch {
	case apiErr.Status == 404:
		envelope.Code = toolErrorNotFound
	case apiErr.Status == 401 || apiErr.Status == 403:
		if apiErr.Status == 403 && (strings.Contains(strings.ToLower(apiErr.Reason), "quota") || strings.Contains(strings.ToLower(apiErr.Message), "rate")) {
			envelope.Code = toolErrorRateLimited
			envelope.Retryable = true
		} else {
			envelope.Code = toolErrorPermissionDenied
		}
	case apiErr.Status == 429:
		envelope.Code = toolErrorRateLimited
		envelope.Retryable = true
	case apiErr.Status == 400 || apiErr.Status == 422:
		envelope.Code = toolErrorInvalidArgument
	case apiErr.Status >= 500 && apiErr.Status <= 599:
		envelope.Code = toolErrorUnavailable
		envelope.Retryable = true
	default:
		return false
	}
	return true
}

func classifyHTTPStatus(envelope *toolErrorEnvelope, status int) bool {
	switch {
	case status == 404:
		envelope.Code = toolErrorNotFound
	case status == 401 || status == 403:
		envelope.Code = toolErrorPermissionDenied
	case status == 429:
		envelope.Code = toolErrorRateLimited
		envelope.Retryable = true
	case status == 400 || status == 422:
		envelope.Code = toolErrorInvalidArgument
	case status >= 500 && status <= 599:
		envelope.Code = toolErrorUnavailable
		envelope.Retryable = true
	default:
		return false
	}
	return true
}

func classifyFallbackError(envelope *toolErrorEnvelope, err error) bool {
	classified := fallback.Classify(err)
	if classified == nil {
		return false
	}
	switch classified.Kind {
	case fallback.Argument:
		envelope.Code = toolErrorInvalidArgument
	case fallback.Authentication:
		envelope.Code = toolErrorPermissionDenied
	case fallback.QuotaRatePolicy:
		envelope.Code = toolErrorRateLimited
		envelope.Retryable = true
	case fallback.TransportAvailability:
		envelope.Code = toolErrorUnavailable
		envelope.Retryable = true
	default:
		return false
	}
	return true
}

func resultEnvelopeSchema(result map[string]any) map[string]any {
	return map[string]any{
		"$schema":    "https://json-schema.org/draft/2020-12/schema",
		"type":       "object",
		"properties": map[string]any{"result": result},
		"required":   []string{"result"},
	}
}

func outputSchemaFor(descriptor registry.LegacyTool) map[string]any {
	if descriptor.Name == "google_auth_status" {
		return map[string]any{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type":    "object",
			"properties": map[string]any{
				"authenticated": map[string]any{"type": "boolean"},
				"backend":       map[string]any{"type": "string"},
				"error":         map[string]any{"type": "string"},
			},
			"required":             []string{"authenticated", "backend"},
			"additionalProperties": false,
		}
	}
	switch strings.ToLower(strings.TrimSpace(descriptor.ReturnType)) {
	case "list", "array":
		return resultEnvelopeSchema(map[string]any{"type": "array", "items": map[string]any{}})
	case "str", "string":
		return resultEnvelopeSchema(map[string]any{"type": "string"})
	case "bool", "boolean":
		return resultEnvelopeSchema(map[string]any{"type": "boolean"})
	case "int", "integer":
		return resultEnvelopeSchema(map[string]any{"type": "integer"})
	case "float", "number":
		return resultEnvelopeSchema(map[string]any{"type": "number"})
	default:
		return hostedOutputSchema()
	}
}
