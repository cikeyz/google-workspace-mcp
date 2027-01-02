package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
)

// HostedRouter maps canonical legacy tool names to Google's hosted MCP
// products. It never decides whether a failed request may fall back. That
// decision stays in Dispatcher, where the local REST handler is available.
type HostedRouter struct {
	clients     map[string]*hosted.Client
	descriptors map[string]registry.LegacyTool
	schemaMu    sync.RWMutex
	schemas     map[string]map[string]map[string]any
	policy      HostedPolicy
	callSlots   chan struct{}
	circuitMu   sync.Mutex
	circuits    map[string]hostedCircuit
}

type HostedPolicy struct {
	MaxRetries             int
	AllowQuotaRESTFallback bool
	MaxConcurrent          int
	CircuitThreshold       int
	CircuitCooldown        time.Duration
}

type hostedCircuit struct {
	failures int
	openedAt time.Time
}

var ErrHostedCircuitOpen = fmt.Errorf("hosted MCP circuit breaker is open")

// NewHostedRouter builds clients from the checked-in product endpoints. The
// self endpoint is preferred for user-level access unless the operator selects
// the full v1 endpoint with GOOGLE_WORKSPACE_MCP_HOSTED_MODE=v1.
func NewHostedRouter(httpClient *http.Client, manifest *registry.Manifest) *HostedRouter {
	if manifest == nil {
		manifest, _ = registry.Load()
	}
	router := &HostedRouter{
		clients:     make(map[string]*hosted.Client),
		descriptors: make(map[string]registry.LegacyTool),
		schemas:     make(map[string]map[string]map[string]any),
		circuits:    make(map[string]hostedCircuit),
		policy: HostedPolicy{
			MaxRetries:             2,
			AllowQuotaRESTFallback: strings.EqualFold(os.Getenv("GOOGLE_WORKSPACE_MCP_QUOTA_REST_FALLBACK"), "true"),
			MaxConcurrent:          positiveEnvInt("GOOGLE_WORKSPACE_MCP_HOSTED_MAX_CONCURRENCY", 16),
			CircuitThreshold:       positiveEnvInt("GOOGLE_WORKSPACE_MCP_HOSTED_CIRCUIT_THRESHOLD", 3),
			CircuitCooldown:        durationEnv("GOOGLE_WORKSPACE_MCP_HOSTED_CIRCUIT_COOLDOWN", 15*time.Second),
		},
	}
	if router.policy.MaxConcurrent > 128 {
		router.policy.MaxConcurrent = 128
	}
	if router.policy.CircuitThreshold > 20 {
		router.policy.CircuitThreshold = 20
	}
	router.callSlots = make(chan struct{}, router.policy.MaxConcurrent)
	if manifest == nil || strings.EqualFold(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_DISABLE"), "true") {
		return router
	}
	for _, descriptor := range manifest.LegacyTools {
		router.descriptors[descriptor.Name] = descriptor
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_MODE")))
	for _, product := range manifest.HostedBoundary.GAProducts {
		if product.V1Endpoint != "" {
			router.clients[product.Product+"/mcp/v1"] = hosted.NewClient(product.V1Endpoint, hosted.WithHTTPClient(httpClient))
		}
		if mode != "v1" && product.V1SelfEndpoint != nil && *product.V1SelfEndpoint != "" {
			router.clients[product.Product+"/mcp/v1self"] = hosted.NewClient(*product.V1SelfEndpoint, hosted.WithHTTPClient(httpClient))
		}
	}
	return router
}

// DiscoverSchemas refreshes the hosted tools/list cache. Static manifest
// schemas remain authoritative when a product is unavailable or returns an
// invalid descriptor. The cache is keyed by product endpoint and upstream
// tool, so /mcp/v1 and /mcp/v1self can evolve independently.
func (r *HostedRouter) DiscoverSchemas(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var wg sync.WaitGroup
	var errorMu sync.Mutex
	var firstErr error
	for endpoint, client := range r.clients {
		endpoint, client := endpoint, client
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := r.callClient(ctx, client, "tools/list", nil)
			if err != nil {
				errorMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errorMu.Unlock()
				return
			}
			var result struct {
				Tools []hosted.ToolSchema `json:"tools"`
			}
			if len(response.Result) == 0 {
				errorMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("hosted MCP tools/list returned an empty result for %s", endpoint)
				}
				errorMu.Unlock()
				return
			}
			if err := json.Unmarshal(response.Result, &result); err != nil {
				errorMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("decode hosted MCP tools/list for %s: %w", endpoint, err)
				}
				errorMu.Unlock()
				return
			}
			productSchemas := make(map[string]map[string]any, len(result.Tools))
			for _, tool := range result.Tools {
				if strings.TrimSpace(tool.Name) == "" || len(tool.InputSchema) == 0 {
					continue
				}
				productSchemas[tool.Name] = cloneSchema(tool.InputSchema)
			}
			if len(productSchemas) > 0 {
				r.schemaMu.Lock()
				r.schemas[endpoint] = productSchemas
				r.schemaMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// Schema returns a discovered schema for a canonical legacy tool when one of
// its hosted equivalents has published a compatible descriptor.
func (r *HostedRouter) Schema(name string) (map[string]any, bool) {
	if r == nil {
		return nil, false
	}
	descriptor, ok := r.descriptors[name]
	if !ok {
		return nil, false
	}
	for _, equivalent := range descriptor.Routing.HostedEquivalents {
		for _, endpoint := range equivalent.Endpoints {
			r.schemaMu.RLock()
			if schemas, ok := r.schemas[equivalent.Product+endpoint]; ok {
				if schema, ok := schemas[equivalent.Tool]; ok {
					result := cloneSchema(schema)
					r.schemaMu.RUnlock()
					return result, true
				}
			}
			r.schemaMu.RUnlock()
		}
	}
	return nil, false
}

// HostedSchema returns a discovered schema for a hosted-only capability.
func (r *HostedRouter) HostedSchema(capability registry.UniqueHostedCapability) (map[string]any, bool) {
	if r == nil {
		return nil, false
	}
	for _, endpoint := range capability.Endpoints {
		r.schemaMu.RLock()
		if schemas, ok := r.schemas[capability.Product+endpoint]; ok {
			if schema, ok := schemas[capability.UpstreamTool]; ok {
				result := cloneSchema(schema)
				r.schemaMu.RUnlock()
				return result, true
			}
		}
		r.schemaMu.RUnlock()
	}
	return nil, false
}

func cloneSchema(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	out := make(map[string]any, len(input))
	for k, v := range input {
		out[k] = cloneSchemaValue(v)
	}
	return out
}

func cloneSchemaValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return cloneSchema(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneSchemaValue(item)
		}
		return out
	case []string:
		return append([]string(nil), typed...)
	default:
		return v
	}
}

