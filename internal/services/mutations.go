package services

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
)

// Apply performs one concrete remote mutation. Callers must reach it through
// staging.Manager.Commit. Dispatcher.Call intentionally rejects direct writes.
func (d *Dispatcher) Apply(ctx context.Context, name string, args map[string]any) (result any, err error) {
	defer func() {
		recoverDispatcherPanic(name, &result, &err)
		if err != nil && mutationOutcomeUnknown(err) && !errors.Is(err, staging.ErrUnknownOutcome) {
			err = fmt.Errorf("%w: %w", staging.ErrUnknownOutcome, err)
		}
	}()
	if d == nil {
		return nil, ErrUnavailable
	}
	if err := d.ValidateMutationArguments(name, args); err != nil {
		return nil, err
	}
	if d.Hosted != nil {
		if descriptor, ok := d.Hosted.Descriptor(name); ok && descriptor.Mutability == "write" && descriptor.Routing.PreferredBackend == "hosted_mcp" && descriptor.Routing.OverlapStatus == "exact_overlap" {
			if hostedArgs, supported := hostedMutationArgs(name, args); supported {
				result, attempted, err := d.Hosted.CallWrite(ctx, descriptor, hostedArgs)
				if attempted {
					if err != nil {
						return nil, fmt.Errorf("hosted MCP %s write: %w", name, err)
					}
					return result, nil
				}
			}
		}
	}
	if d.API == nil {
		return nil, ErrUnavailable
	}
	switch name {
	case "google_sheets_update":
		return d.sheetsUpdate(ctx, args, false)
	case "google_sheets_append":
		return d.sheetsUpdate(ctx, args, true)
	case "google_sheets_create":
		return d.sheetsCreate(ctx, args)
	case "google_sheets_insert_dimension":
		return d.sheetsInsertDimension(ctx, args)
	case "google_drive_comment_create":
		return d.driveCommentCreate(ctx, args)
	case "google_drive_comment_reply":
		return d.driveCommentReply(ctx, args)
	case "google_drive_copy":
		return d.driveCopy(ctx, args)
	case "google_drive_create_file":
		return d.driveCreateFile(ctx, args)
	case "google_drive_create_folder":
		return d.driveCreateFolder(ctx, args)
	case "google_drive_label_modify":
		return d.driveLabelModify(ctx, args)
	case "google_drive_metadata_update":
		return d.driveMetadataUpdate(ctx, args)
	case "google_drive_permission_remove":
		return d.drivePermissionRemove(ctx, args)
	case "google_drive_replace_content":
		return d.driveReplaceContent(ctx, args)
	case "google_drive_restore":
		return d.driveRestore(ctx, args)
	case "google_drive_revision_pin":
		return d.driveRevisionPin(ctx, args)
	case "google_drive_share":
		return d.driveShare(ctx, args)
	case "google_drive_shortcut":
		return d.driveShortcut(ctx, args)
	case "google_drive_trash":
		return d.driveTrash(ctx, args)
	case "google_drive_update":
		return d.driveUpdate(ctx, args)
	case "google_drive_upload":
		return d.driveUpload(ctx, args)
	case "google_docs_append":
		return d.docsAppend(ctx, args)
	case "google_docs_create":
		return d.docsCreate(ctx, args)
	case "google_docs_update":
		return d.docsUpdate(ctx, args)
	case "google_gmail_modify_labels":
		return d.gmailModifyLabels(ctx, args)
	case "google_gmail_send":
		return d.gmailSend(ctx, args)
	case "google_calendar_create":
		return d.calendarCreate(ctx, args)
	case "google_calendar_delete":
		return d.calendarDelete(ctx, args)
	case "google_calendar_patch":
		return d.calendarPatch(ctx, args)
	case "google_calendar_respond":
		return d.calendarRespond(ctx, args)
	case "google_slides_create":
		return d.slidesCreate(ctx, args)
	case "google_slides_update":
		return d.slidesUpdate(ctx, args)
	case "google_tasks_create":
		return d.tasksCreate(ctx, args)
	case "google_tasks_delete":
		return d.tasksDelete(ctx, args)
	case "google_tasks_update":
		return d.tasksUpdate(ctx, args)
	case "google_chat_mark_read":
		return d.chatMarkRead(ctx, args, true)
	case "google_chat_mark_unread":
		return d.chatMarkRead(ctx, args, false)
	case "google_chat_send":
		return d.chatSend(ctx, args)
	case "google_meet_create_space":
		return d.meetCreateSpace(ctx, args)
	default:
		return nil, fmt.Errorf("write tool %q is not implemented", name)
	}
}

// mutationOutcomeUnknown identifies failures where a mutation request may have
// reached Google but no definitive response was received. The staged record
// remains available instead of being retried automatically.
func mutationOutcomeUnknown(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, staging.ErrUnknownOutcome) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var apiErr *googleapi.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= http.StatusInternalServerError
	}
	var hostedErr *hosted.HTTPError
	if errors.As(err, &hostedErr) {
		return hostedErr.StatusCode == http.StatusTooManyRequests || hostedErr.StatusCode >= http.StatusInternalServerError
	}
	var transportErr *hosted.TransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// hostedMutationArgs translates safely mappable legacy arguments into the
