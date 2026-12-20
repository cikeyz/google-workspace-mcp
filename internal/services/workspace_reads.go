package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	maxDocumentReadChars = 200000
	maxGmailBodyChars    = 200000
)

func (d *Dispatcher) docsRead(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "document_id")
	if err != nil {
		return nil, err
	}
	document, err := d.getAt(ctx, "https://docs.googleapis.com", "/v1/documents/"+id, nil)
	if err != nil {
		return nil, err
	}
	text := extractDocumentText(document)
	textChars := utf8.RuneCountInString(text)
	maxChars := intArg(args, "max_chars", 30000)
	if maxChars < 1 || maxChars > maxDocumentReadChars {
		return nil, fmt.Errorf("max_chars must be between 1 and %d", maxDocumentReadChars)
	}
	if textChars > maxChars {
		text = string([]rune(text)[:maxChars])
	}
	result := map[string]any{
		"document_id":    args["document_id"],
		"title":          document["title"],
		"revisionId":     document["revisionId"],
		"text":           text,
		"text_truncated": textChars > maxChars,
		"text_chars":     textChars,
	}
	if boolArg(args, "full", false) {
		result["raw"] = document
	}
	return result, nil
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
	maxResults := intArg(args, "max_results", 10)
	if maxResults < 1 {
		maxResults = 1
	}
	if maxResults > 500 {
		maxResults = 500
	}
	queryInt(query, "maxResults", maxResults)
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	listed, err := d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages", query)
	if err != nil {
		return nil, err
	}
	rawMessages, _ := listed["messages"].([]any)
	full := boolArg(args, "full", false)
	items := make([]any, len(rawMessages))
	fetchErrors := make([]map[string]any, len(rawMessages))
	sem := make(chan struct{}, 5)
	var wait sync.WaitGroup
	for index, raw := range rawMessages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id := stringArg(message, "id", "")
		if id == "" {
			continue
		}
		wait.Add(1)
		go func(index int, id string) {
			defer wait.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				fetchErrors[index] = map[string]any{"id": id, "error": ctx.Err().Error()}
				return
			}
			defer func() { <-sem }()
			fields := "id,threadId,labelIds,snippet,internalDate,payload/headers"
			if full {
				fields += ",sizeEstimate"
			}
			metadataQuery := url.Values{"format": {"metadata"}, "fields": {fields}}
			for _, header := range []string{"From", "Subject", "Date"} {
				metadataQuery.Add("metadataHeaders", header)
			}
			if full {
				for _, header := range []string{"To", "Cc", "Reply-To", "Message-ID", "In-Reply-To", "References", "List-Unsubscribe"} {
					metadataQuery.Add("metadataHeaders", header)
				}
			}
			metadata, fetchErr := d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages/"+url.PathEscape(id), metadataQuery)
			if fetchErr != nil {
				fetchErrors[index] = map[string]any{"id": id, "error": fetchErr.Error()}
				return
			}
			item := map[string]any{
				"id":           id,
				"threadId":     metadata["threadId"],
				"headers":      gmailHeaders(metadata["payload"]),
				"labelIds":     metadata["labelIds"],
				"snippet":      metadata["snippet"],
				"internalDate": metadata["internalDate"],
			}
			if full {
				item["sizeEstimate"] = metadata["sizeEstimate"]
			}
			items[index] = item
		}(index, id)
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	filtered := make([]any, 0, len(items))
	failed := make([]any, 0)
	for _, item := range items {
		if item != nil {
			filtered = append(filtered, item)
		}
	}
	for _, item := range fetchErrors {
		if item != nil {
			failed = append(failed, item)
		}
	}
	token := stringArg(listed, "nextPageToken", "")
	result := map[string]any{
		"items":                filtered,
		"next_page_token":      token,
		"has_more":             token != "",
		"result_count":         len(filtered),
		"result_size_estimate": listed["resultSizeEstimate"],
	}
	if len(failed) > 0 {
		result["partial"] = true
		result["errors"] = failed
	}
	return result, nil
}