func (r *HostedRouter) Descriptor(name string) (registry.LegacyTool, bool) {
	if r == nil {
		return registry.LegacyTool{}, false
	}
	descriptor, ok := r.descriptors[name]
	return descriptor, ok && len(descriptor.Routing.HostedEquivalents) > 0
}

func (r *HostedRouter) Policy() HostedPolicy {
	if r == nil {
		return HostedPolicy{}
	}
	return r.policy
}

func (r *HostedRouter) Call(ctx context.Context, descriptor registry.LegacyTool, args map[string]any) (any, bool, error) {
	return r.call(ctx, descriptor, args, false)
}

// CallWrite invokes a hosted mutation during an already-authorized staged
// commit. It deliberately performs no retry or local fallback. The staging
// manager keeps the operation available when the response is ambiguous.
func (r *HostedRouter) CallWrite(ctx context.Context, descriptor registry.LegacyTool, args map[string]any) (any, bool, error) {
	return r.callWithTranslation(ctx, descriptor, args, true, true)
}

func (r *HostedRouter) call(ctx context.Context, descriptor registry.LegacyTool, args map[string]any, allowWrite bool) (any, bool, error) {
	return r.callWithTranslation(ctx, descriptor, args, allowWrite, false)
}

func (r *HostedRouter) callWithTranslation(ctx context.Context, descriptor registry.LegacyTool, args map[string]any, allowWrite, alreadyTranslated bool) (any, bool, error) {
	if r == nil || len(descriptor.Routing.HostedEquivalents) == 0 {
		return nil, false, nil
	}
	if !allowWrite && (descriptor.Mutability == "write" || descriptor.Mutability == "local_write") {
		return nil, true, ErrWriteRequiresStage
	}
	for _, equivalent := range descriptor.Routing.HostedEquivalents {
		client, ok := r.clientFor(equivalent)
		if !ok || client == nil {
			continue
		}
		hostedArgs := args
		if !alreadyTranslated {
			var supported bool
			hostedArgs, supported = hostedReadArgs(descriptor.Name, equivalent.Tool, args)
			if !supported {
				continue
			}
		}
		response, err := r.callClient(ctx, client, "tools/call", map[string]any{
			"name":      equivalent.Tool,
			"arguments": hostedArgs,
		})
		if err != nil {
			return nil, true, err
		}
		var result any
		if len(response.Result) == 0 {
			return map[string]any{"provenance": response.Provenance}, true, nil
		}
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return nil, true, err
		}
		if failed, message := hostedCallFailed(result); failed {
			return nil, true, fmt.Errorf("hosted MCP tool %s failed: %s", equivalent.Tool, message)
		}
		return attachHostedProvenance(result, response.Provenance), true, nil
	}
	return nil, false, nil
}