// camelCase contracts used by the hosted Google Workspace MCP servers. A false
// result keeps the operation on the local REST path when the hosted shape
// cannot preserve the legacy semantics.
func hostedMutationArgs(name string, args map[string]any) (map[string]any, bool) {
	result := map[string]any{}
	copyArg := func(hostedName, legacyName string) {
		if value, ok := args[legacyName]; ok && value != nil {
			result[hostedName] = value
		}
	}
	copyCSV := func(hostedName, legacyName string) {
		if value := strings.TrimSpace(stringArg(args, legacyName, "")); value != "" {
			result[hostedName] = splitCSV(value)
		}
	}
	switch name {
	case "google_sheets_append", "google_sheets_update":
		// The hosted Sheets contracts do not expose the value/insert options
		// needed to guarantee RAW writes and overwrite acknowledgement. Keep
		// these mutations on the local REST path until the upstream schema does.
		return nil, false
	case "google_sheets_insert_dimension":
		if !onlyLegacyArgs(args, "spreadsheet_id", "sheet_id", "dimension", "start_index", "end_index", "inherit_from_before") {
			return nil, false
		}
		for _, field := range []string{"spreadsheet_id", "sheet_id", "dimension", "start_index", "end_index"} {
			copyArg(camelCase(field), field)
		}
		result["inheritFromBefore"] = boolArg(args, "inherit_from_before", true)
	case "google_drive_comment_reply":
		if !onlyLegacyArgs(args, "file_id", "comment_id", "content") {
			return nil, false
		}
		copyArg("fileId", "file_id")
		copyArg("commentId", "comment_id")
		copyArg("replyContent", "content")
	case "google_gmail_send":
		if !onlyLegacyArgs(args, "to", "cc", "bcc", "subject", "body") {
			return nil, false
		}
		copyCSV("to", "to")
		copyCSV("cc", "cc")
		copyCSV("bcc", "bcc")
		copyArg("subject", "subject")
		copyArg("body", "body")
	case "google_calendar_create":
		if !onlyLegacyArgs(args, "calendar_id", "summary", "start", "end", "description", "location", "attendees") {
			return nil, false
		}
		copyArg("calendarId", "calendar_id")
		copyArg("summary", "summary")
		copyArg("startTime", "start")
		copyArg("endTime", "end")
		copyArg("description", "description")
		copyArg("location", "location")
		copyCSV("attendeeEmails", "attendees")
	case "google_calendar_delete":
		if !onlyLegacyArgs(args, "calendar_id", "event_id") {
			return nil, false
		}
		copyArg("calendarId", "calendar_id")
		copyArg("eventId", "event_id")
	case "google_calendar_patch":
		if !onlyLegacyArgs(args, "calendar_id", "event_id", "summary", "description", "location", "visibility", "start", "end", "attendees") {
			return nil, false
		}
		if strings.TrimSpace(stringArg(args, "attendees", "__unchanged__")) != "__unchanged__" {
			return nil, false
		}
		copyArg("calendarId", "calendar_id")
		copyArg("eventId", "event_id")
		for _, field := range []string{"summary", "description", "location", "visibility"} {
			if value := strings.TrimSpace(stringArg(args, field, "")); value != "" {
				result[field] = value
			}
		}
		copyArg("startTime", "start")
		copyArg("endTime", "end")
	case "google_calendar_respond":
		if !onlyLegacyArgs(args, "calendar_id", "event_id", "response") {
			return nil, false
		}
		copyArg("calendarId", "calendar_id")
		copyArg("eventId", "event_id")
		copyArg("responseStatus", "response")
	case "google_tasks_create":
		if !onlyLegacyArgs(args, "tasklist_id", "title", "notes", "due") {
			return nil, false
		}
		copyArg("taskListId", "tasklist_id")
		copyArg("title", "title")
		copyArg("description", "notes")
		if !copyTaskDue(result, args) {
			return nil, false
		}
	case "google_tasks_delete":
		if !onlyLegacyArgs(args, "tasklist_id", "task_id") {
			return nil, false
		}
		copyArg("taskListId", "tasklist_id")
		copyArg("taskId", "task_id")
	case "google_chat_send":
		if !onlyLegacyArgs(args, "space_name", "text", "thread_key", "thread_name") {
			return nil, false
		}
		if strings.TrimSpace(stringArg(args, "thread_key", "")) != "" {
			return nil, false
		}
		copyArg("conversationId", "space_name")
		copyArg("messageText", "text")
		copyArg("threadId", "thread_name")
	default:
		return nil, false
	}
	return result, true
}

func onlyLegacyArgs(args map[string]any, allowed ...string) bool {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowedSet[name] = struct{}{}
	}
	for name, value := range args {
		if value == nil {
			continue
		}
		if _, ok := allowedSet[name]; !ok {
			return false
		}
	}
	return true
}

func copyTaskDue(result, args map[string]any) bool {
	due := strings.TrimSpace(stringArg(args, "due", ""))
	if due == "" {
		return true
	}
	parsed, err := time.Parse(time.RFC3339Nano, due)
	if err != nil {
		return false
	}
	result["scheduledDate"] = parsed.Format("2006-01-02")
	result["scheduledTime"] = parsed.Format("15:04:05")
	if zone := parsed.Location().String(); zone != "" && zone != "Local" {
		result["timeZone"] = zone
	}
	return true
}

func camelCase(value string) string {
	parts := strings.Split(value, "_")
	if len(parts) == 0 {
		return value
	}
	result := parts[0]
	for _, part := range parts[1:] {
		if part == "" {
			continue
		}
		result += strings.ToUpper(part[:1]) + part[1:]
	}
	return result
}

func (d *Dispatcher) sheetsUpdate(ctx context.Context, args map[string]any, appendRows bool) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	rangeName := stringArg(args, "range_", stringArg(args, "range", ""))
	if rangeName == "" {
		return nil, errors.New("range_ is required")
	}
	values, ok := args["values"].([]any)
	if !ok {
		return nil, errors.New("values must be an array")
	}
	body := map[string]any{"range": rangeName, "majorDimension": stringArg(args, "major_dimension", "ROWS"), "values": values}
	query := url.Values{"valueInputOption": {stringArg(args, "value_input_option", "RAW")}}
	if appendRows {
		query.Set("insertDataOption", stringArg(args, "insert_data_option", "INSERT_ROWS"))
		query.Set("includeValuesInResponse", "true")
		return d.getJSONService(ctx, http.MethodPost, "https://sheets.googleapis.com/v4/spreadsheets/"+id+"/values/"+url.PathEscape(rangeName)+":append", query, body)
	}
	return d.getJSONService(ctx, http.MethodPut, "https://sheets.googleapis.com/v4/spreadsheets/"+id+"/values/"+url.PathEscape(rangeName), query, body)
}

func (d *Dispatcher) sheetsCreate(ctx context.Context, args map[string]any) (any, error) {
	properties := map[string]any{"title": stringArg(args, "title", "Untitled spreadsheet")}
	if locale := stringArg(args, "locale", ""); locale != "" {
		properties["locale"] = locale
	}
	if zone := stringArg(args, "time_zone", ""); zone != "" {
		properties["timeZone"] = zone
	}
	rows, columns := intArg(args, "row_count", 1000), intArg(args, "column_count", 26)
	body := map[string]any{"properties": properties, "sheets": []any{map[string]any{"properties": map[string]any{"title": stringArg(args, "sheet_name", "Sheet1"), "gridProperties": map[string]any{"rowCount": rows, "columnCount": columns}}}}}
	return d.getJSONService(ctx, http.MethodPost, "https://sheets.googleapis.com/v4/spreadsheets", nil, body)
}

