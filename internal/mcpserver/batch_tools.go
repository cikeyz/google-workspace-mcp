package mcpserver

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	DefaultBatchMaxCalls    = 32
	DefaultBatchMaxParallel = 8
)

// BatchCall describes one read-only Workspace call. Batch calls deliberately
// use canonical MCP tool names so they share the normal dispatcher and routing
// behavior.
type BatchCall struct {
	ID        string         `json:"id" jsonschema:"stable identifier for this item"`
	Tool      string         `json:"tool" jsonschema:"canonical read-only Google Workspace tool name"`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"arguments for the tool"`
}

type workspaceBatchInput struct {
	Calls       []BatchCall `json:"calls" jsonschema:"up to 32 independent read-only calls"`
	MaxParallel int         `json:"max_parallel,omitempty" jsonschema:"maximum concurrent calls, from 1 to 8"`
}

type workspaceBatchItem struct {
	ID     string             `json:"id"`
	Tool   string             `json:"tool"`
	Result any                `json:"result,omitempty"`
	Error  *toolErrorEnvelope `json:"error,omitempty"`
}

type workspaceBatchOutput struct {
	Items       []workspaceBatchItem `json:"items"`
	Completed   int                  `json:"completed"`
	Failed      int                  `json:"failed"`
	MaxParallel int                  `json:"max_parallel"`
	Requested   int                  `json:"requested"`
	Truncated   bool                 `json:"truncated,omitempty"`
}

// addBatchTool registers the bounded read batch surface. It is intentionally
// separate from the compatibility manifest so existing tool names and counts
// remain stable when the caller opts out of agent ergonomics tools.
func addBatchTool(server *Server) {
	if server == nil || server.MCP == nil || !toolAllowedByProfile(server.Exposure, "google_workspace_batch_read") {
		return
	}
	mcp.AddTool(server.MCP, &mcp.Tool{
		Name:        "google_workspace_batch_read",
		Title:       "Batch Workspace Reads",
		Description: "Run up to 32 independent read-only Workspace tool calls with bounded parallelism. Each item reports its own result or actionable error. Mutations are rejected and should use the normal staged-write flow.",
		Annotations: &mcp.ToolAnnotations{Title: "Batch Workspace Reads", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPointer(false), OpenWorldHint: boolPointer(true)},
		OutputSchema: map[string]any{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type":    "object",
			"properties": map[string]any{
				"items":        map[string]any{"type": "array"},
				"completed":    map[string]any{"type": "integer"},
				"failed":       map[string]any{"type": "integer"},
				"max_parallel": map[string]any{"type": "integer"},
				"requested":    map[string]any{"type": "integer"},
				"truncated":    map[string]any{"type": "boolean"},
			},
			"required":             []string{"items", "completed", "failed", "max_parallel", "requested"},
			"additionalProperties": false,
		},
	}, func(ctx context.Context, request *mcp.CallToolRequest, input workspaceBatchInput) (*mcp.CallToolResult, workspaceBatchOutput, error) {
		ctx, cancel := boundedToolContext(ctx)
		defer cancel()
		maxCalls, profileMaxParallel := batchLimits()
		if len(input.Calls) > maxCalls {
			server.Staged.AuditToolCall("google_workspace_batch_read", "batch", "limit_rejected", false)
			return toolErrorFor("google_workspace_batch_read", fmt.Errorf("batch contains %d calls, but the configured maximum is %d", len(input.Calls), maxCalls)), workspaceBatchOutput{
				Requested:   len(input.Calls),
				MaxParallel: profileMaxParallel,
			}, nil
		}
		if input.MaxParallel < 0 || input.MaxParallel > profileMaxParallel {
			server.Staged.AuditToolCall("google_workspace_batch_read", "validation", "invalid_arguments", false)
			return toolErrorFor("google_workspace_batch_read", fmt.Errorf("max_parallel must be between 1 and %d, or omitted for the default", profileMaxParallel)), workspaceBatchOutput{
				Requested:   len(input.Calls),
				MaxParallel: profileMaxParallel,
			}, nil
		}
		if server.Dispatcher == nil {
			server.Staged.AuditToolCall("google_workspace_batch_read", "dispatcher", "unavailable", false)
			return toolErrorFor("google_workspace_batch_read", services.ErrUnavailable), workspaceBatchOutput{
				Requested:   len(input.Calls),
				MaxParallel: profileMaxParallel,
			}, nil
		}
		output := executeReadBatchWithProgress(ctx, server, input, batchProgressReporter(ctx, request, len(input.Calls)))
		server.Staged.AuditToolCall("google_workspace_batch_read", "batch", "completed", output.Failed == 0)
		return nil, output, nil
	})
}

func batchProgressReporter(ctx context.Context, request *mcp.CallToolRequest, total int) func(done int, tool string) {
	if request == nil || request.Params == nil || request.Session == nil || total <= 0 {
		return nil
	}
	token := request.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	var mu sync.Mutex
	var lastSent time.Time
	lastDone := 0
	return func(done int, tool string) {
		mu.Lock()
		defer mu.Unlock()
		if done <= lastDone {
			return
		}
		now := time.Now()
		if done < total && !lastSent.IsZero() && now.Sub(lastSent) < 250*time.Millisecond {
			return
		}
		lastSent = now
		lastDone = done
		_ = request.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      float64(done),
			Total:         float64(total),
			Message:       fmt.Sprintf("Completed %d/%d (%s)", done, total, tool),
		})
	}
}

func executeReadBatch(ctx context.Context, server *Server, input workspaceBatchInput) workspaceBatchOutput {
	return executeReadBatchWithProgress(ctx, server, input, nil)
}

func executeReadBatchWithProgress(ctx context.Context, server *Server, input workspaceBatchInput, onProgress func(done int, tool string)) workspaceBatchOutput {
	maxCalls, profileMaxParallel := batchLimits()
	maxParallel := input.MaxParallel
	if maxParallel <= 0 || maxParallel > profileMaxParallel {
		maxParallel = profileMaxParallel
	}
	requested := len(input.Calls)
	truncated := requested > maxCalls
	if truncated {
		input.Calls = input.Calls[:maxCalls]
	}
	output := workspaceBatchOutput{Items: make([]workspaceBatchItem, len(input.Calls)), MaxParallel: maxParallel, Requested: requested, Truncated: truncated}
	if len(input.Calls) == 0 {
		return output
	}
	duplicateIDs := make(map[int]bool)
	seenIDs := make(map[string]struct{}, len(input.Calls))
	for index, call := range input.Calls {
		if call.ID == "" {
			continue
		}
		if _, exists := seenIDs[call.ID]; exists {
			duplicateIDs[index] = true
			continue
		}
		seenIDs[call.ID] = struct{}{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	var finished atomic.Int32
	for index, call := range input.Calls {
		index, call := index, call
		wg.Add(1)
		go func() {
			defer func() {
				if onProgress != nil {
					onProgress(int(finished.Add(1)), call.Tool)
				}
				wg.Done()
			}()
			item := workspaceBatchItem{ID: call.ID, Tool: call.Tool}
			if call.ID == "" {
				item.Error = errorEnvelope("", fmt.Errorf("id is required"))
				server.Staged.AuditToolCall(call.Tool, "batch", "invalid_arguments", false)
				output.Items[index] = item
				return
			}
			if duplicateIDs[index] {
				item.Error = errorEnvelope(call.Tool, fmt.Errorf("invalid arguments: id %q is duplicated in the batch; each call needs a unique id", call.ID))
				server.Staged.AuditToolCall(call.Tool, "batch", "invalid_arguments", false)
				output.Items[index] = item
				return
			}
			if call.Tool == "" {
				item.Error = errorEnvelope("", fmt.Errorf("tool is required"))
				server.Staged.AuditToolCall("", "batch", "invalid_arguments", false)
				output.Items[index] = item
				return
			}
			if !batchReadToolKnown(call.Tool) {
				if batchMutationToolKnown(call.Tool) {
					item.Error = errorEnvelope(call.Tool, services.ErrWriteRequiresStage)
					server.Staged.AuditToolCall(call.Tool, "batch", "rejected_mutation", false)
				} else {
					item.Error = errorEnvelope(call.Tool, fmt.Errorf("unknown Workspace tool %q; batch supports known read-only tools only", call.Tool))
					server.Staged.AuditToolCall(call.Tool, "batch", "unknown_tool", false)
				}
				output.Items[index] = item
				return
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				item.Error = errorEnvelope(call.Tool, ctx.Err())
				server.Staged.AuditToolCall(call.Tool, "batch", "cancelled", false)
				output.Items[index] = item
				return
			}
			defer func() { <-sem }()
			schema, known, readOnly := batchToolSchema(server, call.Tool)
			if !known {
				item.Error = errorEnvelope(call.Tool, fmt.Errorf("unknown Workspace tool %q", call.Tool))
				server.Staged.AuditToolCall(call.Tool, "batch", "unknown_tool", false)
				output.Items[index] = item
				return
			}
			if !readOnly {
				item.Error = errorEnvelope(call.Tool, services.ErrWriteRequiresStage)
				server.Staged.AuditToolCall(call.Tool, "batch", "rejected_mutation", false)
				output.Items[index] = item
				return
			}
			if schema == nil {
				item.Error = errorEnvelope(call.Tool, fmt.Errorf("%s: input schema unavailable", call.Tool))
				server.Staged.AuditToolCall(call.Tool, "batch", "schema_unavailable", false)
				output.Items[index] = item
				return
			}
			if err := registry.ValidateInputForTool(descriptorForBatchTool(call.Tool), schema, call.Arguments); err != nil {
				item.Error = errorEnvelope(call.Tool, fmt.Errorf("%s: invalid arguments: %w", call.Tool, err))
				server.Staged.AuditToolCall(call.Tool, "batch", "invalid_arguments", false)
				output.Items[index] = item
				return
			}
			value, err := server.Dispatcher.CallReadOnly(ctx, call.Tool, call.Arguments)
			if err != nil {
				item.Error = errorEnvelope(call.Tool, err)
				server.Staged.AuditToolCall(call.Tool, executionBackendFromError(err), "batch_call_failed", false)
			} else {
				item.Result = value
				server.Staged.AuditToolCall(call.Tool, executionBackend(value), "batch_called", true)
			}
			output.Items[index] = item
		}()
	}
	wg.Wait()
	for _, item := range output.Items {
		if item.Error == nil {
			output.Completed++
		} else {
			output.Failed++
		}
	}
	return output
}

func batchToolSchema(server *Server, name string) (map[string]any, bool, bool) {
	manifest, err := registry.Load()
	if err != nil {
		return nil, false, false
	}
	for _, descriptor := range manifest.LegacyTools {
		if descriptor.Name != name {
			continue
		}
		readOnly := descriptor.Annotations.ReadOnly && descriptor.Mutability != "write" && descriptor.Mutability != "local_write"
		schema := registry.InputSchema(descriptor)
		return schema, true, readOnly
	}
	capability, ok := manifest.HostedCapabilityByName(name)
	if !ok {
		return nil, false, false
	}
	if capability.Mutability == "write" || capability.Mutability == "local_write" {
		return nil, true, false
	}
	if server == nil || server.Dispatcher == nil {
		return nil, true, true
	}
	schema, available := hostedOnlySchema(server.Dispatcher, capability)
	if !available {
		return nil, true, true
	}
	return schema, true, true
}

func descriptorForBatchTool(name string) registry.LegacyTool {
	manifest, err := registry.Load()
	if err != nil {
		return registry.LegacyTool{Name: name}
	}
	descriptor, ok := manifest.ToolByName(name)
	if !ok {
		return registry.LegacyTool{Name: name}
	}
	return descriptor
}

func batchMutationToolKnown(name string) bool {
	manifest, err := registry.Load()
	if err != nil {
		return false
	}
	if descriptor, ok := manifest.ToolByName(name); ok {
		return descriptor.Mutability == "write" || descriptor.Mutability == "local_write"
	}
	capability, ok := manifest.HostedCapabilityByName(name)
	return ok && (capability.Mutability == "write" || capability.Mutability == "local_write")
}

func errorEnvelope(operation string, err error) *toolErrorEnvelope {
	envelope := classifyToolError(operation, err)
	return &envelope
}

func batchLimits() (int, int) {
	maxCalls := positiveEnvInt("GOOGLE_WORKSPACE_MCP_BATCH_MAX_CALLS", DefaultBatchMaxCalls)
	if maxCalls > 256 {
		maxCalls = 256
	}
	maxParallel := positiveEnvInt("GOOGLE_WORKSPACE_MCP_BATCH_MAX_PARALLEL", DefaultBatchMaxParallel)
	if maxParallel > 64 {
		maxParallel = 64
	}
	return maxCalls, maxParallel
}

// batchReadToolKnown reports whether a manifest tool is read-only. It is kept
// available for future validation middleware and tests without changing the
// legacy registry shape.
func batchReadToolKnown(name string) bool {
	manifest, err := registry.Load()
	if err != nil {
		return false
	}
	for _, tool := range manifest.LegacyTools {
		if tool.Name == name {
			return tool.Annotations.ReadOnly && tool.Mutability != "write" && tool.Mutability != "local_write"
		}
	}
	for _, tool := range manifest.HostedBoundary.UniqueHostedOnlyCapabilities {
		if tool.ProposedName == name {
			return tool.Mutability != "write" && tool.Mutability != "local_write"
		}
	}
	return false
}