// hostedReadArgs translates the legacy snake_case contract into the hosted
// Google Workspace MCP contract. Keep this explicit at the boundary so local
// callers retain their stable v2 names while hosted schemas receive camelCase
// names and product-specific pagination fields.
func hostedReadArgs(legacyName, hostedName string, args map[string]any) (map[string]any, bool) {
	allowed, ok := hostedReadArgumentAllowlist[legacyName]
	if !ok {
		return nil, false
	}
	result := make(map[string]any, len(args))
	for key, value := range args {
		if value == nil {
			continue
		}
		if !allowed[key] {
			return nil, false
		}
		name := strings.TrimSuffix(camelCase(key), "_")
		result[name] = value
	}
	if value, ok := args["range_"]; ok {
		result["range"] = value
	}
	if value, ok := args["spreadsheet_id"]; ok {
		result["spreadsheetId"] = value
		delete(result, "spreadsheet_id")
	}
	if value, ok := args["file_id"]; ok {
		result["fileId"] = value
		delete(result, "file_id")
	}
	if value, ok := args["calendar_id"]; ok {
		result["calendarId"] = value
		delete(result, "calendar_id")
	}
	if value, ok := args["event_id"]; ok {
		result["eventId"] = value
		delete(result, "event_id")
	}
	if value, ok := args["page_token"]; ok {
		result["pageToken"] = value
		delete(result, "page_token")
	}
	if value, ok := args["max_results"]; ok {
		// Google hosted connectors use pageSize for list/search tools. People
		// search_contacts is the exception and publishes maxResults.
		result["pageSize"] = value
		delete(result, "maxResults")
		if legacyName == "google_people_search_contacts" {
			result["maxResults"] = value
			delete(result, "pageSize")
		}
		delete(result, "max_results")
	}
	switch legacyName {
	case "google_drive_recent":
		if value, ok := args["order"]; ok {
			result["orderBy"] = value
			delete(result, "order")
		}
	case "google_drive_revisions":
		// Hosted list_file_revisions currently accepts only fileId. Preserve
		// pagination semantics by using local REST when legacy paging is used.
		if _, ok := args["max_results"]; ok {
			return nil, false
		}
		if _, ok := args["page_token"]; ok {
			return nil, false
		}
	case "google_sheets_metadata":
		if value, ok := args["include_grid_data"]; ok {
			result["includeGridData"] = value
			delete(result, "include_grid_data")
		}
	case "google_calendar_list", "google_calendar_search_events":
		if legacyName == "google_calendar_list" {
			// The hosted list_events schema currently publishes only its
			// pagination fields. Calendar windows, query text, calendar scope,
			// and timezone are supported by the local REST contract, so keep
			// those calls local instead of sending unknown hosted fields.
			for _, key := range []string{"start", "end", "q", "calendar_id", "time_zone"} {
				if _, ok := args[key]; ok {
					return nil, false
				}
			}
		}
		if legacyName == "google_calendar_search_events" {
			if _, ok := args["start"]; ok {
				return nil, false
			}
			if _, ok := args["end"]; ok {
				return nil, false
			}
			if _, ok := args["calendar_id"]; ok {
				return nil, false
			}
			if value, ok := args["q"]; ok {
				result["query"] = value
				delete(result, "q")
			}
		}
		if value, ok := args["start"]; ok {
			result["timeMin"] = value
			delete(result, "start")
		}
		if value, ok := args["end"]; ok {
			result["timeMax"] = value
			delete(result, "end")
		}
	case "google_tasks_list":
		// Hosted Tasks uses a structured filter. The legacy contract's date
		// bounds and show_hidden flag have no equivalent, so keep those calls
		// on the local REST path instead of sending invalid fields upstream.
		if _, ok := args["show_hidden"]; ok {
			return nil, false
		}
		if _, ok := args["due_min"]; ok {
			return nil, false
		}
		if _, ok := args["due_max"]; ok {
			return nil, false
		}
		filter := map[string]any{}
		if value, ok := args["tasklist_id"]; ok {
			id, ok := value.(string)
			if !ok {
				return nil, false
			}
			if id == "@default" {
				id = "~default"
			}
			filter["taskListId"] = id
			delete(result, "tasklistId")
		}
		if value, ok := args["show_completed"]; ok && value != nil {
			completed, ok := value.(bool)
			if !ok {
				return nil, false
			}
			if completed {
				filter["state"] = "ALL"
			} else {
				filter["state"] = "UNCOMPLETED"
			}
			delete(result, "showCompleted")
		}
		if value, ok := args["show_deleted"]; ok && value != nil {
			deleted, ok := value.(bool)
			if !ok {
				return nil, false
			}
			filter["includeDeleted"] = deleted
			delete(result, "showDeleted")
		}
		if len(filter) > 0 {
			result["filter"] = filter
		}
	case "google_tasks_get":
		// Hosted get_task identifies the task globally and does not accept the
		// legacy task-list field.
		delete(result, "tasklistId")
	case "google_chat_messages":
		if value, ok := args["space_name"]; ok {
			result["conversationId"] = value
			delete(result, "spaceName")
		}
	case "google_chat_search_conversations":
		if value, ok := args["query"]; ok {
			result["spaceNameQuery"] = value
			delete(result, "query")
		}
	}
	return result, true
}