func (d *Dispatcher) sheetsInsertDimension(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	start, end := intArg(args, "start_index", 0), intArg(args, "end_index", 0)
	if end <= start {
		return nil, errors.New("end_index must be greater than start_index")
	}
	body := map[string]any{"requests": []any{map[string]any{"insertDimension": map[string]any{"range": map[string]any{"sheetId": intArg(args, "sheet_id", 0), "dimension": stringArg(args, "dimension", "ROWS"), "startIndex": start, "endIndex": end}, "inheritFromBefore": boolArg(args, "inherit_from_before", true)}}}}
	return d.getJSONService(ctx, http.MethodPost, "https://sheets.googleapis.com/v4/spreadsheets/"+id+":batchUpdate", nil, body)
}

func (d *Dispatcher) driveCommentCreate(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	content := strings.TrimSpace(stringArg(args, "content", ""))
	if content == "" {
		return nil, errors.New("content is required")
	}
	if len([]rune(content)) > 50000 {
		return nil, errors.New("content must be no more than 50,000 characters")
	}
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files/"+id+"/comments", url.Values{"fields": {"*"}}, map[string]any{"content": content})
}

func (d *Dispatcher) driveCommentReply(ctx context.Context, args map[string]any) (any, error) {
	fileID, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	commentID, err := escapedID(args, "comment_id")
	if err != nil {
		return nil, err
	}
	content := strings.TrimSpace(stringArg(args, "content", ""))
	if content == "" {
		return nil, errors.New("content is required")
	}
	if len([]rune(content)) > 50000 {
		return nil, errors.New("content must be no more than 50,000 characters")
	}
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files/"+fileID+"/comments/"+commentID+"/replies", url.Values{"fields": {"*"}}, map[string]any{"content": content})
}

func (d *Dispatcher) driveCopy(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	source, err := d.get(ctx, "/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "fields": {"mimeType"}})
	if err != nil {
		return nil, err
	}
	if stringArg(source, "mimeType", "") == "application/vnd.google-apps.folder" {
		return nil, errors.New("Google Drive files.copy does not copy folders; use google_drive_shortcut or copy files individually")
	}
	body := map[string]any{}
	if name := stringArg(args, "name", ""); name != "" {
		body["name"] = name
	}
	if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
		body["parents"] = []string{parent}
	}
	addDriveTimes(body, args)
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files/"+id+"/copy", url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, body)
}

func (d *Dispatcher) driveCreateFile(ctx context.Context, args map[string]any) (any, error) {
	content, err := driveInlineContent(args)
	if err != nil {
		return nil, err
	}
	mimeType := strings.TrimSpace(stringArg(args, "mime_type", "text/plain"))
	if mimeType == "" {
		return nil, errors.New("mime_type is required")
	}
	return d.driveMultipart(ctx, "", args, content, mimeType)
}

func (d *Dispatcher) driveCreateFolder(ctx context.Context, args map[string]any) (any, error) {
	name := stringArg(args, "name", "")
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("name is required")
	}
	body := map[string]any{"name": name, "mimeType": "application/vnd.google-apps.folder"}
	if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
		body["parents"] = []string{parent}
	}
	addDriveTimes(body, args)
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files", url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, body)
}

func (d *Dispatcher) driveMetadataUpdate(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	body := map[string]any{}
	if value := stringArg(args, "description", "__unchanged__"); value != "__unchanged__" {
		body["description"] = value
	}
	if value, ok := args["starred"].(bool); ok {
		body["starred"] = value
	}
	for _, field := range []string{"properties_json", "app_properties_json"} {
		if raw := stringArg(args, field, ""); raw != "" {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			if field == "properties_json" {
				body["properties"] = parsed
			} else {
				body["appProperties"] = parsed
			}
		}
	}
	if len(body) == 0 {
		return nil, errors.New("at least one metadata field is required")
	}
	return d.getJSON(ctx, http.MethodPatch, "/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, body)
}

func (d *Dispatcher) driveLabelModify(ctx context.Context, args map[string]any) (any, error) {
	fileID, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	labelID := strings.TrimSpace(stringArg(args, "label_id", ""))
	if labelID == "" || len(labelID) > 160 {
		return nil, errors.New("label_id must be a nonempty Drive label ID")
	}
	modification := map[string]any{"labelId": labelID}
	remove := boolArg(args, "remove_label", false)
	raw := strings.TrimSpace(stringArg(args, "field_modifications_json", ""))
	if remove && raw != "" && raw != "[]" {
		return nil, errors.New("cannot remove a label and modify its fields simultaneously")
	}
	if remove {
		modification["removeLabel"] = true
	} else if raw != "" {
		var fields []map[string]any
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			return nil, fmt.Errorf("field_modifications_json: %w", err)
		}
		if fields == nil {
			return nil, errors.New("field_modifications_json must be an array")
		}
		for index, field := range fields {
			fieldID := strings.TrimSpace(stringArg(field, "fieldId", ""))
			if fieldID == "" {
				return nil, fmt.Errorf("field_modifications_json[%d].fieldId is required", index)
			}
			operationCount := 0
			for key, value := range field {
				switch key {
				case "fieldId":
					continue
				case "setTextValues", "setSelectionValues", "setIntegerValues", "setDateValues", "setUserValues", "unsetValues":
					operationCount++
					if key == "unsetValues" {
						if enabled, ok := value.(bool); !ok || !enabled {
							return nil, fmt.Errorf("field_modifications_json[%d].unsetValues must be true", index)
						}
						continue
					}
					values, ok := value.([]any)
					if !ok || len(values) == 0 {
						return nil, fmt.Errorf("field_modifications_json[%d].%s must be a non-empty array", index, key)
					}
					for valueIndex, item := range values {
						if _, ok := item.(string); !ok {
							return nil, fmt.Errorf("field_modifications_json[%d].%s[%d] must be a string", index, key, valueIndex)
						}
					}
				default:
					return nil, fmt.Errorf("field_modifications_json[%d] contains unsupported key %q", index, key)
				}
			}
			if operationCount > 1 {
				return nil, fmt.Errorf("field_modifications_json[%d] must contain only one value operation", index)
			}
		}
		modification["fieldModifications"] = fields
	}
	response, err := d.getJSON(ctx, http.MethodPost, "/drive/v3/files/"+fileID+":modifyLabels", url.Values{"supportsAllDrives": {"true"}, "fields": {"modifiedLabels"}}, map[string]any{"labelModifications": []any{modification}})
	if err != nil {
		return nil, err
	}
	result, _ := response.(map[string]any)
	return map[string]any{"file_id": args["file_id"], "label_id": labelID, "modifiedLabels": result["modifiedLabels"], "removed": remove}, nil
}

