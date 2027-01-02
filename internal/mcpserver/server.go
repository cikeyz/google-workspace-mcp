package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/auth"
	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/cikeyz/google-workspace-mcp/internal/state"
	"github.com/cikeyz/google-workspace-mcp/internal/version"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var Version = version.Value

type Server struct {
	MCP             *mcp.Server
	Staged          *staging.Manager
	Dispatcher      *services.Dispatcher
	Exposure        ExposureProfile
	AuthError       string
	AuthCheck       func(context.Context) error
	InitError       error
	daemonMode      bool
	telemetryOnce   sync.Once
	telemetry       *daemonTelemetry
	fileTicketsOnce sync.Once
	fileTickets     *fileTicketStore
}

func (s *Server) daemonTelemetry() *daemonTelemetry {
	s.telemetryOnce.Do(func() {
		s.telemetry = newDaemonTelemetryFromEnv()
		if s.telemetry != nil && s.MCP != nil {
			s.telemetry.install(s.MCP)
		}
	})
	return s.telemetry
}

func New() *Server {
	dispatcher, authErr, authCheck := defaultDispatcher()
	paths := state.Resolve(os.Args[0])
	server := NewWithManagerAndDispatcher(staging.NewWithAudit(staging.DefaultTTL, staging.DefaultCapacity, paths.AuditLog), dispatcher, authErr)
	server.AuthCheck = authCheck
	return server
}

func NewWithManager(manager *staging.Manager) *Server {
	dispatcher, authErr, authCheck := defaultDispatcher()
	server := NewWithManagerAndDispatcher(manager, dispatcher, authErr)
	server.AuthCheck = authCheck
	return server
}

func NewWithManagerAndDispatcher(manager *staging.Manager, dispatcher *services.Dispatcher, authErr error) *Server {
	if manager == nil {
		manager = staging.New(staging.DefaultTTL, staging.DefaultCapacity)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	icons := serverIcons(logger)
	mcpServer := mcp.NewServer(
		&mcp.Implementation{
			Name:        "google-workspace",
			Title:       "Google Workspace",
			Description: "Google Workspace MCP server across Gmail, Drive, Docs, Sheets, Slides, Calendar, Chat, Meet, Forms, Contacts, and Tasks. Reads run immediately; mutations stage for review and commit.",
			Version:     Version,
			WebsiteURL:  serverWebsiteURL,
			Icons:       icons,
		},
		&mcp.ServerOptions{
			Instructions:      "Google Workspace MCP server covering Gmail, Drive, Docs, Sheets, Slides, Calendar, Chat, Meet, Forms, Contacts, and Tasks. Reads run immediately (use google_workspace_batch_read for parallel reads). Mutations never apply directly: stage first, review with google_write_list_staged, approve with google_write_approve if required, then apply with google_write_commit or discard with google_write_cancel.",
			Logger:            logger,
			PageSize:          500,
			CompletionHandler: completionHandler,
		},
	)
	server := &Server{MCP: mcpServer, Staged: manager, Dispatcher: dispatcher, Exposure: CurrentExposureProfile()}
	if strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_APPROVAL_MODE")) != "" {
		manager.SetApprovalPolicy(staging.ApprovalPolicyFromEnv())
	}
	if dispatcher != nil {
		if dispatcher.Uploads == nil {
			dispatcher.Uploads = services.NewUploadStore(filepath.Join(state.Resolve(os.Args[0]).Home, "uploads"))
		}
		if manager.HasDurableStore() {
			if activeIDs, err := manager.ActiveOperationIDs(); err == nil {
				dispatcher.Uploads.Reconcile(activeIDs)
			}
		} else {
			// In-memory or unreadable managers only purge expired unbound blobs,
			// never deleting bound blobs owned by durable staged operations.
			dispatcher.Uploads.Reconcile(nil)
		}
		manager.SetOnRemove(func(op staging.Operation) {
			cleanupStagedUploadBlob(dispatcher, op)
		})
		manager.SetRehydrator(func(ctx context.Context, op staging.Operation) (func(context.Context) (any, error), func(context.Context) error, error) {
			if manifest, mErr := registry.Load(); mErr == nil {
				for _, capability := range manifest.HostedBoundary.UniqueHostedOnlyCapabilities {
					if capability.ProposedName == op.Tool {
						capCopy := capability
						applyArgs := make(map[string]any, len(op.Args))
						for key, value := range op.Args {
							if key != "destructive_acknowledged" && key != "idempotency_key" {
								applyArgs[key] = value
							}
						}
						apply := func(applyCtx context.Context) (any, error) {
							return dispatcher.CallHostedCapability(applyCtx, capCopy, applyArgs)
						}
						return apply, nil, nil
					}
				}
			}
			args := make(map[string]any, len(op.Args))
			for key, value := range op.Args {
				args[key] = value
			}
			if op.Owner != "" {
				if rawSource, _ := args["source"].(string); services.IsUploadURI(rawSource) {
					args["__upload_owner"] = op.Owner
				}
			}
			revalidate, _, err := dispatcher.BuildRehydratedRevalidator(ctx, op.Tool, args)
			if err != nil {
				return nil, nil, err
			}
			apply := func(applyCtx context.Context) (any, error) {
				return dispatcher.Apply(applyCtx, op.Tool, args)
			}
			return apply, revalidate, nil
		})
	}
	if authErr != nil {
		server.AuthError = authErr.Error()
	}
	addStagingTools(server)
	addPrompts(mcpServer, icons)
	addResources(server, icons)
	if err := addManifestTools(server, dispatcher); err != nil {
		logger.Error("registering compatibility manifest", "error", err)
		server.InitError = fmt.Errorf("register compatibility manifest: %w", err)
	}
	if err := addHostedOnlyTools(server, dispatcher); err != nil {
		logger.Error("registering hosted-only tools", "error", err)
		if server.InitError == nil {
			server.InitError = fmt.Errorf("register hosted-only tools: %w", err)
		}
	}
	addBatchTool(server)
	return server
}

