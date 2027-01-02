package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addManifestTools registers every legacy tool descriptor from the
// compatibility manifest. Specialized staging tools are registered separately and skipped
// here to avoid duplicate names.
func addManifestTools(server *Server, dispatcher *services.Dispatcher) error {
	manifest, err := registry.Load()
	if err != nil {
		return err
	}
	for _, descriptor := range manifest.LegacyTools {
		if descriptor.Name == "google_write_list_staged" || descriptor.Name == "google_write_cancel" || descriptor.Name == "google_write_commit" || descriptor.Name == "google_write_approve" {
			continue
		}
		if !toolAllowedByProfile(server.Exposure, descriptor.Name) {
			continue
		}
		name := descriptor.Name
		description := descriptor.Summary
		if description == "" {
			description = descriptor.Title
		}
		annotations := &mcp.ToolAnnotations{
			Title:           descriptor.Title,
			ReadOnlyHint:    descriptor.Annotations.ReadOnly,
			IdempotentHint:  descriptor.Annotations.Idempotent,
			DestructiveHint: boolPointer(descriptor.Annotations.Destructive),
			OpenWorldHint:   boolPointer(descriptor.Annotations.OpenWorld),
		}
		inputSchema := registry.InputSchema(descriptor)
		outputSchema := outputSchemaFor(descriptor)
		server.MCP.AddTool(&mcp.Tool{
			Name:         name,
			Title:        descriptor.Title,
			Description:  description,
			Annotations:  annotations,
			InputSchema:  inputSchema,
			OutputSchema: outputSchema,
		}, manifestHandler(descriptor, inputSchema, outputSchema, server, dispatcher))
	}
	return nil
}

// mergeDiscoveredSchema returns the checked-in canonical schema. Hosted
// discovery is retained for routing and capability availability, but it cannot
// add aliases or redefine the public argument contract.
func mergeDiscoveredSchema(static, _ map[string]any) map[string]any {
	merged := make(map[string]any, len(static))
	for key, value := range static {
		merged[key] = value
	}
	if properties, ok := static["properties"].(map[string]any); ok {
		copied := make(map[string]any, len(properties))
		for key, value := range properties {
			copied[key] = value
		}
		merged["properties"] = copied
	}
	return merged
}

func manifestHandler(descriptor registry.LegacyTool, inputSchema, outputSchema map[string]any, server *Server, dispatcher *services.Dispatcher) mcp.ToolHandler {
	name := descriptor.Name
	return func(ctx context.Context, request *mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
		ctx, cancel := boundedToolContext(ctx)
		defer cancel()
		defer recoverToolPanic(name, &result, &err)
		if request == nil || request.Params == nil {
			server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
			return toolErrorFor(name, fmt.Errorf("%s: request parameters are required", name)), nil
		}
		arguments, decodeErr := decodeObjectArguments(request.Params.Arguments)
		if decodeErr != nil {
			server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
			return toolErrorFor(name, fmt.Errorf("%s: %w", name, decodeErr)), nil
		}
		arguments, decodeErr = normalizeCompatibilityArguments(descriptor, arguments)
		if decodeErr != nil {
			server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
			return toolErrorFor(name, fmt.Errorf("%s: %w", name, decodeErr)), nil
		}
		if err := registry.ValidateInputForTool(descriptor, inputSchema, arguments); err != nil {
			server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
			return toolErrorFor(name, fmt.Errorf("%s: invalid arguments: %w", name, err)), nil
		}
		if name == "google_auth_status" {
			status := authStatusMap(ctx, server, dispatcher)
			server.Staged.AuditToolCall(name, "auth", "called", true)
			return toolResultWithSchema(name, outputSchema, status), nil
		}
		if dispatcher == nil {
			server.Staged.AuditToolCall(name, "dispatcher", "unavailable", false)
			return toolErrorFor(name, services.ErrUnavailable), nil
		}
		if descriptor.Mutability == "write" {
			idempotencyKey, idempotencyErr := mutationIdempotencyKey(request, arguments)
			if idempotencyErr != nil {
				server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
				return toolErrorFor(name, idempotencyErr), nil
			}
			owner := requestOwner(request)
			envelope, stageErr := stageManifestWrite(ctx, server, dispatcher, descriptor, arguments, owner, idempotencyKey)
			if stageErr != nil {
				return toolErrorFor(name, stageErr), nil
			}
			return toolResultWithSchema(name, outputSchema, envelope), nil
		}
		value, callErr := dispatcher.Call(ctx, name, arguments)
		if callErr != nil {
			server.Staged.AuditToolCall(name, executionBackendFromError(callErr), "call_failed", false)
			return toolErrorFor(name, callErr), nil
		}
		if name == "google_drive_download" || name == "google_drive_revision_download" || name == "google_gmail_attachment_download" {
			attachDownloadTicket(server, requestOwner(request), value)
		}
		server.Staged.AuditToolCall(name, executionBackend(value), "called", true)
		toolRes := toolResultWithSchema(name, outputSchema, value)
		if name == "google_drive_get" && toolRes != nil && !toolRes.IsError {
			if link := driveResourceLink(value); link != nil {
				toolRes.Content = append(toolRes.Content, link)
			}
		}
		return toolRes, nil
	}
}