func (d *Dispatcher) drivePermissionRemove(ctx context.Context, args map[string]any) (any, error) {
	if !boolArg(args, "removal_acknowledged", false) {
		return nil, errors.New("removal_acknowledged must be true")
	}
	fileID, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	permissionID, err := escapedID(args, "permission_id")
	if err != nil {
		return nil, err
	}
	if err := d.API.DoJSON(ctx, http.MethodDelete, "/drive/v3/files/"+fileID+"/permissions/"+permissionID, url.Values{"supportsAllDrives": {"true"}}, nil, nil); err != nil {
		return nil, err
	}
	return map[string]any{"file_id": args["file_id"], "permission_id": args["permission_id"], "removed": true}, nil
}

func (d *Dispatcher) driveReplaceContent(ctx context.Context, args map[string]any) (any, error) {
	if !boolArg(args, "replace_acknowledged", false) {
		return nil, errors.New("replace_acknowledged must be true")
	}
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	source, defaultName, err := d.openUploadSource(args)
	if err != nil {
		return nil, fmt.Errorf("open source: %w", err)
	}
	defer source.file.Close()
	contentType := uploadMIMEType(stringArg(args, "name", defaultName))
	result, err := d.API.ResumableUploadReader(ctx, http.MethodPatch, "https://www.googleapis.com/upload/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "keepRevisionForever": {boolString(args, "keep_revision_forever", false)}, "fields": {"*"}}, map[string]any{}, contentType, source.file, source.size)
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	if err := verifyDriveChecksum(result, source.digest[:]); err != nil {
		return nil, unknownDriveWriteError(err)
	}
	if err := d.verifyDriveContentReadback(ctx, stringArg(args, "file_id", ""), source.size, source.digest[:], ""); err != nil {
		return nil, err
	}
	result["sha256"] = hex.EncodeToString(source.digest[:])
	result["size"] = source.size
	result["content_verified"] = true
	return result, nil
}

func (d *Dispatcher) driveRestore(ctx context.Context, args map[string]any) (any, error) {
	return d.drivePatchTrash(ctx, args, false)
}

func (d *Dispatcher) driveTrash(ctx context.Context, args map[string]any) (any, error) {
	return d.drivePatchTrash(ctx, args, true)
}

func (d *Dispatcher) drivePatchTrash(ctx context.Context, args map[string]any, trashed bool) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	return d.getJSON(ctx, http.MethodPatch, "/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, map[string]any{"trashed": trashed})
}

func (d *Dispatcher) driveRevisionPin(ctx context.Context, args map[string]any) (any, error) {
	if !boolArg(args, "keep_forever_acknowledged", false) {
		return nil, errors.New("keep_forever_acknowledged must be true")
	}
	fileID, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	revisionID, err := escapedID(args, "revision_id")
	if err != nil {
		return nil, err
	}
	return d.getJSON(ctx, http.MethodPatch, "/drive/v3/files/"+fileID+"/revisions/"+revisionID, url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, map[string]any{"keepForever": true})
}

func (d *Dispatcher) driveShare(ctx context.Context, args map[string]any) (any, error) {
	role := stringArg(args, "role", "reader")
	if role != "reader" && role != "writer" && role != "commenter" {
		return nil, errors.New("role must be reader, writer, or commenter")
	}
	body := map[string]any{"role": role}
	if email := strings.TrimSpace(stringArg(args, "email", "")); email != "" {
		if _, err := mail.ParseAddress(email); err != nil || strings.ContainsAny(email, "\r\n") {
			return nil, errors.New("email must be a valid address")
		}
		body["type"], body["emailAddress"] = "user", email
	} else {
		if !boolArg(args, "anyone_with_link_acknowledged", false) {
			return nil, errors.New("anyone_with_link_acknowledged must be true for a public link")
		}
		body["type"], body["allowFileDiscovery"] = "anyone", false
	}
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	capabilities, err := d.get(ctx, "/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "fields": {"capabilities(canShare)"}})
	if err != nil {
		return nil, err
	}
	if value, ok := capabilities["capabilities"].(map[string]any); ok {
		if canShare, present := value["canShare"].(bool); present && !canShare {
			return nil, errors.New("Drive reports that the current user cannot share this file")
		}
	}
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files/"+id+"/permissions", url.Values{"supportsAllDrives": {"true"}, "sendNotificationEmail": {"true"}, "fields": {"*"}}, body)
}

func (d *Dispatcher) driveShortcut(ctx context.Context, args map[string]any) (any, error) {
	target := stringArg(args, "target_file_id", "")
	if target == "" {
		return nil, errors.New("target_file_id is required")
	}
	name := stringArg(args, "name", "")
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("name is required")
	}
	body := map[string]any{"name": name, "mimeType": "application/vnd.google-apps.shortcut", "shortcutDetails": map[string]any{"targetId": target}}
	if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
		body["parents"] = []string{parent}
	}
	return d.getJSON(ctx, http.MethodPost, "/drive/v3/files", url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, body)
}

func (d *Dispatcher) driveUpdate(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	name := stringArg(args, "name", "")
	addParents := driveParentIDs(stringArg(args, "add_parents", ""))
	removeParents := driveParentIDs(stringArg(args, "remove_parents", ""))
	if strings.TrimSpace(name) == "" && len(addParents) == 0 && len(removeParents) == 0 && strings.TrimSpace(stringArg(args, "modified_time", "")) == "" {
		return nil, errors.New("nothing to update: supply name, parent change or modified_time")
	}
	if len(addParents) > 1 {
		return nil, errors.New("add_parents may contain only one parent ID")
	}
	if len(removeParents) > 1 {
		return nil, errors.New("remove_parents may contain only one parent ID")
	}
	if len(addParents) == 1 && len(removeParents) == 1 && addParents[0] == removeParents[0] {
		return nil, errors.New("add_parents and remove_parents must identify different folders")
	}
	body := map[string]any{}
	if name != "" {
		body["name"] = name
	}
	addDriveTimes(body, args)
	query := url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}
	if len(addParents) == 1 {
		query.Set("addParents", addParents[0])
	}
	if len(removeParents) == 1 {
		query.Set("removeParents", removeParents[0])
	}
	return d.getJSON(ctx, http.MethodPatch, "/drive/v3/files/"+id, query, body)
}