// hostedReadArgumentAllowlist names the legacy arguments whose semantics are
// representable by the corresponding hosted tool. Local-only presentation,
// slicing, and safety flags deliberately keep the request on the REST path.
var hostedReadArgumentAllowlist = map[string]map[string]bool{
	"google_sheets_metadata":           allowArgs("spreadsheet_id", "ranges", "include_grid_data", "fields"),
	"google_sheets_read":               allowArgs("spreadsheet_id", "range_", "major_dimension", "value_render_option", "date_time_render_option"),
	"google_drive_get":                 allowArgs("file_id"),
	"google_drive_permissions":         allowArgs("file_id"),
	"google_drive_recent":              allowArgs("max_results", "order", "page_token", "drive_id"),
	"google_drive_revisions":           allowArgs("file_id", "max_results", "page_token"),
	"google_drive_search":              allowArgs("query", "max_results", "page_token", "drive_id"),
	"google_drive_shared_drives":       allowArgs("max_results", "page_token"),
	"google_gmail_get":                 allowArgs("message_id"),
	"google_gmail_labels_list":         allowArgs(),
	"google_gmail_search_threads":      allowArgs("query", "label_ids", "max_results", "page_token"),
	"google_gmail_thread_get":          allowArgs("thread_id"),
	"google_calendar_get":              allowArgs("event_id", "calendar_id"),
	"google_calendar_list":             allowArgs("start", "end", "max_results", "page_token", "q", "time_zone", "calendar_id"),
	"google_calendar_list_calendars":   allowArgs("max_results", "page_token"),
	"google_calendar_search_events":    allowArgs("q", "start", "end", "calendar_id", "max_results", "page_token"),
	"google_people_profile":            allowArgs(),
	"google_people_search_contacts":    allowArgs("query", "max_results"),
	"google_slides_get":                allowArgs("presentation_id"),
	"google_tasks_get":                 allowArgs("tasklist_id", "task_id"),
	"google_tasks_list":                allowArgs("tasklist_id", "max_results", "page_token", "show_completed", "show_deleted", "show_hidden", "due_min", "due_max"),
	"google_tasks_lists":               allowArgs("page_token"),
	"google_chat_messages":             allowArgs("space_name", "max_results", "page_token", "filter_", "order_by"),
	"google_chat_search_conversations": allowArgs("query", "max_results", "page_token"),
}