func defaultDispatcher() (*services.Dispatcher, error, func(context.Context) error) {
	paths := state.Resolve(os.Args[0])
	source, err := auth.LoadTokenSource(context.Background(), paths)
	if err != nil {
		return nil, err, nil
	}
	httpClient := auth.HTTPClient(context.Background(), source)
	client := googleapi.New(httpClient)
	client.UserAgent = "google-workspace-mcp-go/" + Version
	hostedRouter := services.NewHostedRouter(httpClient, nil)
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_SCHEMA_DISCOVERY")), "false") {
		discoveryCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = hostedRouter.DiscoverSchemas(discoveryCtx)
		cancel()
	}
	dispatcher := services.NewWithHosted(client, hostedRouter)
	dispatcher.Uploads = services.NewUploadStore(filepath.Join(paths.Home, "uploads"))
	dispatcher.RequireUploadRoot = true
	return dispatcher, nil, func(ctx context.Context) error {
		_, err := source.Token()
		return err
	}
}

type emptyInput struct{}

type operationIDInput struct {
	OperationID string `json:"operation_id" jsonschema:"the operation ID returned by a staged write"`
}

type stagedListResult struct {
	Result []staging.ListedOperation `json:"result"`
}

func addStagingTools(server *Server) {
	mcp.AddTool(server.MCP, &mcp.Tool{
		Name:        "google_write_list_staged",
		Title:       "List Staged Writes",
		Description: "List staged Google Workspace writes belonging to this MCP caller in review order. Unbound stateless callers receive an empty list to avoid exposing another caller's pending mutations.",
		Annotations: &mcp.ToolAnnotations{Title: "List Staged Writes", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPointer(false), OpenWorldHint: boolPointer(false)},
		OutputSchema: resultEnvelopeSchema(map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "object"},
		}),
	}, func(_ context.Context, request *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, stagedListResult, error) {
		server.Staged.AuditToolCall("google_write_list_staged", "staging", "listed", true)
		owner := requestOwner(request)
		if owner == "" {
			return nil, stagedListResult{Result: []staging.ListedOperation{}}, nil
		}
		return nil, stagedListResult{Result: server.Staged.List(owner).Operations}, nil
	})

	mcp.AddTool(server.MCP, &mcp.Tool{
		Name:         "google_write_cancel",
		Title:        "Cancel Staged Write",
		Description:  "Discard a staged Google Workspace write without applying anything.",
		Annotations:  &mcp.ToolAnnotations{Title: "Cancel Staged Write", ReadOnlyHint: false, IdempotentHint: true, DestructiveHint: boolPointer(true), OpenWorldHint: boolPointer(false)},
		OutputSchema: map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object"},
	}, func(_ context.Context, request *mcp.CallToolRequest, input operationIDInput) (*mcp.CallToolResult, staging.CancelEnvelope, error) {
		result, err := server.Staged.CancelAs(input.OperationID, requestOwner(request))
		server.Staged.AuditToolCall("google_write_cancel", "staging", map[bool]string{true: "cancelled", false: "cancel_failed"}[err == nil], err == nil)
		return nil, result, err
	})

	mcp.AddTool(server.MCP, &mcp.Tool{
		Name:         "google_write_commit",
		Title:        "Commit Staged Write",
		Description:  "Apply one staged Google Workspace write. Unsupported operations return an explicit structured result.",
		Annotations:  &mcp.ToolAnnotations{Title: "Commit Staged Write", ReadOnlyHint: false, IdempotentHint: false, DestructiveHint: boolPointer(true), OpenWorldHint: boolPointer(true)},
		OutputSchema: map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object"},
	}, func(ctx context.Context, request *mcp.CallToolRequest, input operationIDInput) (*mcp.CallToolResult, staging.CommitEnvelope, error) {
		result, err := server.Staged.CommitAs(ctx, input.OperationID, requestOwner(request))
		server.Staged.AuditToolCall("google_write_commit", "staging", map[bool]string{true: "committed", false: "commit_failed"}[err == nil && result.Error == ""], err == nil && result.Error == "")
		if err != nil {
			return toolErrorFor("google_write_commit", err), result, nil
		}
		if result.Error != "" {
			return toolErrorFor("google_write_commit", errors.New(result.Error)), result, nil
		}
		return nil, result, err
	})

	mcp.AddTool(server.MCP, &mcp.Tool{
		Name:         "google_write_approve",
		Title:        "Approve Staged Write",
		Description:  "Grant approval to a staged write when the configured policy requires it.",
		Annotations:  &mcp.ToolAnnotations{Title: "Approve Staged Write", ReadOnlyHint: false, IdempotentHint: true, DestructiveHint: boolPointer(false), OpenWorldHint: boolPointer(false)},
		OutputSchema: map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object"},
	}, func(_ context.Context, request *mcp.CallToolRequest, input operationIDInput) (*mcp.CallToolResult, staging.StageEnvelope, error) {
		result, err := server.Staged.Approve(input.OperationID, requestOwner(request))
		server.Staged.AuditToolCall("google_write_approve", "staging", map[bool]string{true: "approved", false: "approval_failed"}[err == nil], err == nil)
		if err != nil {
			return toolErrorFor("google_write_approve", err), staging.StageEnvelope{}, nil
		}
		return nil, result, nil
	})
}