func driveParentIDs(raw string) []string {
	parts := strings.Split(raw, ",")
	parents := make([]string, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			parents = append(parents, value)
		}
	}
	return parents
}

func (d *Dispatcher) driveUpload(ctx context.Context, args map[string]any) (any, error) {
	source, defaultName, err := d.openUploadSource(args)
	if err != nil {
		return nil, fmt.Errorf("open source: %w", err)
	}
	defer source.file.Close()
	name := stringArg(args, "name", defaultName)
	contentType := uploadMIMEType(name)
	metadata := map[string]any{"name": name, "mimeType": contentType}
	if metadata["name"] == "" {
		metadata["name"] = "untitled"
	}
	if allocatedID := stringArg(args, "__allocated_file_id", ""); allocatedID != "" {
		metadata["id"] = allocatedID
	}
	if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
		metadata["parents"] = []string{parent}
	}
	addDriveTimes(metadata, args)
	result, err := d.API.ResumableUploadReader(ctx, http.MethodPost, "https://www.googleapis.com/upload/drive/v3/files", url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, metadata, contentType, source.file, source.size)
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	if err := verifyDriveChecksum(result, source.digest[:]); err != nil {
		return nil, unknownDriveWriteError(err)
	}
	fileID := stringArg(result, "id", stringArg(args, "__allocated_file_id", ""))
	if fileID == "" {
		return nil, unknownDriveWriteError(errors.New("Drive upload response did not include a file ID for content readback"))
	}
	if err := d.verifyDriveContentReadback(ctx, fileID, source.size, source.digest[:], contentType); err != nil {
		return nil, err
	}
	result["sha256"] = hex.EncodeToString(source.digest[:])
	result["size"] = source.size
	result["content_verified"] = true
	return result, nil
}

func uploadMIMEType(name string) string {
	if value := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); value != "" {
		return value
	}
	return "application/octet-stream"
}

func (d *Dispatcher) driveMultipart(ctx context.Context, fileID string, args map[string]any, data []byte, mimeType string) (any, error) {
	metadata := map[string]any{"name": stringArg(args, "name", filepath.Base(stringArg(args, "local_path", ""))), "mimeType": mimeType}
	if metadata["name"] == "" {
		metadata["name"] = "untitled"
	}
	if allocatedID := stringArg(args, "__allocated_file_id", ""); allocatedID != "" {
		metadata["id"] = allocatedID
	}
	if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
		metadata["parents"] = []string{parent}
	}
	addDriveTimes(metadata, args)
	endpoint := "https://www.googleapis.com/upload/drive/v3/files"
	if fileID != "" {
		endpoint += "/" + fileID
	}
	result, err := d.API.ResumableUpload(ctx, http.MethodPost, endpoint, url.Values{"supportsAllDrives": {"true"}, "fields": {"*"}}, metadata, mimeType, data)
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	digest := sha256.Sum256(data)
	if err := verifyDriveChecksum(result, digest[:]); err != nil {
		return nil, unknownDriveWriteError(err)
	}
	readbackID := stringArg(result, "id", stringArg(args, "__allocated_file_id", fileID))
	if readbackID == "" {
		return nil, unknownDriveWriteError(errors.New("Drive create response did not include a file ID for content readback"))
	}
	if err := d.verifyDriveContentReadback(ctx, readbackID, int64(len(data)), digest[:], mimeType); err != nil {
		return nil, err
	}
	result["sha256"] = hex.EncodeToString(digest[:])
	result["size"] = len(data)
	result["content_verified"] = true
	return result, nil
}

func driveInlineContent(args map[string]any) ([]byte, error) {
	contentValue, hasContent := args["content"]
	legacyValue, hasLegacy := args["text_content"]
	if hasContent && hasLegacy && contentValue != nil && legacyValue != nil && !reflect.DeepEqual(contentValue, legacyValue) {
		return nil, errors.New("content and text_content must match when both are supplied")
	}
	value := contentValue
	if !hasContent || value == nil {
		value = legacyValue
	}
	if value == nil {
		return []byte{}, nil
	}
	switch typed := value.(type) {
	case string:
		data := []byte(typed)
		if len(data) > 5*1024*1024 {
			return nil, errors.New("inline Drive content exceeds 5 MB; use google_drive_upload")
		}
		return data, nil
	case []byte:
		data := append([]byte(nil), typed...)
		if len(data) > 5*1024*1024 {
			return nil, errors.New("inline Drive content exceeds 5 MB; use google_drive_upload")
		}
		return data, nil
	default:
		return nil, errors.New("content must be a UTF-8 string")
	}
}

func driveSourcePath(args map[string]any) string {
	if path := strings.TrimSpace(stringArg(args, "source", "")); path != "" {
		return path
	}
	return strings.TrimSpace(stringArg(args, "local_path", ""))
}

func unknownDriveWriteError(err error) error {
	if err == nil || errors.Is(err, staging.ErrUnknownOutcome) {
		return err
	}
	return fmt.Errorf("%w: %v", staging.ErrUnknownOutcome, err)
}

func (d *Dispatcher) verifyDriveContentReadback(ctx context.Context, fileID string, expectedSize int64, expectedDigest []byte, expectedMIME string) error {
	metadata, err := d.get(ctx, "/drive/v3/files/"+url.PathEscape(fileID), url.Values{
		"supportsAllDrives": {"true"},
		"fields":            {"id,size,sha256Checksum,mimeType"},
	})
	if err != nil {
		return unknownDriveWriteError(fmt.Errorf("Drive content readback failed: %w", err))
	}
	actualSize, ok := driveMetadataSize(metadata["size"])
	if !ok {
		return unknownDriveWriteError(errors.New("Drive content readback omitted size"))
	}
	if actualSize != expectedSize {
		return unknownDriveWriteError(fmt.Errorf("Drive content length mismatch: expected %d, got %d", expectedSize, actualSize))
	}
	actualChecksum := strings.TrimSpace(stringArg(metadata, "sha256Checksum", ""))
	expectedChecksum := hex.EncodeToString(expectedDigest)
	if actualChecksum == "" {
		return unknownDriveWriteError(errors.New("Drive content readback omitted sha256Checksum"))
	}
	if !strings.EqualFold(actualChecksum, expectedChecksum) {
		return unknownDriveWriteError(fmt.Errorf("Drive content checksum mismatch: expected %s, got %s", expectedChecksum, actualChecksum))
	}
	if expectedMIME != "" {
		actualMIME := strings.TrimSpace(stringArg(metadata, "mimeType", ""))
		if actualMIME == "" {
			return unknownDriveWriteError(errors.New("Drive content readback omitted mimeType"))
		}
		if actualMIME != expectedMIME {
			return unknownDriveWriteError(fmt.Errorf("Drive content MIME mismatch: expected %s, got %s", expectedMIME, actualMIME))
		}
	}
	return nil
}