func stageManifestWrite(ctx context.Context, server *Server, dispatcher *services.Dispatcher, descriptor registry.LegacyTool, arguments map[string]any, owner, idempotencyKey string) (staging.StageEnvelope, error) {
	name := descriptor.Name
	cleaned := stripInternalKeys(arguments)
	if err := dispatcher.ValidateMutationArguments(name, cleaned); err != nil {
		server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
		return staging.StageEnvelope{}, err
	}
	previewArguments := make(map[string]any, len(cleaned))
	for key, value := range cleaned {
		previewArguments[key] = value
	}
	backendArguments := make(map[string]any, len(cleaned))
	for key, value := range cleaned {
		if key != "idempotency_key" {
			backendArguments[key] = value
		}
	}
	var boundUploadID string
	if name == "google_drive_upload" || name == "google_drive_replace_content" {
		if rawSource, _ := backendArguments["source"].(string); services.IsUploadURI(rawSource) {
			id, err := services.ParseUploadID(rawSource)
			if err != nil {
				server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
				return staging.StageEnvelope{}, err
			}
			boundUploadID = id
			backendArguments["__upload_owner"] = owner
		}
	}
	// Validate upload files/blobs and capture revalidation snapshots BEFORE
	// reserving a Drive file ID so rejected writes never leak Drive IDs.
	revalidate, revalidationChecks, err := dispatcher.BuildRevalidator(ctx, name, backendArguments)
	if err != nil {
		server.Staged.AuditToolCall(name, "validation", "revalidation_unavailable", false)
		return staging.StageEnvelope{}, err
	}
	if sha, ok := backendArguments["__staged_sha256"].(string); ok && sha != "" {
		previewArguments["sha256"] = sha
	}
	if size, ok := backendArguments["__staged_size"]; ok && size != nil {
		previewArguments["size"] = size
	}
	if dispatcher.API != nil && (name == "google_drive_upload" || name == "google_drive_create_file") {
		allocatedID, allocationErr := dispatcher.AllocateDriveFileID(ctx)
		if allocationErr != nil {
			server.Staged.AuditToolCall(name, "google_rest", "allocation_failed", false)
			return staging.StageEnvelope{}, fmt.Errorf("reserve Drive file ID: %w", allocationErr)
		}
		backendArguments["__allocated_file_id"] = allocatedID
		previewArguments["__allocated_file_id"] = allocatedID
	}
	apply := func(applyCtx context.Context) (any, error) {
		return dispatcher.Apply(applyCtx, name, backendArguments)
	}
	envelope, err := server.Staged.Stage(staging.Operation{
		Tool:           name,
		Args:           backendArguments,
		Preview:        map[string]any{"tool": name, "arguments": previewArguments},
		Checks:         append(append([]string{"no remote mutation performed at stage"}, descriptor.StagedWrite.SafetyInvariants...), revalidationChecks...),
		Risk:           mutationRisk(descriptor),
		Owner:          owner,
		IdempotencyKey: idempotencyKey,
		Apply:          apply,
		Revalidate:     revalidate,
	})
	if err != nil {
		server.Staged.AuditToolCall(name, "staging", "stage_failed", false)
		return staging.StageEnvelope{}, err
	}
	if boundUploadID != "" && dispatcher.Uploads != nil {
		if bindErr := dispatcher.Uploads.Bind(boundUploadID, owner, envelope.OperationID); bindErr != nil {
			_, _ = server.Staged.CancelAs(envelope.OperationID, owner)
			server.Staged.AuditToolCall(name, "staging", "stage_failed", false)
			return staging.StageEnvelope{}, fmt.Errorf("bind staged upload blob: %w", bindErr)
		}
	}
	server.Staged.AuditToolCall(name, "staging", "staged", true)
	return envelope, nil
}