func (d *Dispatcher) gmailGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "message_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{"format": {"full"}}
	message, err := d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages/"+id, query)
	if err != nil {
		return nil, err
	}
	rawBody := extractGmailBody(message["payload"])
	start := intArg(args, "start_char", 0)
	if start < 0 {
		start = 0
	}
	full := boolArg(args, "full", false)
	maxChars := intArg(args, "max_body_chars", 8000)
	if maxChars < 1 || maxChars > maxGmailBodyChars {
		return nil, fmt.Errorf("max_body_chars must be between 1 and %d", maxGmailBodyChars)
	}
	if full {
		// Full mode remains bounded so a single oversized message cannot exhaust
		// the MCP process. Callers can page with next_start_char when needed.
		maxChars = maxGmailBodyChars
	}
	body, start, end, bodyChars := sliceGmailBody(rawBody, start, maxChars, false)
	result := map[string]any{
		"id":             args["message_id"],
		"threadId":       message["threadId"],
		"headers":        gmailHeaders(message["payload"]),
		"labelIds":       message["labelIds"],
		"snippet":        message["snippet"],
		"internalDate":   message["internalDate"],
		"sizeEstimate":   message["sizeEstimate"],
		"attachments":    gmailAttachments(message["payload"]),
		"body":           body,
		"body_start":     start,
		"body_truncated": end < bodyChars,
		"body_chars":     bodyChars,
	}
	if end < bodyChars {
		result["next_start_char"] = end
	} else {
		result["next_start_char"] = nil
	}
	return result, nil
}

// sliceGmailBody uses rune indexes because the public contract calls these
// values characters. Byte slicing could split UTF-8 and return invalid text.
func sliceGmailBody(raw string, start, maxChars int, full bool) (string, int, int, int) {
	runes := []rune(raw)
	total := len(runes)
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if !full {
		if maxChars < 0 {
			maxChars = 0
		}
		if maxChars < end-start {
			end = start + maxChars
		}
	}
	return string(runes[start:end]), start, end, total
}

func extractDocumentText(value any) string {
	object, _ := value.(map[string]any)
	if tabs, ok := object["tabs"].([]any); ok && len(tabs) > 0 {
		var builder strings.Builder
		for _, tab := range tabs {
			if tabObject, ok := tab.(map[string]any); ok {
				if documentTab, ok := tabObject["documentTab"].(map[string]any); ok {
					builder.WriteString(extractDocumentTabText(documentTab))
				}
			}
		}
		return builder.String()
	}
	if body, ok := object["body"].(map[string]any); ok {
		return extractDocumentTabText(body)
	}
	return ""
}

func extractDocumentTabText(tab map[string]any) string {
	var builder strings.Builder
	content, _ := tab["body"].(map[string]any)
	if content == nil {
		content = tab
	}
	elements, _ := content["content"].([]any)
	for _, element := range elements {
		entry, _ := element.(map[string]any)
		if paragraph, ok := entry["paragraph"].(map[string]any); ok {
			runs, _ := paragraph["elements"].([]any)
			for _, run := range runs {
				runObject, _ := run.(map[string]any)
				textRun, _ := runObject["textRun"].(map[string]any)
				text, _ := textRun["content"].(string)
				builder.WriteString(text)
			}
			continue
		}
		if table, ok := entry["table"].(map[string]any); ok {
			rows, _ := table["tableRows"].([]any)
			for _, row := range rows {
				rowObject, _ := row.(map[string]any)
				cells, _ := rowObject["tableCells"].([]any)
				values := make([]string, 0, len(cells))
				for _, cell := range cells {
					cellObject, _ := cell.(map[string]any)
					values = append(values, strings.TrimSpace(extractDocumentTabText(cellObject)))
				}
				builder.WriteString(strings.Join(values, " | ") + "\n")
			}
			continue
		}
		if toc, ok := entry["tableOfContents"].(map[string]any); ok {
			builder.WriteString(extractDocumentTabText(toc))
		}
	}
	return builder.String()
}

func extractGmailBody(value any) string {
	plain, fallback := gmailBodyCandidates(value)
	if plain != "" {
		return plain
	}
	return fallback
}

func gmailBodyCandidates(value any) (plain, fallback string) {
	object, ok := value.(map[string]any)
	if !ok {
		return "", ""
	}
	mimeType, _ := object["mimeType"].(string)
	body, _ := object["body"].(map[string]any)
	data, _ := body["data"].(string)
	if data != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(data)
		if err != nil {
			decoded, err = base64.URLEncoding.DecodeString(data)
		}
		if err == nil {
			text := string(decoded)
			if mimeType == "text/plain" {
				plain = text
			} else if mimeType == "text/html" {
				fallback = stripHTML(text)
			} else {
				fallback = text
			}
		}
	}
	parts, _ := object["parts"].([]any)
	for _, part := range parts {
		partPlain, partFallback := gmailBodyCandidates(part)
		if plain == "" && partPlain != "" {
			plain = partPlain
		}
		if fallback == "" && partFallback != "" {
			fallback = partFallback
		}
	}
	return plain, fallback
}

