package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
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
		if descriptor.Name == "google_write_list_staged" || descriptor.Name == "google_write_cancel" || descriptor.Name == "google_write_commit" {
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
		if dispatcher != nil && dispatcher.Hosted != nil {
			if discovered, ok := dispatcher.Hosted.Schema(name); ok {
				inputSchema = mergeDiscoveredSchema(inputSchema, discovered)
			}
		}
		outputSchema := outputSchemaFor(descriptor)
		if name == "google_auth_status" {
			outputSchema = map[string]any{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type":    "object",
				"properties": map[string]any{
					"authenticated": map[string]any{"type": "boolean"},
					"backend":       map[string]any{"type": "string"},
					"error":         map[string]any{"type": "string"},
				},
				"required":             []string{"authenticated", "backend"},
				"additionalProperties": true,
			}
		}
		server.MCP.AddTool(&mcp.Tool{
			Name:         name,
			Title:        descriptor.Title,
			Description:  description,
			Annotations:  annotations,
			InputSchema:  inputSchema,
			OutputSchema: outputSchema,
		}, manifestHandler(descriptor, inputSchema, server, dispatcher))
	}
	return nil
}

// mergeDiscoveredSchema keeps the checked-in legacy contract authoritative.
// Hosted discovery may add optional upstream fields, but it cannot remove or
// redefine fields that the local REST fallback already understands.
func mergeDiscoveredSchema(static, discovered map[string]any) map[string]any {
	merged := make(map[string]any, len(static)+1)
	for key, value := range static {
		merged[key] = value
	}
	staticProperties, _ := merged["properties"].(map[string]any)
	if staticProperties == nil {
		staticProperties = map[string]any{}
		merged["properties"] = staticProperties
	}
	if discoveredProperties, ok := discovered["properties"].(map[string]any); ok {
		for key, value := range discoveredProperties {
			if _, exists := staticProperties[key]; !exists {
				staticProperties[key] = value
			}
		}
	}
	if merged["description"] == nil && discovered["description"] != nil {
		merged["description"] = discovered["description"]
	}
	return merged
}

func manifestHandler(descriptor registry.LegacyTool, inputSchema map[string]any, server *Server, dispatcher *services.Dispatcher) mcp.ToolHandler {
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
		if err := registry.ValidateInput(inputSchema, arguments); err != nil {
			server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
			return toolErrorFor(name, fmt.Errorf("%s: invalid arguments: %w", name, err)), nil
		}
		if name == "google_auth_status" {
			authenticated := dispatcher != nil && dispatcher.API != nil
			status := map[string]any{"authenticated": authenticated, "backend": "google_rest"}
			if server != nil && server.AuthError != "" {
				status["authenticated"] = false
				status["error"] = server.AuthError
			}
			if server != nil && server.AuthCheck != nil {
				if err := server.AuthCheck(ctx); err != nil {
					status["authenticated"] = false
					status["error"] = err.Error()
				}
			}
			server.Staged.AuditToolCall(name, "auth", "called", true)
			return toolResult(status), nil
		}
		if dispatcher == nil {
			server.Staged.AuditToolCall(name, "dispatcher", "unavailable", false)
			return toolErrorFor(name, services.ErrUnavailable), nil
		}
		if descriptor.Mutability == "write" {
			idempotencyKey := requestMetadataString(request, "idempotency_key")
			owner := requestMetadataString(request, "principal")
			if err := dispatcher.ValidateMutationArguments(name, arguments); err != nil {
				server.Staged.AuditToolCall(name, "validation", "invalid_arguments", false)
				return toolErrorFor(name, err), nil
			}
			previewArguments := make(map[string]any, len(arguments))
			for key, value := range arguments {
				previewArguments[key] = value
			}
			if dispatcher.API != nil && (name == "google_drive_upload" || name == "google_drive_create_file") {
				allocatedID, allocationErr := dispatcher.AllocateDriveFileID(ctx)
				if allocationErr != nil {
					server.Staged.AuditToolCall(name, "google_rest", "allocation_failed", false)
					return toolErrorFor(name, fmt.Errorf("reserve Drive file ID: %w", allocationErr)), nil
				}
				arguments["__allocated_file_id"] = allocatedID
			}
			apply := func(applyCtx context.Context) (any, error) {
				return dispatcher.Apply(applyCtx, name, arguments)
			}
			revalidate, revalidationChecks, err := dispatcher.BuildRevalidator(ctx, name, arguments)
			if err != nil {
				server.Staged.AuditToolCall(name, "validation", "revalidation_unavailable", false)
				return toolErrorFor(name, err), nil
			}
			envelope, err := server.Staged.Stage(staging.Operation{
				Tool:           name,
				Args:           arguments,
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
				return toolErrorFor(name, err), nil
			}
			server.Staged.AuditToolCall(name, "staging", "staged", true)
			return toolResult(envelope), nil
		}
		value, callErr := dispatcher.Call(ctx, name, arguments)
		if callErr != nil {
			server.Staged.AuditToolCall(name, executionBackendFromError(callErr), "call_failed", false)
			return toolErrorFor(name, callErr), nil
		}
		server.Staged.AuditToolCall(name, executionBackend(value), "called", true)
		return toolResult(value), nil
	}
}

func requestMetadataString(request *mcp.CallToolRequest, key string) string {
	if request == nil || request.Params == nil || request.Params.Meta == nil {
		return ""
	}
	value, _ := request.Params.Meta[key].(string)
	return strings.TrimSpace(value)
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
		*result = toolError(fmt.Errorf("tool %q recovered panic: %v", name, recovered))
		*err = nil
	}
}

func toolResult(value any) *mcp.CallToolResult {
	data, err := json.Marshal(value)
	if err != nil {
		return toolError(err)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
		StructuredContent: value,
	}
}

func boolPointer(value bool) *bool { return &value }