func driveMetadataSize(value any) (int64, bool) {
	switch typed := value.(type) {
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed, err == nil && parsed >= 0
	case float64:
		if typed < 0 || typed != float64(int64(typed)) {
			return 0, false
		}
		return int64(typed), true
	case int:
		return int64(typed), typed >= 0
	case int64:
		return typed, typed >= 0
	case json.Number:
		parsed, err := strconv.ParseInt(typed.String(), 10, 64)
		return parsed, err == nil && parsed >= 0
	default:
		return 0, false
	}
}

func verifyDriveChecksum(result map[string]any, digest []byte) error {
	expected := hex.EncodeToString(digest)
	remote := strings.TrimSpace(stringArg(result, "sha256Checksum", ""))
	if remote == "" {
		result["sha256_verified"] = nil
		return nil
	}
	if !strings.EqualFold(remote, expected) {
		return fmt.Errorf("Drive SHA-256 checksum mismatch: expected %s, got %s", expected, remote)
	}
	result["sha256_verified"] = true
	return nil
}

func (d *Dispatcher) docsCreate(ctx context.Context, args map[string]any) (any, error) {
	result, err := d.getJSONService(ctx, http.MethodPost, "https://docs.googleapis.com/v1/documents", nil, map[string]any{"title": stringArg(args, "title", "Untitled document")})
	if err != nil {
		return nil, err
	}
	document, _ := result.(map[string]any)
	id := stringArg(document, "documentId", "")
	if body := stringArg(args, "body", ""); id != "" && body != "" {
		_, err = d.getJSONService(ctx, http.MethodPost, "https://docs.googleapis.com/v1/documents/"+url.PathEscape(id)+":batchUpdate", nil, map[string]any{"requests": []any{map[string]any{"insertText": map[string]any{"location": map[string]any{"index": 1}, "text": body}}}})
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cleanupErr := d.API.DoJSON(cleanupCtx, http.MethodPatch, "/drive/v3/files/"+url.PathEscape(id), url.Values{"supportsAllDrives": {"true"}}, map[string]any{"trashed": true}, nil)
			if cleanupErr != nil {
				return nil, fmt.Errorf("insert initial document body for document %q: %w; cleanup failed: %v", id, err, cleanupErr)
			}
			return nil, fmt.Errorf("insert initial document body for document %q: %w; created document was moved to trash", id, err)
		}
	}
	return result, err
}

func (d *Dispatcher) docsAppend(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "document_id")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"requests": []any{map[string]any{"insertText": map[string]any{"endOfSegmentLocation": map[string]any{}, "text": stringArg(args, "text", "")}}}}
	return d.getJSONService(ctx, http.MethodPost, "https://docs.googleapis.com/v1/documents/"+id+":batchUpdate", nil, body)
}

func (d *Dispatcher) docsUpdate(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "document_id")
	if err != nil {
		return nil, err
	}
	return d.getJSONService(ctx, http.MethodPost, "https://docs.googleapis.com/v1/documents/"+id+":batchUpdate", nil, map[string]any{"requests": args["requests"]})
}

func (d *Dispatcher) gmailModifyLabels(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "message_id")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"addLabelIds": splitCSV(args["add_label_ids"]), "removeLabelIds": splitCSV(args["remove_label_ids"])}
	return d.getJSONService(ctx, http.MethodPost, "https://gmail.googleapis.com/gmail/v1/users/me/messages/"+id+"/modify", nil, body)
}

func (d *Dispatcher) gmailSend(ctx context.Context, args map[string]any) (any, error) {
	to := strings.TrimSpace(stringArg(args, "to", ""))
	if to == "" {
		return nil, errors.New("to is required")
	}
	subject := strings.TrimSpace(stringArg(args, "subject", ""))
	bodyText := stringArg(args, "body", "")
	if subject == "" {
		return nil, errors.New("subject must be non-empty")
	}
	if strings.TrimSpace(bodyText) == "" {
		return nil, errors.New("body must be non-empty")
	}
	toHeader, err := parseEmailHeader(to, "to")
	if err != nil {
		return nil, err
	}
	lines := []string{"To: " + toHeader, "Subject: " + mime.QEncoding.Encode("UTF-8", subject)}
	for _, header := range []string{"cc", "bcc"} {
		if value := strings.TrimSpace(stringArg(args, header, "")); value != "" {
			parsed, parseErr := parseEmailHeader(value, header)
			if parseErr != nil {
				return nil, parseErr
			}
			lines = append(lines, titleHeader(header)+": "+parsed)
		}
	}
	raw := strings.Join(lines, "\r\n") + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + bodyText
	encoded := base64.RawURLEncoding.EncodeToString([]byte(raw))
	return d.getJSON(ctx, http.MethodPost, "/gmail/v1/users/me/messages/send", nil, map[string]any{"raw": encoded})
}

func parseEmailHeader(value, field string) (string, error) {
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("%s contains a forbidden line break", field)
	}
	addresses, err := mail.ParseAddressList(value)
	if err != nil || len(addresses) == 0 {
		return "", fmt.Errorf("%s must contain valid email addresses", field)
	}
	parts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		parts = append(parts, address.String())
	}
	return strings.Join(parts, ", "), nil
}

func (d *Dispatcher) calendarCreate(ctx context.Context, args map[string]any) (any, error) {
	body := calendarEventBody(args)
	if stringArg(args, "summary", "") == "" || stringArg(args, "start", "") == "" || stringArg(args, "end", "") == "" {
		return nil, errors.New("summary, start, and end are required")
	}
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	return d.getJSON(ctx, http.MethodPost, "/calendar/v3/calendars/"+calendarID+"/events", url.Values{"sendUpdates": {"all"}}, body)
}

func (d *Dispatcher) calendarDelete(ctx context.Context, args map[string]any) (any, error) {
	eventID, err := escapedID(args, "event_id")
	if err != nil {
		return nil, err
	}
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	if err := d.API.DoJSON(ctx, http.MethodDelete, "/calendar/v3/calendars/"+calendarID+"/events/"+eventID, url.Values{"sendUpdates": {"all"}}, nil, nil); err != nil {
		return nil, err
	}
	return map[string]any{"event_id": args["event_id"], "deleted": true}, nil
}

