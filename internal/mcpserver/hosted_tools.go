package mcpserver

import (
	"context"
	"fmt"
	"strings"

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
		if !toolAllowedByProfile(server.Exposure, capability.ProposedName) {
			continue
		}
		inputSchema, schemaAvailable := hostedOnlySchema(dispatcher, capability)
		title := hostedCapabilityTitle(capability.ProposedName)
		if capability.Mutability == "write" {
			inputSchema = addHostedWriteAcknowledgement(inputSchema)
		}
		annotations := hostedCapabilityAnnotations(title, capability)
		server.MCP.AddTool(&mcp.Tool{
			Name:         capability.ProposedName,
			Title:        title,
			Description:  capability.Notes,
			Annotations:  annotations,
			InputSchema:  inputSchema,
			OutputSchema: hostedOutputSchema(),
		}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return hostedOnlyHandler(ctx, request, server, dispatcher, capability, schemaAvailable, inputSchema)
		})
	}
	return nil
}

func hostedCapabilityAnnotations(title string, capability registry.UniqueHostedCapability) *mcp.ToolAnnotations {
	readOnly := capability.Mutability != "write"
	openWorld := true
	if readOnly {
		destructive := false
		return &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		}
	}
	name := strings.ToLower(strings.TrimSpace(capability.ProposedName))
	destructive := true
	idempotent := false
	for _, additiveToken := range []string{"_create_", "_add_", "_mark_read", "_mark_unread", "_untrash_", "_unmark_"} {
		if name == "google_gmail_create_filter" {
			break
		}
		if strings.Contains(name, additiveToken) {
			destructive = false
			break
		}
	}
	for _, idempotentToken := range []string{"_mark_read", "_mark_unread", "_untrash_", "_unmark_", "_apply_sensitive_"} {
		if strings.Contains(name, idempotentToken) {
			idempotent = true
			break
		}
	}
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		IdempotentHint:  idempotent,
		DestructiveHint: &destructive,
		OpenWorldHint:   &openWorld,
	}
}

func hostedOutputSchema() map[string]any {
	return map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"type":                 "object",
		"additionalProperties": true,
	}
}

func hostedOnlyInputSchema(dispatcher *services.Dispatcher, capability registry.UniqueHostedCapability) map[string]any {
	schema, _ := hostedOnlySchema(dispatcher, capability)
	return schema
}

func hostedOnlySchema(dispatcher *services.Dispatcher, capability registry.UniqueHostedCapability) (map[string]any, bool) {
	static := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "additionalProperties": false, "properties": map[string]any{}}
	if dispatcher == nil || dispatcher.Hosted == nil {
		return static, false
	}
	discovered, ok := dispatcher.Hosted.HostedSchema(capability)
	if !ok || !validObjectInputSchema(discovered) {
		return static, false
	}
	return ensureObjectInputSchema(discovered), true
}