func allowArgs(names ...string) map[string]bool {
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	return allowed
}

func (r *HostedRouter) CallCapability(ctx context.Context, capability registry.UniqueHostedCapability, args map[string]any) (any, bool, error) {
	if r == nil || capability.Product == "" || capability.UpstreamTool == "" {
		return nil, false, nil
	}
	equivalent := registry.HostedEquivalent{Product: capability.Product, Tool: capability.UpstreamTool, Endpoints: capability.Endpoints}
	client, ok := r.clientFor(equivalent)
	if !ok || client == nil {
		return nil, false, nil
	}
	args = hostedCapabilityArgs(capability.ProposedName, args)
	response, err := r.callClient(ctx, client, "tools/call", map[string]any{
		"name":      capability.UpstreamTool,
		"arguments": args,
	})
	if err != nil {
		return nil, true, err
	}
	var result any
	if len(response.Result) > 0 {
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return nil, true, err
		}
		if failed, message := hostedCallFailed(result); failed {
			return nil, true, fmt.Errorf("hosted MCP tool %s failed: %s", capability.UpstreamTool, message)
		}
	}
	return attachHostedProvenance(result, response.Provenance), true, nil
}

// hostedCapabilityArgs translates stable legacy argument names into the
// structured contracts published by hosted-only tools. Callers may still pass
// the upstream names directly, so these mappings are additive.
func hostedCapabilityArgs(name string, args map[string]any) map[string]any {
	result := make(map[string]any, len(args)+1)
	for key, value := range args {
		result[key] = value
	}
	switch name {
	case "google_chat_search_messages":
		searchParameters, exists := result["searchParameters"].(map[string]any)
		if !exists {
			searchParameters = map[string]any{}
		}
		if query, ok := result["query"].(string); ok {
			if strings.TrimSpace(query) != "" {
				searchParameters["keywords"] = []string{query}
			}
			delete(result, "query")
		}
		for legacy, hosted := range map[string]string{
			"conversation_id":     "conversationId",
			"conversation_types":  "conversationTypes",
			"end_time":            "endTime",
			"has_attachment":      "hasAttachment",
			"has_link":            "hasLink",
			"is_unread":           "isUnread",
			"mentions_me":         "mentionsMe",
			"space_display_names": "spaceDisplayNames",
			"start_time":          "startTime",
		} {
			if value, ok := result[legacy]; ok {
				searchParameters[hosted] = value
				delete(result, legacy)
			}
		}
		if value, ok := result["keywords"]; ok {
			searchParameters["keywords"] = value
			delete(result, "keywords")
		}
		result["searchParameters"] = searchParameters
		if value, ok := result["max_results"]; ok {
			result["pageSize"] = value
			delete(result, "max_results")
		}
		if value, ok := result["page_token"]; ok {
			result["pageToken"] = value
			delete(result, "page_token")
		}
	case "google_drive_get_shared_drive_metadata":
		if value, ok := result["drive_id"]; ok {
			result["sharedDriveId"] = value
			delete(result, "drive_id")
		}
		if value, ok := result["shared_drive_id"]; ok {
			result["sharedDriveId"] = value
			delete(result, "shared_drive_id")
		}
	}
	return result
}

func attachHostedProvenance(result any, provenance hosted.Provenance) any {
	object, ok := result.(map[string]any)
	if !ok {
		return result
	}
	if _, exists := object["provenance"]; !exists {
		object["provenance"] = provenance
	}
	return object
}