func (d *Dispatcher) calendarPatch(ctx context.Context, args map[string]any) (any, error) {
	eventID, err := escapedID(args, "event_id")
	if err != nil {
		return nil, err
	}
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	body := calendarEventBody(args)
	if len(body) == 0 {
		return nil, errors.New("at least one event field is required")
	}
	return d.getJSON(ctx, http.MethodPatch, "/calendar/v3/calendars/"+calendarID+"/events/"+eventID, url.Values{"sendUpdates": {"all"}}, body)
}

func (d *Dispatcher) calendarRespond(ctx context.Context, args map[string]any) (any, error) {
	eventID, err := escapedID(args, "event_id")
	if err != nil {
		return nil, err
	}
	calendarID := url.PathEscape(stringArg(args, "calendar_id", "primary"))
	event, err := d.get(ctx, "/calendar/v3/calendars/"+calendarID+"/events/"+eventID, nil)
	if err != nil {
		return nil, err
	}
	attendees, _ := event["attendees"].([]any)
	response := stringArg(args, "response", "accepted")
	allowedResponses := map[string]bool{"accepted": true, "declined": true, "tentative": true, "needsAction": true}
	if !allowedResponses[response] {
		return nil, errors.New("response must be accepted, declined, tentative, or needsAction")
	}
	foundSelf := false
	for _, item := range attendees {
		attendee, ok := item.(map[string]any)
		if ok && boolArg(attendee, "self", false) {
			foundSelf = true
			attendee["responseStatus"] = response
		}
	}
	if !foundSelf {
		return nil, errors.New("current user is not an attendee on this event")
	}
	return d.getJSON(ctx, http.MethodPatch, "/calendar/v3/calendars/"+calendarID+"/events/"+eventID, url.Values{"sendUpdates": {"all"}}, map[string]any{"attendees": attendees})
}

func (d *Dispatcher) slidesCreate(ctx context.Context, args map[string]any) (any, error) {
	return d.getJSONService(ctx, http.MethodPost, "https://slides.googleapis.com/v1/presentations", nil, map[string]any{"title": stringArg(args, "title", "Untitled presentation")})
}

func (d *Dispatcher) slidesUpdate(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "presentation_id")
	if err != nil {
		return nil, err
	}
	return d.getJSONService(ctx, http.MethodPost, "https://slides.googleapis.com/v1/presentations/"+id+":batchUpdate", nil, map[string]any{"requests": args["requests"]})
}

func (d *Dispatcher) tasksCreate(ctx context.Context, args map[string]any) (any, error) {
	listID, err := escapedID(args, "tasklist_id")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"title": stringArg(args, "title", ""), "notes": stringArg(args, "notes", "")}
	if due := stringArg(args, "due", ""); due != "" {
		body["due"] = due
	}
	return d.getJSONService(ctx, http.MethodPost, "https://tasks.googleapis.com/tasks/v1/lists/"+listID+"/tasks", nil, body)
}

func (d *Dispatcher) tasksDelete(ctx context.Context, args map[string]any) (any, error) {
	listID, err := escapedID(args, "tasklist_id")
	if err != nil {
		return nil, err
	}
	taskID, err := escapedID(args, "task_id")
	if err != nil {
		return nil, err
	}
	if err := d.API.DoJSONAt(ctx, http.MethodDelete, "https://tasks.googleapis.com/tasks/v1/lists/"+listID+"/tasks/"+taskID, nil, nil, nil); err != nil {
		return nil, err
	}
	return map[string]any{"tasklist_id": args["tasklist_id"], "task_id": args["task_id"], "deleted": true}, nil
}

func (d *Dispatcher) tasksUpdate(ctx context.Context, args map[string]any) (any, error) {
	listID, err := escapedID(args, "tasklist_id")
	if err != nil {
		return nil, err
	}
	taskID, err := escapedID(args, "task_id")
	if err != nil {
		return nil, err
	}
	status := stringArg(args, "status", "completed")
	if status != "completed" && status != "needsAction" {
		return nil, errors.New("status must be completed or needsAction")
	}
	body := map[string]any{"status": status}
	for _, key := range []string{"status", "title", "notes", "due"} {
		if key == "status" {
			continue
		}
		if value := stringArg(args, key, ""); value != "" {
			body[key] = value
		}
	}
	return d.getJSONService(ctx, http.MethodPatch, "https://tasks.googleapis.com/tasks/v1/lists/"+listID+"/tasks/"+taskID, nil, body)
}

func (d *Dispatcher) chatMarkRead(ctx context.Context, args map[string]any, read bool) (any, error) {
	space, err := resourcePathArg(args, "space_name")
	if err != nil {
		return nil, err
	}
	spaceID := strings.TrimPrefix(space, "spaces/")
	name := "users/me/spaces/" + spaceID + "/spaceReadState"
	mark := time.Now().UTC().Format(time.RFC3339Nano)
	if !read {
		latest, err := d.getAt(ctx, "https://chat.googleapis.com", "/v1/"+space+"/messages", url.Values{"pageSize": {"1"}, "orderBy": {"createTime DESC"}})
		if err != nil {
			return nil, err
		}
		messages, _ := latest["messages"].([]any)
		if len(messages) == 0 {
			return nil, errors.New("space has no messages to mark unread")
		}
		message, _ := messages[0].(map[string]any)
		created, _ := message["createTime"].(string)
		when, parseErr := time.Parse(time.RFC3339Nano, created)
		if parseErr != nil {
			return nil, fmt.Errorf("parse latest Chat message time: %w", parseErr)
		}
		mark = when.Add(-time.Second).UTC().Format(time.RFC3339Nano)
	}
	return d.getJSONService(ctx, http.MethodPatch, "https://chat.googleapis.com/v1/"+name, url.Values{"updateMask": {"lastReadTime"}}, map[string]any{"name": name, "lastReadTime": mark})
}