func validObjectInputSchema(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	if schemaType, ok := schema["type"].(string); !ok || schemaType != "object" {
		return false
	}
	if properties, exists := schema["properties"]; exists {
		if _, ok := properties.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func ensureObjectInputSchema(schema map[string]any) map[string]any {
	result := make(map[string]any, len(schema)+2)
	for key, value := range schema {
		result[key] = value
	}
	result["type"] = "object"
	if properties, ok := result["properties"].(map[string]any); ok {
		copied := make(map[string]any, len(properties))
		for key, value := range properties {
			copied[key] = value
		}
		result["properties"] = copied
	} else {
		result["properties"] = map[string]any{}
	}
	// Hosted discovery is an implementation detail. Keep the advertised
	// canonical tool contract closed so fields from a newer or incompatible
	// connector cannot silently reach the backend.
	result["additionalProperties"] = false
	return result
}

func hostedCapabilityTitle(name string) string {
	words := strings.Fields(strings.ReplaceAll(strings.TrimSpace(name), "_", " "))
	for index, word := range words {
		words[index] = strings.ToUpper(word[:1]) + word[1:]
	}
	return strings.Join(words, " ")
}

func hostedOnlyHandler(ctx context.Context, request *mcp.CallToolRequest, server *Server, dispatcher *services.Dispatcher, capability registry.UniqueHostedCapability, schemaAvailable bool, inputSchema map[string]any) (result *mcp.CallToolResult, err error) {
	ctx, cancel := boundedToolContext(ctx)
	defer cancel()
	defer recoverToolPanic(capability.ProposedName, &result, &err)
	arguments, err := rawArguments(request)
	if err != nil {
		server.Staged.AuditToolCall(capability.ProposedName, "validation", "invalid_arguments", false)
		return toolErrorFor(capability.ProposedName, fmt.Errorf("%s: %w", capability.ProposedName, err)), nil
	}
	if !schemaAvailable {
		server.Staged.AuditToolCall(capability.ProposedName, "validation", "schema_unavailable", false)
		return toolErrorFor(capability.ProposedName, fmt.Errorf("%s: hosted schema unavailable; enable hosted schema discovery before calling this tool", capability.ProposedName)), nil
	}
	if err := registry.ValidateInput(inputSchema, arguments); err != nil {
		server.Staged.AuditToolCall(capability.ProposedName, "validation", "invalid_arguments", false)
		return toolErrorFor(capability.ProposedName, fmt.Errorf("%s: invalid arguments: %w", capability.ProposedName, err)), nil
	}
	if capability.Mutability == "write" {
		idempotencyKey, idempotencyErr := mutationIdempotencyKey(request, arguments)
		if idempotencyErr != nil {
			server.Staged.AuditToolCall(capability.ProposedName, "validation", "invalid_arguments", false)
			return toolErrorFor(capability.ProposedName, idempotencyErr), nil
		}
		acknowledged, _ := arguments["destructive_acknowledged"].(bool)
		if !acknowledged {
			server.Staged.AuditToolCall(capability.ProposedName, "validation", "approval_required", false)
			return toolErrorFor(capability.ProposedName, fmt.Errorf("%s requires destructive_acknowledged=true before staging", capability.ProposedName)), nil
		}
		if dispatcher == nil || dispatcher.Hosted == nil {
			server.Staged.AuditToolCall(capability.ProposedName, "hosted_mcp", "unavailable", false)
			return toolErrorFor(capability.ProposedName, services.ErrUnavailable), nil
		}
		applyArguments := make(map[string]any, len(arguments))
		for key, value := range arguments {
			if key != "destructive_acknowledged" && key != "idempotency_key" {
				applyArguments[key] = value
			}
		}
		apply := func(applyCtx context.Context) (any, error) {
			return dispatcher.CallHostedCapability(applyCtx, capability, applyArguments)
		}
		envelope, err := server.Staged.Stage(staging.Operation{
			Tool:           capability.ProposedName,
			Args:           arguments,
			Preview:        map[string]any{"tool": capability.ProposedName, "arguments": arguments},
			Checks:         []string{"hosted capability is staged before commit", "hosted commit response must be unambiguous"},
			Risk:           "high",
			Owner:          requestOwner(request),
			IdempotencyKey: idempotencyKey,
			Apply:          apply,
		})
		if err != nil {
			server.Staged.AuditToolCall(capability.ProposedName, "staging", "stage_failed", false)
			return toolErrorFor(capability.ProposedName, err), nil
		}
		server.Staged.AuditToolCall(capability.ProposedName, "staging", "staged", true)
		return toolResultWithSchema(capability.ProposedName, hostedOutputSchema(), envelope), nil
	}
	if dispatcher == nil {
		server.Staged.AuditToolCall(capability.ProposedName, "hosted_mcp", "unavailable", false)
		return toolErrorFor(capability.ProposedName, services.ErrUnavailable), nil
	}
	value, callErr := dispatcher.CallHostedCapability(ctx, capability, arguments)
	if callErr != nil {
		server.Staged.AuditToolCall(capability.ProposedName, "hosted_mcp", "call_failed", false)
		return toolErrorFor(capability.ProposedName, callErr), nil
	}
	server.Staged.AuditToolCall(capability.ProposedName, "hosted_mcp", "called", true)
	return toolResultWithSchema(capability.ProposedName, hostedOutputSchema(), value), nil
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
	properties["idempotency_key"] = map[string]any{
		"type":        "string",
		"description": "Optional caller-supplied key for safe mutation retries. Reusing a key for the same caller returns a duplicate error instead of staging a second mutation.",
		"minLength":   1,
		"maxLength":   200,
	}
	return result
}

func rawArguments(request *mcp.CallToolRequest) (map[string]any, error) {
	if request == nil || request.Params == nil {
		return nil, fmt.Errorf("request parameters are required")
	}
	return decodeObjectArguments(request.Params.Arguments)
}
