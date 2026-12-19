package services

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

func (d *Dispatcher) peopleContacts(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"personFields": {"names,emailAddresses,phoneNumbers,organizations,metadata"}}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/people/me/connections", query)
}

func (d *Dispatcher) peopleSearch(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"query": {stringArg(args, "query", "")}, "readMask": {"names,emailAddresses,phoneNumbers,organizations,metadata"}}
	queryInt(query, "pageSize", intArg(args, "max_results", 10))
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/people:searchContacts", query)
}

func (d *Dispatcher) peopleGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := resourcePathArg(args, "resource_name")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/"+id, url.Values{"personFields": {"names,emailAddresses,phoneNumbers,organizations,metadata"}})
}

func (d *Dispatcher) peopleProfile(ctx context.Context, _ map[string]any) (any, error) {
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/people/me", url.Values{"personFields": {"names,emailAddresses,photos"}})
}

func (d *Dispatcher) peopleSearchContacts(ctx context.Context, args map[string]any) (any, error) {
	query := strings.TrimSpace(stringArg(args, "query", ""))
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/people:searchContacts", url.Values{"query": {query}, "readMask": {"names,emailAddresses,organizations,phoneNumbers"}, "pageSize": {strconv.Itoa(minInt(intArg(args, "max_results", 10), 30))}})
}

func (d *Dispatcher) slidesGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "presentation_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://slides.googleapis.com", "/v1/presentations/"+id, nil)
}

func (d *Dispatcher) tasksLists(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://tasks.googleapis.com", "/tasks/v1/users/@me/lists", query)
}

func (d *Dispatcher) tasksList(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "tasklist_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "maxResults", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	queryString(query, "showCompleted", boolString(args, "show_completed", true))
	return d.getAt(ctx, "https://tasks.googleapis.com", "/tasks/v1/lists/"+id+"/tasks", query)
}

func (d *Dispatcher) tasksGet(ctx context.Context, args map[string]any) (any, error) {
	listID, err := escapedID(args, "tasklist_id")
	if err != nil {
		return nil, err
	}
	taskID, err := escapedID(args, "task_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://tasks.googleapis.com", "/tasks/v1/lists/"+listID+"/tasks/"+taskID, nil)
}

func (d *Dispatcher) chatSpaces(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	if boolArg(args, "full", false) {
		query.Set("useAdminAccess", "false")
	}
	return d.getAt(ctx, "https://chat.googleapis.com", "/v1/spaces", query)
}

func (d *Dispatcher) chatMessages(ctx context.Context, args map[string]any) (any, error) {
	space, err := resourcePathArg(args, "space_name")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://chat.googleapis.com", "/v1/"+space+"/messages", query)
}

func (d *Dispatcher) chatMembers(ctx context.Context, args map[string]any) (any, error) {
	space, err := resourcePathArg(args, "space_name")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://chat.googleapis.com", "/v1/"+space+"/members", query)
}

func (d *Dispatcher) chatSearchConversations(ctx context.Context, args map[string]any) (any, error) {
	query := strings.ToLower(strings.TrimSpace(stringArg(args, "query", "")))
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	listed, err := d.chatSpaces(ctx, map[string]any{"max_results": 1000})
	if err != nil {
		return nil, err
	}
	spaces, _ := listed.(map[string]any)["spaces"].([]any)
	items := make([]any, 0)
	limit := intArg(args, "max_results", 20)
	for _, value := range spaces {
		space, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if strings.Contains(strings.ToLower(stringArg(space, "displayName", "")), query) {
			items = append(items, space)
			if len(items) >= limit {
				break
			}
		}
	}
	return map[string]any{"items": items, "result_count": len(items)}, nil
}

func (d *Dispatcher) universalSearch(ctx context.Context, args map[string]any) (any, error) {
	query := strings.TrimSpace(stringArg(args, "query", ""))
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	cap := intArg(args, "max_per_source", 5)
	if cap < 1 {
		cap = 1
	}
	if cap > 20 {
		cap = 20
	}
	sources := []string{"drive", "gmail", "calendar", "people"}
	if values, ok := args["sources"].([]any); ok && len(values) > 0 {
		sources = sources[:0]
		for _, value := range values {
			if source, ok := value.(string); ok && (source == "drive" || source == "gmail" || source == "calendar" || source == "people" || source == "contacts" || source == "chat") {
				if source == "contacts" {
					source = "people"
				}
				sources = append(sources, source)
			}
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("sources must include at least one supported surface")
	}
	results := map[string]any{}
	errorsBySource := map[string]any{}
	type outcome struct {
		source string
		result any
		err    error
	}
	outcomes := make(chan outcome, len(sources))
	for _, source := range sources {
		go func(source string) {
			var result any
			var err error
			switch source {
			case "drive":
				result, err = d.callLocal(ctx, "google_drive_search", map[string]any{"query": universalDriveQuery(query), "max_results": cap})
				result = normalizeLegacyResult("google_drive_search", nil, result)
			case "gmail":
				result, err = d.callLocal(ctx, "google_gmail_search", map[string]any{"query": query, "max_results": cap})
			case "calendar":
				result, err = d.callLocal(ctx, "google_calendar_search_events", map[string]any{"q": query, "max_results": cap})
				result = normalizeLegacyResult("google_calendar_search_events", nil, result)
			case "people":
				result, err = d.callLocal(ctx, "google_people_search_contacts", map[string]any{"query": query, "max_results": cap})
				result = normalizeLegacyResult("google_people_search_contacts", nil, result)
			case "chat":
				result, err = d.callLocal(ctx, "google_chat_search_conversations", map[string]any{"query": query, "max_results": cap})
			}
			outcomes <- outcome{source: source, result: result, err: err}
		}(source)
	}
	total := 0
	for range sources {
		outcome := <-outcomes
		if outcome.err != nil {
			results[outcome.source] = map[string]any{"items": []any{}, "result_count": 0}
			errorsBySource[outcome.source] = outcome.err.Error()
			continue
		}
		results[outcome.source] = outcome.result
		if envelope, ok := outcome.result.(map[string]any); ok {
			total += intArg(envelope, "result_count", 0)
		}
	}
	return map[string]any{"query": query, "sources_queried": sources, "results": results, "errors": errorsBySource, "result_count": total}, nil
}

func universalDriveQuery(query string) string {
	escaped := strings.ReplaceAll(query, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	return "fullText contains '" + escaped + "'"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (d *Dispatcher) meetGetSpace(ctx context.Context, args map[string]any) (any, error) {
	space, err := resourcePathArg(args, "space_name")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://meet.googleapis.com", "/v2/"+space, nil)
}

func boolString(args map[string]any, name string, fallback bool) string {
	if boolArg(args, name, fallback) {
		return "true"
	}
	return "false"
}
