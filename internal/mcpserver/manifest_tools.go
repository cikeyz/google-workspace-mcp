package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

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
		server.MCP.AddTool(&mcp.Tool{
			Name:        name,
			Title:       descriptor.Title,
			Description: description,
			Annotations: annotations,
			InputSchema: inputSchema,
		}, manifestHandler(descriptor, server, dispatcher))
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

func manifestHandler(descriptor registry.LegacyTool, server *Server, dispatcher *services.Dispatcher) mcp.ToolHandler {
	name := descriptor.Name
	return func(ctx context.Context, request *mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
		defer recoverToolPanic(name, &result, &err)
		if request == nil || request.Params == nil {
			return toolError(fmt.Errorf("%s: request parameters are required", name)), nil
		}
		arguments := map[string]any{}
		if len(request.Params.Arguments) > 0 {
			if err := json.Unmarshal(request.Params.Arguments, &arguments); err != nil {
				return toolError(fmt.Errorf("%s: invalid arguments: %w", name, err)), nil
			}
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
			return toolResult(status), nil
		}
		if dispatcher == nil {
			return toolError(services.ErrUnavailable), nil
		}
		if descriptor.Mutability == "write" {
			if err := dispatcher.ValidateMutationArguments(name, arguments); err != nil {
				return toolError(err), nil
			}
			previewArguments := make(map[string]any, len(arguments))
			for key, value := range arguments {
				previewArguments[key] = value
			}
			if dispatcher.API != nil && (name == "google_drive_upload" || name == "google_drive_create_file") {
				allocatedID, allocationErr := dispatcher.AllocateDriveFileID(ctx)
				if allocationErr != nil {
					return toolError(fmt.Errorf("reserve Drive file ID: %w", allocationErr)), nil
				}
				arguments["__allocated_file_id"] = allocatedID
			}
			apply := func(applyCtx context.Context) (any, error) {
				return dispatcher.Apply(applyCtx, name, arguments)
			}
			revalidate, revalidationChecks, err := dispatcher.BuildRevalidator(ctx, name, arguments)
			if err != nil {
				return toolError(err), nil
			}
			envelope, err := server.Staged.Stage(staging.Operation{
				Tool:       name,
				Args:       arguments,
				Preview:    map[string]any{"tool": name, "arguments": previewArguments},
				Checks:     append(append([]string{"no remote mutation performed at stage"}, descriptor.StagedWrite.SafetyInvariants...), revalidationChecks...),
				Apply:      apply,
				Revalidate: revalidate,
			})
			if err != nil {
				return toolError(err), nil
			}
			return toolResult(envelope), nil
		}
		value, callErr := dispatcher.Call(ctx, name, arguments)
		if callErr != nil {
			return toolError(callErr), nil
		}
		return toolResult(value), nil
	}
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

func toolError(err error) *mcp.CallToolResult {
	message := "tool failed"
	if err != nil {
		message = err.Error()
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}
}

func boolPointer(value bool) *bool { return &value }
