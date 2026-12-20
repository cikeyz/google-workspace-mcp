package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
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

func TestDecodeObjectArgumentsRejectsJSONNull(t *testing.T) {
	if _, err := decodeObjectArguments(json.RawMessage("null")); err == nil {
		t.Fatal("JSON null was accepted as tool arguments")
	}
}

func TestOutputSchemaForStringReturnType(t *testing.T) {
	schema := outputSchemaFor(registry.LegacyTool{ReturnType: "str"})
	if schema["type"] != "string" {
		t.Fatalf("schema = %#v", schema)
	}
}
