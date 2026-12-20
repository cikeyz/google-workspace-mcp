package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"unicode/utf8"
)

func (d *Dispatcher) driveSearch(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}, "orderBy": {"modifiedTime desc"}}
	queryString(query, "q", stringArg(args, "query", ""))
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 10, 1000))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	if boolArg(args, "full", false) {
		query.Set("fields", "nextPageToken,incompleteSearch,files(*)")
	} else {
		query.Set("fields", "nextPageToken,incompleteSearch,files(id,name,mimeType,modifiedTime,size,webViewLink,parents,trashed)")
	}
	queryString(query, "corpora", stringArg(args, "corpora", ""))
	queryString(query, "driveId", stringArg(args, "drive_id", ""))
	if stringArg(args, "drive_id", "") != "" {
		query.Set("corpora", "drive")
	}
	return d.get(ctx, "/drive/v3/files", query)
}

func (d *Dispatcher) driveGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{"supportsAllDrives": {"true"}}
	if boolArg(args, "full", false) {
		query.Set("fields", "*")
	} else {
		query.Set("fields", "id,name,mimeType,size,createdTime,modifiedTime,trashed,parents,owners(displayName,emailAddress),webViewLink,webContentLink,shared,capabilities(canDownload,canEdit,canShare),permissions,md5Checksum,version")
	}
	return d.get(ctx, "/drive/v3/files/"+id, query)
}

func (d *Dispatcher) drivePermissions(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	const permissionSafetyCap = 2000
	permissions := make([]any, 0)
	pageToken := ""
	seenTokens := map[string]bool{"": true}
	for {
		query := url.Values{"supportsAllDrives": {"true"}, "pageSize": {"100"}, "fields": {"nextPageToken,permissions(*)"}}
		queryString(query, "pageToken", pageToken)
		result, err := d.get(ctx, "/drive/v3/files/"+id+"/permissions", query)
		if err != nil {
			return nil, err
		}
		page, _ := result["permissions"].([]any)
		permissions = append(permissions, page...)
		if len(permissions) > permissionSafetyCap {
			return nil, fmt.Errorf("Drive permission list exceeds safety cap of %d items", permissionSafetyCap)
		}
		pageToken = stringArg(result, "nextPageToken", "")
		if pageToken == "" {
			break
		}
		if seenTokens[pageToken] {
			return nil, fmt.Errorf("Drive permissions returned a duplicate page token %q", pageToken)
		}
		seenTokens[pageToken] = true
	}
	return map[string]any{
		"file_id":         args["file_id"],
		"permissions":     permissions,
		"items":           permissions,
		"next_page_token": "",
		"has_more":        false,
		"result_count":    len(permissions),
	}, nil
}

func (d *Dispatcher) driveAbout(ctx context.Context, _ map[string]any) (any, error) {
	return d.get(ctx, "/drive/v3/about", url.Values{"fields": {"user,storageQuota,importFormats,exportFormats,canCreateDrives"}})
}

func (d *Dispatcher) driveSharedDrives(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"supportsAllDrives": {"true"}, "fields": {"nextPageToken,drives(id,name,createdTime,hidden)"}}
	if boolArg(args, "full", false) {
		query.Set("fields", "nextPageToken,drives(*)")
	}
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 100, 100))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/drive/v3/drives", query)
}

func (d *Dispatcher) driveChangesStart(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{"supportsAllDrives": {"true"}, "fields": {"startPageToken"}}
	driveID := stringArg(args, "drive_id", "")
	queryString(query, "driveId", driveID)
	result, err := d.get(ctx, "/drive/v3/changes/startPageToken", query)
	if err != nil {
		return nil, err
	}
	return map[string]any{"start_page_token": stringArg(result, "startPageToken", ""), "drive_id": driveID}, nil
}

func (d *Dispatcher) driveChanges(ctx context.Context, args map[string]any) (any, error) {
	pageToken := stringArg(args, "page_token", "")
	if pageToken == "" {
		return nil, fmt.Errorf("page_token is required")
	}
	fields := "nextPageToken,newStartPageToken,changes(fileId,removed,time,changeType,driveId,file(id,name,mimeType,trashed,modifiedTime,parents))"
	if boolArg(args, "full", false) {
		fields = "nextPageToken,newStartPageToken,changes(*)"
	}
	query := url.Values{"pageToken": {pageToken}, "supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}, "includeRemoved": {boolString(args, "include_removed", true)}, "fields": {fields}}
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 100, 1000))
	driveID := stringArg(args, "drive_id", "")
	queryString(query, "driveId", driveID)
	result, err := d.get(ctx, "/drive/v3/changes", query)
	if err != nil {
		return nil, err
	}
	items, _ := result["changes"].([]any)
	for _, item := range items {
		if change, ok := item.(map[string]any); ok {
			normalizeDriveItemAliases(change)
			if file, ok := change["file"].(map[string]any); ok {
				normalizeDriveItemAliases(file)
			}
		}
	}
	nextToken := stringArg(result, "nextPageToken", "")
	return map[string]any{
		"items":                items,
		"next_page_token":      nextToken,
		"has_more":             nextToken != "",
		"new_start_page_token": stringArg(result, "newStartPageToken", ""),
		"result_count":         len(items),
		"drive_id":             driveID,
	}, nil
}

func (d *Dispatcher) driveRevisions(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	fields := "nextPageToken,revisions(id,mimeType,modifiedTime,size,keepForever)"
	if boolArg(args, "full", false) {
		fields = "nextPageToken,revisions(*)"
	}
	query := url.Values{"fields": {fields}}
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 100, 1000))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/drive/v3/files/"+id+"/revisions", query)
}

