package services

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

func (d *Dispatcher) driveSearch(ctx context.Context, args map[string]any) (any, error) {
	query := url.Values{}
	queryString(query, "q", stringArg(args, "query", ""))
	queryInt(query, "pageSize", intArg(args, "max_results", 10))
	queryString(query, "pageToken", stringArg(args, "page_token", ""))
	if boolArg(args, "full", false) {
		query.Set("fields", "nextPageToken,files")
	} else {
		query.Set("fields", "nextPageToken,files(id,name,mimeType,modifiedTime,size,webViewLink,parents,trashed)")
	}
	return d.get(ctx, "/drive/v3/files", query)
}

func (d *Dispatcher) driveGet(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if boolArg(args, "full", false) {
		query.Set("fields", "*")
	} else {
		query.Set("fields", "id,name,mimeType,modifiedTime,size,webViewLink,parents,owners,permissions,trashed,md5Checksum,version")
	}
	return d.get(ctx, "/drive/v3/files/"+id, query)
}

func (d *Dispatcher) drivePermissions(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	return d.get(ctx, "/drive/v3/files/"+id+"/permissions", url.Values{"fields": {"permissions"}})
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