func addPrompts(server *mcp.Server, icons []mcp.Icon) {
	triageDesc := "Rank unread mail and propose next actions."
	server.AddPrompt(&mcp.Prompt{
		Name:        "triage_inbox",
		Title:       "Triage inbox",
		Description: triageDesc,
		Icons:       icons,
		Arguments: []*mcp.PromptArgument{
			{Name: "time_window", Title: "Time window", Description: "A Gmail newer_than window such as 7d.", Required: true},
			{Name: "max_items", Title: "Max items", Description: "Maximum candidate messages.", Required: false},
		},
	}, promptTextWithDescription(triageDesc, triageInboxPrompt))

	briefDesc := "Build a brief for one meeting."
	server.AddPrompt(&mcp.Prompt{
		Name:        "prep_meeting_brief",
		Title:       "Prep meeting brief",
		Description: briefDesc,
		Icons:       icons,
		Arguments: []*mcp.PromptArgument{
			{Name: "event_id", Title: "Event ID", Description: "A calendar event ID.", Required: false},
			{Name: "query", Title: "Search query", Description: "A calendar search query when event_id is empty.", Required: false},
		},
	}, promptTextWithDescription(briefDesc, prepMeetingBriefPrompt))

	summarizeDesc := "Summarize a Gmail thread."
	server.AddPrompt(&mcp.Prompt{
		Name:        "summarize_thread",
		Title:       "Summarize thread",
		Description: summarizeDesc,
		Icons:       icons,
		Arguments: []*mcp.PromptArgument{
			{Name: "thread_id", Title: "Thread ID", Description: "The Gmail thread ID.", Required: true},
			{Name: "detail", Title: "Detail level", Description: "short or full.", Required: false},
		},
	}, promptTextWithDescription(summarizeDesc, summarizeThreadPrompt))

	findDesc := "Search Workspace surfaces and merge results."
	server.AddPrompt(&mcp.Prompt{
		Name:        "find_anything",
		Title:       "Find anything",
		Description: findDesc,
		Icons:       icons,
		Arguments: []*mcp.PromptArgument{
			{Name: "query", Title: "Search query", Description: "The topic to find.", Required: true},
			{Name: "surfaces", Title: "Workspace surfaces", Description: "Workspace surfaces or all.", Required: false},
		},
	}, promptTextWithDescription(findDesc, findAnythingPrompt))
}

