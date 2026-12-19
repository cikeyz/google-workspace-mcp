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

func addHostedOnlyTools(server *Server, dispatcher *services.Dispatcher) error {
	manifest, err := registry.Load()
	if err != nil {
		return err
	}
	for _, capability := range manifest.HostedBoundary.UniqueHostedOnlyCapabilities {
		capability := capability
		inputSchema := map[string]any{"type": "object", "additionalProperties": true}
		if dispatcher != nil && dispatcher.Hosted != nil {
			if discovered, ok := dispatcher.Hosted.HostedSchema(capability); ok {
				inputSchema = discovered
			}
		}
		if capability.Mutability == "write" {
			inputSchema = addHostedWriteAcknowledgement(inputSchema)
		}
		readOnly := capability.Mutability != "write"
		destructive := capability.Mutability == "write"
		openWorld := true
		server.MCP.AddTool(&mcp.Tool{
			Name:        capability.ProposedName,
			Title:       capability.ProposedName,
			Description: capability.Notes,
			Annotations: &mcp.ToolAnnotations{
				Title:           capability.ProposedName,
				ReadOnlyHint:    readOnly,
				IdempotentHint:  readOnly,
				DestructiveHint: &destructive,
				OpenWorldHint:   &openWorld,
			},
			InputSchema: inputSchema,
		}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return hostedOnlyHandler(ctx, request, server, dispatcher, capability)
		})
	}
	return nil
}

func hostedOnlyHandler(ctx context.Context, request *mcp.CallToolRequest, server *Server, dispatcher *services.Dispatcher, capability registry.UniqueHostedCapability) (result *mcp.CallToolResult, err error) {
	defer recoverToolPanic(capability.ProposedName, &result, &err)
	arguments, err := rawArguments(request)
	if err != nil {
		return toolError(fmt.Errorf("%s: %w", capability.ProposedName, err)), nil
	}
	if capability.Mutability == "write" {
		acknowledged, _ := arguments["destructive_acknowledged"].(bool)
		if !acknowledged {
			return toolError(fmt.Errorf("%s requires destructive_acknowledged=true before staging", capability.ProposedName)), nil
		}
		if dispatcher == nil || dispatcher.Hosted == nil {
			return toolError(services.ErrUnavailable), nil
		}
		applyArguments := make(map[string]any, len(arguments))
		for key, value := range arguments {
			if key != "destructive_acknowledged" {
				applyArguments[key] = value
			}
		}
		apply := func(applyCtx context.Context) (any, error) {
			return dispatcher.CallHostedCapability(applyCtx, capability, applyArguments)
		}
		envelope, err := server.Staged.Stage(staging.Operation{
			Tool:    capability.ProposedName,
			Args:    arguments,
			Preview: map[string]any{"tool": capability.ProposedName, "arguments": arguments},
			Checks:  []string{"hosted capability is staged before commit", "hosted commit response must be unambiguous"},
			Apply:   apply,
		})
		if err != nil {
			return toolError(err), nil
		}
		return toolResult(envelope), nil
	}
	if dispatcher == nil {
		return toolError(services.ErrUnavailable), nil
	}
	value, callErr := dispatcher.CallHostedCapability(ctx, capability, arguments)
	if callErr != nil {
		return toolError(callErr), nil
	}
	return toolResult(value), nil
}

func addHostedWriteAcknowledgement(schema map[string]any) map[string]any {
	result := make(map[string]any, len(schema)+1)
	for key, value := range schema {
		result[key] = value
	}
	properties := make(map[string]any)
	if existing, ok := result["properties"].(map[string]any); ok {
		for key, value := range existing {
			properties[key] = value
		}
	}
	result["properties"] = properties
	properties["destructive_acknowledged"] = map[string]any{
		"type":        "boolean",
		"description": "Explicitly confirm this staged hosted mutation.",
		"default":     false,
	}
	return result
}

func rawArguments(request *mcp.CallToolRequest) (map[string]any, error) {
	if request == nil || request.Params == nil {
		return nil, fmt.Errorf("request parameters are required")
	}
	arguments := map[string]any{}
	if len(request.Params.Arguments) == 0 {
		return arguments, nil
	}
	if err := json.Unmarshal(request.Params.Arguments, &arguments); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return arguments, nil
}