func (d *Dispatcher) chatSend(ctx context.Context, args map[string]any) (any, error) {
	space, err := resourcePathArg(args, "space_name")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"text": stringArg(args, "text", "")}
	query := url.Values{}
	threadKey := stringArg(args, "thread_key", "")
	threadName := stringArg(args, "thread_name", "")
	if threadKey != "" && threadName != "" {
		return nil, errors.New("pass thread_key or thread_name, not both")
	}
	if threadKey != "" {
		if len(threadKey) > 64 || strings.ContainsAny(threadKey, "\r\n") {
			return nil, errors.New("thread_key must be at most 64 characters without line breaks")
		}
		body["thread"] = map[string]any{"threadKey": threadKey}
		query.Set("messageReplyOption", "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD")
	} else if threadName != "" {
		body["thread"] = map[string]any{"name": threadName}
		query.Set("messageReplyOption", "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD")
	}
	return d.getJSONService(ctx, http.MethodPost, "https://chat.googleapis.com/v1/"+space+"/messages", query, body)
}

func (d *Dispatcher) meetCreateSpace(ctx context.Context, args map[string]any) (any, error) {
	body := map[string]any{}
	if config, ok := args["config"].(map[string]any); ok && config != nil {
		body["config"] = config
	}
	return d.getJSONService(ctx, http.MethodPost, "https://meet.googleapis.com/v2/spaces", nil, body)
}

func (d *Dispatcher) getJSON(ctx context.Context, method, path string, query url.Values, body any) (any, error) {
	var result map[string]any
	if err := d.API.DoJSON(ctx, method, path, query, body, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *Dispatcher) getJSONService(ctx context.Context, method, endpoint string, query url.Values, body any) (any, error) {
	var result map[string]any
	if err := d.API.DoJSONAt(ctx, method, endpoint, query, body, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func addDriveTimes(body, args map[string]any) {
	if value := stringArg(args, "created_time", ""); value != "" {
		body["createdTime"] = value
	}
	if value := stringArg(args, "modified_time", ""); value != "" {
		body["modifiedTime"] = value
	}
}

func calendarEventBody(args map[string]any) map[string]any {
	body := map[string]any{}
	for _, key := range []string{"summary", "description", "location", "visibility"} {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			body[key] = value
		}
	}
	if start := stringArg(args, "start", ""); start != "" {
		body["start"] = calendarTimeValue(start)
	}
	if end := stringArg(args, "end", ""); end != "" {
		body["end"] = calendarTimeValue(end)
	}
	if attendees := calendarAttendees(args["attendees"]); len(attendees) > 0 {
		body["attendees"] = attendees
	}
	return body
}

func calendarAttendees(value any) []any {
	var raw []string
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "__unchanged__" {
			return nil
		}
		raw = strings.Split(typed, ",")
	case []string:
		raw = typed
	case []any:
		for _, item := range typed {
			switch entry := item.(type) {
			case string:
				raw = append(raw, entry)
			case map[string]any:
				if email := strings.TrimSpace(stringArg(entry, "email", "")); email != "" {
					raw = append(raw, email)
				}
			}
		}
	}
	attendees := make([]any, 0, len(raw))
	for _, email := range raw {
		if email = strings.TrimSpace(email); email != "" {
			attendees = append(attendees, map[string]any{"email": email})
		}
	}
	return attendees
}

func calendarTimeValue(value string) map[string]any {
	if len(value) == 10 && !strings.Contains(value, "T") {
		return map[string]any{"date": value}
	}
	return map[string]any{"dateTime": value}
}

func splitCSV(value any) []string {
	var parts []string
	switch typed := value.(type) {
	case string:
		parts = strings.Split(typed, ",")
	case []string:
		parts = typed
	case []any:
		for _, item := range typed {
			if text, ok := item.(string); ok {
				parts = append(parts, text)
			}
		}
	default:
		return []string{}
	}
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}

type uploadSource struct {
	file   *os.File
	size   int64
	digest [32]byte
}

func (d *Dispatcher) openUploadSource(args map[string]any) (uploadSource, string, error) {
	path := driveSourcePath(args)
	if path == "" {
		return uploadSource{}, "", errors.New("source or local_path is required")
	}
	expectedSHA := strings.TrimSpace(stringArg(args, "__staged_sha256", ""))
	expectedSize, hasExpectedSize := int64Arg(args, "__staged_size")
	if !hasExpectedSize {
		expectedSize = -1
	}
	if IsUploadURI(path) {
		if d == nil || d.Uploads == nil {
			return uploadSource{}, "", errors.New("upload blob store is not configured")
		}
		id, err := ParseUploadID(path)
		if err != nil {
			return uploadSource{}, "", err
		}
		owner := strings.TrimSpace(stringArg(args, "__upload_owner", ""))
		source, meta, err := d.Uploads.Open(id, owner, expectedSHA, expectedSize)
		if err != nil {
			return uploadSource{}, "", err
		}
		return source, meta.Name, nil
	}
	source, err := d.openUploadFile(path)
	if err != nil {
		return uploadSource{}, "", err
	}
	if hasExpectedSize && source.size != expectedSize {
		_ = source.file.Close()
		return uploadSource{}, "", errors.New("local file size changed since staging; stage the write again")
	}
	if expectedSHA != "" && !strings.EqualFold(hex.EncodeToString(source.digest[:]), expectedSHA) {
		_ = source.file.Close()
		return uploadSource{}, "", errors.New("local file SHA-256 changed since staging; stage the write again")
	}
	return source, filepath.Base(path), nil
}

func (d *Dispatcher) openUploadFile(path string) (uploadSource, error) {
	resolved, _, maxBytes, err := d.validateUploadPath(path)
	if err != nil {
		return uploadSource{}, err
	}
	file, err := os.Open(resolved)
	if err != nil {
		return uploadSource{}, fmt.Errorf("open local_path: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return uploadSource{}, fmt.Errorf("stat local_path: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return uploadSource{}, errors.New("local_path must reference a regular file")
	}
	if info.Size() > maxBytes {
		_ = file.Close()
		return uploadSource{}, fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	digest := sha256.New()
	written, err := io.Copy(digest, io.LimitReader(file, maxBytes+1))
	if err != nil {
		_ = file.Close()
		return uploadSource{}, fmt.Errorf("hash local_path: %w", err)
	}
	if written > maxBytes {
		_ = file.Close()
		return uploadSource{}, fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	if written != info.Size() {
		_ = file.Close()
		return uploadSource{}, errors.New("local_path changed while reading for upload")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return uploadSource{}, fmt.Errorf("rewind local_path: %w", err)
	}
	var checksum [32]byte
	copy(checksum[:], digest.Sum(nil))
	return uploadSource{file: file, size: written, digest: checksum}, nil
}

func titleHeader(value string) string {
	if value == "" {
		return value
	}
	return strings.ToUpper(value[:1]) + value[1:]
}