func promptText(build func(map[string]string) string) mcp.PromptHandler {
	return promptTextWithDescription("", build)
}

func promptTextWithDescription(description string, build func(map[string]string) string) mcp.PromptHandler {
	return func(_ context.Context, request *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		if request == nil || request.Params == nil {
			return nil, errors.New("prompt request is required")
		}
		return &mcp.GetPromptResult{
			Description: description,
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: build(request.Params.Arguments)},
			}},
		}, nil
	}
}

func triageInboxPrompt(args map[string]string) string {
	window := args["time_window"]
	maxItems := args["max_items"]
	if maxItems == "" {
		maxItems = "25"
	}
	return fmt.Sprintf(
		"Rank the user's unread mail from the last %s into three buckets: act (needs a reply or decision), waiting (blocked on someone else), fyi (no action). Steps: 1) call google_gmail_search with query like 'is:unread newer_than:%s' and max_results=%s; 2) call google_gmail_thread_get per candidate for context; 3) for act items propose the reply inline and stage follow-ups with google_tasks_create or google_calendar_create (stage only, never commit without the user reviewing). Output: one line per mail (sender, subject, bucket, one-line why) then proposed next actions.",
		window, window, maxItems,
	)
}

func prepMeetingBriefPrompt(args map[string]string) string {
	return fmt.Sprintf(
		"Build a meeting brief. Steps: 1) get the event with google_calendar_get(event_id=%q) or find it via google_calendar_list with q=%q; 2) resolve each attendee with google_people_search_contacts; 3) pull context with google_gmail_search 'from:<attendee>' and google_drive_search on the meeting topic; 4) check conflicts with google_calendar_freebusy around the event. Output: attendees + roles, 3-5 context bullets with sources, open questions, suggested prep. Do not stage or commit anything.",
		args["event_id"], args["query"],
	)
}

func summarizeThreadPrompt(args map[string]string) string {
	detail := args["detail"]
	if detail == "" {
		detail = "short"
	}
	return fmt.Sprintf(
		"Summarize Gmail thread %s at detail level %s (short = 5 lines max, full = per-participant positions). Steps: 1) call google_gmail_thread_get for structure; 2) call google_gmail_get only for messages whose snippet is insufficient; 3) report decisions made, open questions, and who owes what to whom. Read-only: change nothing.",
		args["thread_id"], detail,
	)
}

func findAnythingPrompt(args map[string]string) string {
	surfaces := args["surfaces"]
	if surfaces == "" {
		surfaces = "all"
	}
	return fmt.Sprintf(
		"Find everything about %q (surfaces: %s). Steps: call google_universal_search with the query (restrict sources if surfaces names any), or fan out manually with google_gmail_search, google_drive_search, google_calendar_list(q=...), and google_people_search_contacts in parallel when a source needs special args. Merge by ID, rank by recency, cite which surface each hit came from. Read-only.",
		args["query"], surfaces,
	)
}

// Run serves one MCP session over caller-provided streams. Tests use this
// method with an IOTransport while production uses RunStdio.
func (s *Server) Run(ctx context.Context, reader io.ReadCloser, writer io.WriteCloser) error {
	if reader == nil || writer == nil {
		return errors.New("stdio reader and writer are required")
	}
	if s.InitError != nil {
		return s.InitError
	}
	return s.MCP.Run(ctx, &mcp.IOTransport{Reader: reader, Writer: writer})
}

func (s *Server) RunStdio(ctx context.Context) error {
	if s.InitError != nil {
		return s.InitError
	}
	return s.MCP.Run(ctx, &mcp.StdioTransport{})
}