func stripHTML(value string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(value))
	parts := make([]string, 0)
	for {
		token := tokenizer.Next()
		if token == html.ErrorToken {
			break
		}
		if token == html.TextToken {
			text := strings.TrimSpace(string(tokenizer.Raw()))
			if text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func gmailHeaders(value any) map[string]string {
	result := map[string]string{}
	object, _ := value.(map[string]any)
	headers, _ := object["headers"].([]any)
	for _, item := range headers {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		value, _ := entry["value"].(string)
		if name != "" {
			result[name] = value
		}
	}
	return result
}

func gmailAttachments(value any) []any {
	attachments := []any{}
	var visit func(any)
	visit = func(current any) {
		object, ok := current.(map[string]any)
		if !ok {
			if list, ok := current.([]any); ok {
				for _, child := range list {
					visit(child)
				}
			}
			return
		}
		if id, ok := object["attachmentId"].(string); ok && id != "" {
			size := any(nil)
			if body, ok := object["body"].(map[string]any); ok {
				size = body["size"]
			}
			attachments = append(attachments, map[string]any{"id": id, "filename": object["filename"], "mimeType": object["mimeType"], "size": size})
		}
		visit(object["parts"])
	}
	visit(value)
	return attachments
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
	start, end := calendarListWindow(args)
	query := url.Values{}
	queryInt(query, "maxResults", boundedPageSize(args, "max_results", 25, 2500))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	queryString(query, "timeMin", start)
	queryString(query, "timeMax", end)
	queryString(query, "q", stringArg(args, "q", stringArg(args, "query", "")))
	queryString(query, "timeZone", stringArg(args, "time_zone", ""))
	if boolArg(args, "full", false) {
		query.Set("fields", "nextPageToken,items(*)")
	} else {
		query.Set("fields", "nextPageToken,items(id,summary,description,location,start,end,status,visibility,organizer,attendees,recurrence,recurringEventId,hangoutLink,htmlLink)")
	}
	if fields := strings.TrimSpace(stringArg(args, "fields", "")); fields != "" {
		query.Set("fields", fields)
	}
	query.Set("singleEvents", "true")
	query.Set("orderBy", "startTime")
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events", query)
}

func calendarListWindow(args map[string]any) (string, string) {
	now := time.Now().UTC()
	start := strings.TrimSpace(stringArg(args, "start", ""))
	end := strings.TrimSpace(stringArg(args, "end", ""))
	if start == "" {
		start = now.Format(time.RFC3339Nano)
	}
	if end == "" {
		end = now.Add(7 * 24 * time.Hour).Format(time.RFC3339Nano)
	}
	return start, end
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
	query := url.Values{"fields": {"nextPageToken,items(id,summary,description,primary,accessRole)"}}
	queryInt(query, "maxResults", boundedPageSize(args, "max_results", 50, 250))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/calendar/v3/users/me/calendarList", query)
}

func (d *Dispatcher) calendarSearchEvents(ctx context.Context, args map[string]any) (any, error) {
	if strings.TrimSpace(stringArg(args, "q", stringArg(args, "query", ""))) == "" {
		return nil, errors.New("q must be non-empty (use google_calendar_list for plain listing)")
	}
	now := time.Now().UTC()
	start := strings.TrimSpace(stringArg(args, "start", ""))
	end := strings.TrimSpace(stringArg(args, "end", ""))
	if start == "" {
		start = now.Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)
	}
	if end == "" {
		end = now.Add(90 * 24 * time.Hour).Format(time.RFC3339Nano)
	}
	query := url.Values{"singleEvents": {"true"}, "orderBy": {"startTime"}}
	queryString(query, "q", stringArg(args, "q", stringArg(args, "query", "")))
	queryString(query, "timeMin", start)
	queryString(query, "timeMax", end)
	queryString(query, "timeZone", stringArg(args, "time_zone", ""))
	queryInt(query, "maxResults", boundedPageSize(args, "max_results", 25, 2500))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	query.Set("fields", "nextPageToken,items(id,summary,description,location,start,end,status,visibility,organizer,attendees,recurrence,recurringEventId,hangoutLink,htmlLink)")
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events", query)
}
