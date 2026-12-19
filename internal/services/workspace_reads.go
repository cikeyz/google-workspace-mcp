package services

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

func (d *Dispatcher) docsRead(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "document_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://docs.googleapis.com", "/v1/documents/"+id, nil)
}

func (d *Dispatcher) formsList(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"q": {"mimeType = 'application/vnd.google-apps.form' and trashed = false"}}
	queryInt(query, "pageSize", intArg(args, "max_results", 20))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	query.Set("fields", "nextPageToken,files(id,name,mimeType,modifiedTime,webViewLink)")
	return d.get(ctx, "/drive/v3/files", query)
}

func (d *Dispatcher) formsGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "form_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://forms.googleapis.com", "/v1/forms/"+id, nil)
}

func (d *Dispatcher) formsResponses(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "form_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "pageSize", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://forms.googleapis.com", "/v1/forms/"+id+"/responses", query)
}

func (d *Dispatcher) gmailSearch(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryString(query, "q", stringArg(args, "query", ""))
	queryInt(query, "maxResults", intArg(args, "max_results", 10))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages", query)
}

func (d *Dispatcher) gmailGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "message_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{"format": {"full"}}
	return d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages/"+id, query)
}

func (d *Dispatcher) gmailThreadGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "thread_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/threads/"+id, url.Values{"format": {"full"}})
}

func (d *Dispatcher) gmailLabelsList(ctx context.Context, _ map[string]any) (any, error) {
	return d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/labels", nil)
}

func (d *Dispatcher) gmailSearchThreads(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryString(query, "q", stringArg(args, "query", ""))
	queryString(query, "labelIds", stringArg(args, "label_ids", ""))
	queryInt(query, "maxResults", intArg(args, "max_results", 10))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/threads", query)
}

func (d *Dispatcher) calendarList(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryInt(query, "maxResults", intArg(args, "max_results", 25))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	queryString(query, "timeMin", stringArg(args, "start", ""))
	queryString(query, "timeMax", stringArg(args, "end", ""))
	queryString(query, "q", stringArg(args, "q", stringArg(args, "query", "")))
	queryString(query, "timeZone", stringArg(args, "time_zone", ""))
	queryString(query, "fields", stringArg(args, "fields", ""))
	query.Set("singleEvents", "true")
	query.Set("orderBy", "startTime")
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events", query)
}

func (d *Dispatcher) calendarGet(ctx context.Context, args map[string]any) (any, error) {
	eventID, err := escapedID(args, "event_id")
	if err != nil {
		return nil, err
	}
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events/"+eventID, nil)
}

func (d *Dispatcher) calendarFreeBusy(ctx context.Context, args map[string]any) (any, error) {
	start := stringArg(args, "time_min", "")
	end := stringArg(args, "time_max", "")
	if start == "" || end == "" {
		return nil, fmt.Errorf("time_min and time_max are required")
	}
	ids := []any{}
	if values, ok := args["calendar_ids"].([]any); ok {
		for _, value := range values {
			if id, ok := value.(string); ok {
				ids = append(ids, map[string]string{"id": id})
			}
		}
	}
	if len(ids) == 0 {
		ids = append(ids, map[string]string{"id": "primary"})
	}
	body := map[string]any{"timeMin": start, "timeMax": end, "items": ids}
	var result map[string]any
	if err := d.API.DoJSON(ctx, http.MethodPost, "/calendar/v3/freeBusy", nil, body, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *Dispatcher) calendarListCalendars(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryInt(query, "maxResults", intArg(args, "max_results", 50))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/calendar/v3/users/me/calendarList", query)
}

func (d *Dispatcher) calendarSearchEvents(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"singleEvents": {"true"}, "orderBy": {"startTime"}}
	queryString(query, "q", stringArg(args, "q", stringArg(args, "query", "")))
	queryString(query, "timeMin", stringArg(args, "start", ""))
	queryString(query, "timeMax", stringArg(args, "end", ""))
	queryString(query, "timeZone", stringArg(args, "time_zone", ""))
	queryInt(query, "maxResults", intArg(args, "max_results", 25))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events", query)
}