func hostedCallFailed(result any) (bool, string) {
	object, ok := result.(map[string]any)
	if !ok {
		return false, ""
	}
	failed, _ := object["isError"].(bool)
	if !failed {
		return false, ""
	}
	if content, ok := object["content"].([]any); ok {
		messages := make([]string, 0, len(content))
		for _, item := range content {
			if entry, ok := item.(map[string]any); ok {
				if text, ok := entry["text"].(string); ok && text != "" {
					messages = append(messages, text)
				}
			}
		}
		if len(messages) > 0 {
			return true, strings.Join(messages, "; ")
		}
	}
	return true, "upstream returned an error result"
}

func (r *HostedRouter) clientFor(equivalent registry.HostedEquivalent) (*hosted.Client, bool) {
	preferSelf := strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_MODE"))) != "v1"
	for _, endpoint := range equivalent.Endpoints {
		if preferSelf && endpoint == "/mcp/v1self" {
			if client, ok := r.clients[equivalent.Product+endpoint]; ok {
				return client, true
			}
		}
	}
	for _, endpoint := range equivalent.Endpoints {
		if endpoint == "/mcp/v1" {
			if client, ok := r.clients[equivalent.Product+endpoint]; ok {
				return client, true
			}
		}
	}
	return nil, false
}

func (r *HostedRouter) callClient(ctx context.Context, client *hosted.Client, method string, params any) (hosted.Response, error) {
	if r == nil || client == nil {
		return hosted.Response{}, ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	endpoint := r.endpointForClient(client)
	if endpoint != "" && r.circuitIsOpen(endpoint) {
		return hosted.Response{}, fmt.Errorf("%w: %s", ErrHostedCircuitOpen, endpoint)
	}
	if r.callSlots != nil {
		select {
		case r.callSlots <- struct{}{}:
			defer func() { <-r.callSlots }()
		case <-ctx.Done():
			return hosted.Response{}, ctx.Err()
		}
	}
	response, err := client.Call(ctx, method, params, hosted.RequestMetadata{})
	if endpoint != "" && (err == nil || !errors.Is(ctx.Err(), context.Canceled)) {
		r.recordCircuit(endpoint, err)
	}
	return response, err
}

func (r *HostedRouter) endpointForClient(client *hosted.Client) string {
	for endpoint, candidate := range r.clients {
		if candidate == client {
			return endpoint
		}
	}
	return ""
}

func (r *HostedRouter) circuitIsOpen(endpoint string) bool {
	r.circuitMu.Lock()
	defer r.circuitMu.Unlock()
	circuit := r.circuits[endpoint]
	if circuit.openedAt.IsZero() {
		return false
	}
	if time.Since(circuit.openedAt) >= r.policy.CircuitCooldown {
		delete(r.circuits, endpoint)
		return false
	}
	return true
}

func (r *HostedRouter) recordCircuit(endpoint string, err error) {
	r.circuitMu.Lock()
	defer r.circuitMu.Unlock()
	if err == nil {
		delete(r.circuits, endpoint)
		return
	}
	if !transientHostedError(err) {
		return
	}
	circuit := r.circuits[endpoint]
	if !circuit.openedAt.IsZero() && time.Since(circuit.openedAt) < r.policy.CircuitCooldown {
		return
	}
	circuit.failures++
	if circuit.failures >= r.policy.CircuitThreshold {
		circuit.openedAt = time.Now()
	}
	r.circuits[endpoint] = circuit
}

func transientHostedError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var transportErr *hosted.TransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var httpErr *hosted.HTTPError
	if errors.As(err, &httpErr) {
		// Quota responses must retain their quota classification so the
		// dispatcher cannot mistake a circuit-open response for transport
		// availability and silently fall back to REST. Quota fallback is an
		// explicit operator opt-in, while 5xx responses are safe to circuit.
		return httpErr.StatusCode >= http.StatusInternalServerError
	}
	return false
}

func positiveEnvInt(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func durationEnv(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return fallback
	}
	if duration > 10*time.Minute {
		return 10 * time.Minute
	}
	return duration
}
