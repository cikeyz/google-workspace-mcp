package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/fallback"
	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolErrorPreservesTextAndStructuredEnvelope(t *testing.T) {
	result := toolErrorFor("google_drive_search", errors.New("invalid arguments: arguments.file_id: required value is missing"))
	if !result.IsError || len(result.Content) != 1 || result.StructuredContent == nil {
		t.Fatalf("error result = %#v", result)
	}
	envelope, ok := result.StructuredContent.(toolErrorEnvelope)
	if !ok {
		t.Fatalf("structured error type = %T", result.StructuredContent)
	}
	if envelope.Code != "INVALID_ARGUMENT" || envelope.Operation != "google_drive_search" || envelope.Message == "" {
		t.Fatalf("structured error = %#v", envelope)
	}
}

func TestToolErrorClassifiesUnavailableAsRetryable(t *testing.T) {
	envelope := classifyToolError("google_drive_search", services.ErrUnavailable)
	if envelope.Code != "UPSTREAM_UNAVAILABLE" || !envelope.Retryable {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestToolErrorClassifiesHostedCircuitAsRetryable(t *testing.T) {
	envelope := classifyToolError("google_drive_search", services.ErrHostedCircuitOpen)
	if envelope.Code != "UPSTREAM_UNAVAILABLE" || !envelope.Retryable {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestToolErrorClassifiesCancellation(t *testing.T) {
	envelope := classifyToolError("google_drive_search", context.Canceled)
	if envelope.Code != "CANCELLED" || envelope.Retryable {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestToolErrorClassifiesBatchLimitAsInvalidArgument(t *testing.T) {
	envelope := classifyToolError("google_workspace_batch_read", errors.New("batch contains 33 calls, but the configured maximum is 32"))
	if envelope.Code != "INVALID_ARGUMENT" || envelope.Operation != "google_workspace_batch_read" {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestToolErrorClassifiesBatchUnknownToolAsInvalidArgument(t *testing.T) {
	envelope := classifyToolError("google_workspace_batch_read", errors.New("unknown Workspace tool google_drive_create_folder; batch supports known read-only tools only"))
	if envelope.Code != "INVALID_ARGUMENT" || envelope.Retryable {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestToolErrorUsesStableTypedCodes(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		code      string
		retryable bool
	}{
		{name: "not found", err: staging.ErrNotFound, code: "NOT_FOUND"},
		{name: "owner", err: staging.ErrOwner, code: "PERMISSION_DENIED"},
		{name: "approval", err: services.ErrWriteRequiresStage, code: "APPROVAL_REQUIRED"},
		{name: "rate", err: &googleapi.APIError{Status: 429, Message: "quota exceeded"}, code: "RATE_LIMITED", retryable: true},
		{name: "permission", err: &googleapi.APIError{Status: 403, Message: "forbidden"}, code: "PERMISSION_DENIED"},
		{name: "unknown write", err: staging.ErrUnknownOutcome, code: "UNKNOWN_WRITE_OUTCOME"},
		{name: "invalid", err: &fallback.HTTPStatusError{StatusCode: 400, Body: "bad request"}, code: "INVALID_ARGUMENT"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := classifyToolError("test", test.err)
			if envelope.Code != test.code || envelope.Retryable != test.retryable {
				t.Fatalf("envelope = %#v, want code=%q retryable=%v", envelope, test.code, test.retryable)
			}
		})
	}
}

func TestDecodeObjectArgumentsRejectsJSONNull(t *testing.T) {
	if _, err := decodeObjectArguments(json.RawMessage("null")); err == nil {
		t.Fatal("JSON null was accepted as tool arguments")
	}
}

func TestOutputSchemaForStringReturnType(t *testing.T) {
	schema := outputSchemaFor(registry.LegacyTool{ReturnType: "str"})
	if schema["type"] != "object" || toolResultWithSchema("test", schema, "ok").IsError || !toolResultWithSchema("test", schema, 1).IsError {
		t.Fatalf("schema = %#v", schema)
	}
	authSchema := outputSchemaFor(registry.LegacyTool{Name: "google_auth_status", ReturnType: "str"})
	if authSchema["type"] != "object" {
		t.Fatalf("auth schema = %#v", authSchema)
	}
}

func TestHostedOutputUsesJSONObject(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  string
	}{
		{[]int{1, 2}, `{"result":[1,2]}`},
		{"hello", `{"result":"hello"}`},
		{false, `{"result":false}`},
		{42, `{"result":42}`},
		{nil, `{"result":null}`},
		{map[string]any{"ok": true}, `{"ok":true}`},
		{struct{ Count int }{3}, `{"Count":3}`},
		{json.RawMessage(`{"result":123}`), `{"result":123}`},
	} {
		got := toolResultWithSchema("test", hostedOutputSchema(), tc.value)
		data, err := json.Marshal(got.StructuredContent)
		if err != nil || got.IsError || string(data) != tc.want || got.Content[0].(*mcp.TextContent).Text != tc.want {
			t.Errorf("value %#v: got %s, err %v, want %s in both outputs", tc.value, data, err, tc.want)
		}
	}
}

func TestToolResultValidatesAdvertisedOutput(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}, "required": []string{"ok"}, "additionalProperties": false}
	valid := toolResultWithSchema("test", schema, map[string]any{"ok": true})
	if valid.IsError {
		t.Fatalf("valid result = %#v", valid)
	}
	invalid := toolResultWithSchema("test", schema, map[string]any{"ok": "yes"})
	if !invalid.IsError {
		t.Fatalf("invalid result was accepted: %#v", invalid)
	}
	envelope, ok := invalid.StructuredContent.(toolErrorEnvelope)
	if !ok || envelope.Code != "INTERNAL_ERROR" {
		t.Fatalf("invalid output envelope = %#v", invalid.StructuredContent)
	}
}