// normalizeCompatibilityArguments keeps the old Drive spellings usable for
// existing clients while exposing one canonical field set in tools/list. The
// conversion happens before schema validation and the legacy keys never reach
// routing, staging, or audit previews. If both spellings are supplied they
// must agree exactly.
func normalizeCompatibilityArguments(descriptor registry.LegacyTool, arguments map[string]any) (map[string]any, error) {
	aliases := map[string]string{}
	switch descriptor.Name {
	case "google_drive_create_file":
		aliases["text_content"] = "content"
	case "google_drive_upload", "google_drive_replace_content":
		aliases["local_path"] = "source"
	default:
		return arguments, nil
	}
	normalized := make(map[string]any, len(arguments))
	for key, value := range arguments {
		normalized[key] = value
	}
	for alias, canonical := range aliases {
		legacy, hasLegacy := normalized[alias]
		if !hasLegacy {
			continue
		}
		if current, hasCanonical := normalized[canonical]; hasCanonical && !reflect.DeepEqual(current, legacy) {
			return nil, fmt.Errorf("%s and %s must match when both are supplied", canonical, alias)
		}
		if _, hasCanonical := normalized[canonical]; !hasCanonical {
			normalized[canonical] = legacy
		}
		delete(normalized, alias)
	}
	return normalized, nil
}

func requestMetadataString(request *mcp.CallToolRequest, key string) string {
	if request == nil || request.Params == nil || request.Params.Meta == nil {
		return ""
	}
	value, _ := request.Params.Meta[key].(string)
	return strings.TrimSpace(value)
}

func mutationIdempotencyKey(request *mcp.CallToolRequest, arguments map[string]any) (string, error) {
	metadataKey := requestMetadataString(request, metaIdempotencyKey)
	if metadataKey == "" {
		metadataKey = requestMetadataString(request, "idempotency_key")
	}
	argumentKey := ""
	if raw, exists := arguments["idempotency_key"]; exists {
		value, ok := raw.(string)
		if !ok || strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("idempotency_key must be a non-empty string")
		}
		argumentKey = strings.TrimSpace(value)
	}
	if metadataKey != "" && argumentKey != "" && metadataKey != argumentKey {
		return "", fmt.Errorf("idempotency_key argument and request metadata must match")
	}
	if argumentKey != "" {
		return argumentKey, nil
	}
	return metadataKey, nil
}

// requestOwner derives the caller binding used for staged writes. The daemon's
// bearer middleware attaches a stable hash principal to authenticated calls.
// Explicit principal metadata and MCP session IDs provide bindings for local
// transports. Empty identity metadata preserves the legacy ownerless flow.
func requestOwner(request *mcp.CallToolRequest) string {
	if request == nil {
		return ""
	}
	if extra := request.GetExtra(); extra != nil && extra.TokenInfo != nil {
		if principal := strings.TrimSpace(extra.TokenInfo.UserID); principal != "" {
			return principal
		}
	}
	if principal := requestMetadataString(request, metaPrincipalKey); principal != "" {
		return principal
	}
	if principal := requestMetadataString(request, "principal"); principal != "" {
		return principal
	}
	if session := request.GetSession(); session != nil {
		if sessionID := strings.TrimSpace(session.ID()); sessionID != "" {
			return "session:" + sessionID
		}
	}
	return ""
}

func mutationRisk(descriptor registry.LegacyTool) string {
	if descriptor.Annotations.Destructive {
		return "high"
	}
	return "medium"
}

func executionBackend(value any) string {
	if object, ok := value.(map[string]any); ok {
		if provenance, ok := object["provenance"].(map[string]any); ok {
			if backend, ok := provenance["backend"].(string); ok && strings.TrimSpace(backend) != "" {
				return backend
			}
		}
	}
	return "google_rest"
}

func executionBackendFromError(err error) string {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "hosted mcp") {
		return "hosted_mcp"
	}
	return "google_rest"
}

func recoverToolPanic(name string, result **mcp.CallToolResult, err *error) {
	if recovered := recover(); recovered != nil {
		*result = toolErrorFor(name, fmt.Errorf("tool %q recovered panic: %v; server-side defect, do not retry blindly", name, recovered))
		*err = nil
	}
}

func toolResult(value any) *mcp.CallToolResult {
	return toolResultWithSchema("", nil, value)
}

func toolResultWithSchema(operation string, schema map[string]any, value any) *mcp.CallToolResult {
	data, err := json.Marshal(value)
	if err != nil {
		return toolErrorFor(operation, fmt.Errorf("marshal tool output: %w", err))
	}
	// Use the wire shape so structs and custom JSON objects stay unwrapped.
	if data[0] != '{' {
		value = map[string]any{"result": value}
		data, err = json.Marshal(value)
		if err != nil {
			return toolErrorFor(operation, fmt.Errorf("marshal result envelope: %w", err))
		}
	}
	if err := registry.ValidateOutput(schema, value); err != nil {
		return toolErrorFor(operation, fmt.Errorf("tool output validation failed: %w", err))
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
		StructuredContent: value,
	}
}

func boolPointer(value bool) *bool { return &value }