func (d *Dispatcher) driveComments(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	fields := "nextPageToken,comments(id,content,createdTime,modifiedTime,resolved,deleted,author(displayName,emailAddress,me),replies(id,content,createdTime,action))"
	if boolArg(args, "full", false) {
		fields = "nextPageToken,comments(*)"
	}
	query := url.Values{"fields": {fields}, "includeDeleted": {boolString(args, "include_deleted", false)}}
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 100, 100))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/drive/v3/files/"+id+"/comments", query)
}

func (d *Dispatcher) driveFileLabels(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	queryInt(query, "maxResults", boundedPageSize(args, "max_results", 100, 100))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/drive/v3/files/"+id+"/listLabels", query)
}

func (d *Dispatcher) driveRecent(ctx context.Context, args map[string]any) (any, error) {
	order := stringArg(args, "order", "recency")
	orderBy := map[string]string{
		"recency":          "recency desc",
		"modifiedTime":     "modifiedTime desc",
		"modifiedByMeTime": "modifiedByMeTime desc",
	}[order]
	if orderBy == "" {
		return nil, fmt.Errorf("order must be recency, modifiedTime or modifiedByMeTime")
	}
	query := url.Values{"q": {"trashed = false"}, "orderBy": {orderBy}, "supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}}
	if boolArg(args, "full", false) {
		query.Set("fields", "nextPageToken,incompleteSearch,files(*)")
	} else {
		query.Set("fields", "nextPageToken,incompleteSearch,files(id,name,mimeType,modifiedTime,size,webViewLink,parents,trashed)")
	}
	if driveID := stringArg(args, "drive_id", ""); driveID != "" {
		query.Set("corpora", "drive")
		query.Set("driveId", driveID)
	}
	queryInt(query, "pageSize", boundedPageSize(args, "max_results", 10, 1000))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	return d.get(ctx, "/drive/v3/files", query)
}

func (d *Dispatcher) driveReadContent(ctx context.Context, args map[string]any) (any, error) {
	const maxStartChars = 1_000_000
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	maxChars := intArg(args, "max_chars", 30000)
	start := intArg(args, "start_char", 0)
	if maxChars < 1 || maxChars > 200000 {
		return nil, errors.New("max_chars must be between 1 and 200000")
	}
	if start < 0 {
		return nil, errors.New("start_char must be non-negative")
	}
	if start > maxStartChars {
		return nil, fmt.Errorf("start_char must be at most %d", maxStartChars)
	}
	metadata, err := d.get(ctx, "/drive/v3/files/"+id, url.Values{
		"supportsAllDrives": {"true"},
		"fields":            {"id,name,mimeType,size,trashed"},
	})
	if err != nil {
		return nil, err
	}
	if boolArg(metadata, "trashed", false) {
		return nil, fmt.Errorf("file %q is in the trash", args["file_id"])
	}
	mimeType := stringArg(metadata, "mimeType", "")
	var response *http.Response
	switch mimeType {
	case "application/vnd.google-apps.document", "application/vnd.google-apps.presentation":
		response, err = d.API.DoStreamAt(ctx, http.MethodGet, "https://www.googleapis.com/drive/v3/files/"+id+"/export", url.Values{"mimeType": {"text/plain"}})
	case "application/vnd.google-apps.drawing":
		response, err = d.API.DoStreamAt(ctx, http.MethodGet, "https://www.googleapis.com/drive/v3/files/"+id+"/export", url.Values{"mimeType": {"image/svg+xml"}})
	case "application/vnd.google-apps.spreadsheet":
		response, err = d.API.DoStreamAt(ctx, http.MethodGet, "https://www.googleapis.com/drive/v3/files/"+id+"/export", url.Values{"mimeType": {"text/csv"}})
	default:
		// Preserve the legacy read-content contract for text-like application
		// types and unknown media. The caller requested a bounded textual window,
		// so binary bytes are still sanitized below instead of rejected here.
		response, err = d.API.DoStream(ctx, http.MethodGet, "/drive/v3/files/"+id, url.Values{"alt": {"media"}})
	}
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	limitBytes := (int64(start) + int64(maxChars) + 1) * 4
	if limitBytes < 0 {
		return nil, errors.New("requested content window is too large")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limitBytes))
	if err != nil {
		return nil, err
	}
	text := string(data)
	if !utf8.ValidString(text) {
		text = string([]rune(text))
	}
	characters := []rune(text)
	if start > len(characters) {
		start = len(characters)
	}
	end := start + maxChars
	if end > len(characters) {
		end = len(characters)
	}
	content := string(characters[start:end])
	truncated := end < len(characters) || int64(len(data)) >= limitBytes
	result := map[string]any{
		"file_id":          args["file_id"],
		"content":          content,
		"truncated":        truncated,
		"id":               args["file_id"],
		"name":             stringArg(metadata, "name", stringArg(args, "file_id", "")),
		"mimeType":         mimeType,
		"text":             content,
		"text_start":       start,
		"text_truncated":   truncated,
		"text_chars":       len(characters),
		"text_chars_exact": !truncated,
	}
	if truncated {
		result["next_start_char"] = start + len(content)
	}
	return result, nil
}

func (d *Dispatcher) downloadDrive(ctx context.Context, args map[string]any) (*http.Response, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	return d.API.DoStream(ctx, http.MethodGet, "/drive/v3/files/"+id, url.Values{"alt": {"media"}})
}

func requiredDriveID(args map[string]any) (string, error) {
	id := stringArg(args, "file_id", "")
	if id == "" {
		return "", fmt.Errorf("file_id is required")
	}
	return id, nil
}

func boundedPageSize(args map[string]any, name string, fallback, maximum int) int {
	value := intArg(args, name, fallback)
	if value < 1 {
		return 1
	}
	if value > maximum {
		return maximum
	}
	return value
}
