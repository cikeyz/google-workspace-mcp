package services

import (
	"context"
	"net/url"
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
	id, err := escapedID(args, "resource_name")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://people.googleapis.com", "/v1/"+id, url.Values{"personFields": {"names,emailAddresses,phoneNumbers,organizations,metadata"}})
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
	space, err := escapedID(args, "space_name")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://chat.googleapis.com", "/v1/"+space+"/messages", query)
}

func (d *Dispatcher) chatMembers(ctx context.Context, args map[string]any) (any, error) {
	space, err := escapedID(args, "space_name")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://chat.googleapis.com", "/v1/"+space+"/members", query)
}

func (d *Dispatcher) meetGetSpace(ctx context.Context, args map[string]any) (any, error) {
	space, err := escapedID(args, "space_name")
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
