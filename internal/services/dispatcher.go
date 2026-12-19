package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cikeyz/google-workspace-mcp/internal/fallback"
	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
)

var ErrUnavailable = errors.New("google api client is not configured")
var ErrWriteRequiresStage = errors.New("write tool must be staged before dispatch")

// Dispatcher contains the user-level REST handlers shared by the MCP layer.
// Mutating tools are intentionally absent until their staged commit handler is
// wired. An absent handler returns an explicit error and never performs a call.
type Dispatcher struct {
	API    *googleapi.Client
	Hosted *HostedRouter
}

func New(api *googleapi.Client) *Dispatcher { return &Dispatcher{API: api} }

// NewWithHosted enables hosted MCP routing while retaining the local REST
// dispatcher as the explicit fallback path.
func NewWithHosted(api *googleapi.Client, hosted *HostedRouter) *Dispatcher {
	return &Dispatcher{API: api, Hosted: hosted}
}

func (d *Dispatcher) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if d == nil || d.API == nil {
		return nil, ErrUnavailable
	}
	if isMutationTool(name) {
		return nil, ErrWriteRequiresStage
	}
	if d.Hosted != nil {
		if descriptor, ok := d.Hosted.Descriptor(name); ok && descriptor.Routing.PreferredBackend == "hosted_mcp" {
			if descriptor.Mutability == "write" || descriptor.Mutability == "local_write" {
				return nil, ErrWriteRequiresStage
			}
			maxAttempts := d.Hosted.Policy().MaxRetries
			if maxAttempts < 1 {
				maxAttempts = 1
			}
			var lastErr error
			for attempts := 1; attempts <= maxAttempts; attempts++ {
				result, attempted, err := d.Hosted.Call(ctx, descriptor, args)
				if !attempted {
					break
				}
				if err == nil {
					return result, nil
				}
				lastErr = err
				decision := fallback.Decide(fallback.Request{
					Operation: name,
					ReadOnly:  descriptor.Annotations.ReadOnly,
					Attempts:  attempts,
					Error:     err,
				}, fallback.Policy{
					MaxRetries:             maxAttempts,
					AllowQuotaRESTFallback: d.Hosted.Policy().AllowQuotaRESTFallback,
				})
				if decision.UseFallback {
					break
				}
				if !decision.Retry {
					return nil, fmt.Errorf("hosted MCP %s: %w", name, err)
				}
			}
			if lastErr != nil {
				return d.callLocalAfterHostedFailure(ctx, name, args, descriptor, lastErr)
			}
		}
	}
	return d.callLocal(ctx, name, args)
}

func isMutationTool(name string) bool {
	switch name {
	case "google_sheets_append", "google_sheets_create", "google_sheets_insert_dimension", "google_sheets_update",
		"google_drive_comment_create", "google_drive_comment_reply", "google_drive_copy", "google_drive_create_file", "google_drive_create_folder", "google_drive_label_modify", "google_drive_metadata_update", "google_drive_permission_remove", "google_drive_replace_content", "google_drive_restore", "google_drive_revision_pin", "google_drive_share", "google_drive_shortcut", "google_drive_trash", "google_drive_update", "google_drive_upload",
		"google_docs_append", "google_docs_create", "google_docs_update", "google_gmail_modify_labels", "google_gmail_send", "google_calendar_create", "google_calendar_delete", "google_calendar_patch", "google_calendar_respond", "google_slides_create", "google_slides_update", "google_tasks_create", "google_tasks_delete", "google_tasks_update", "google_chat_mark_read", "google_chat_mark_unread", "google_chat_send", "google_meet_create_space":
		return true
	default:
		return false
	}
}

func (d *Dispatcher) callLocalAfterHostedFailure(ctx context.Context, name string, args map[string]any, descriptor registry.LegacyTool, hostedErr error) (any, error) {
	decision := fallback.Decide(fallback.Request{Operation: name, ReadOnly: descriptor.Annotations.ReadOnly, Attempts: d.Hosted.Policy().MaxRetries, Error: hostedErr}, fallback.Policy{MaxRetries: d.Hosted.Policy().MaxRetries, AllowQuotaRESTFallback: d.Hosted.Policy().AllowQuotaRESTFallback})
	if decision.UseFallback {
		return d.callLocal(ctx, name, args)
	}
	return nil, fmt.Errorf("hosted MCP %s: %w", name, hostedErr)
}

func (d *Dispatcher) callLocal(ctx context.Context, name string, args map[string]any) (any, error) {
	switch name {
	case "google_auth_status":
		return map[string]any{"authenticated": true, "backend": "google_rest"}, nil
	case "google_drive_search":
		return d.driveSearch(ctx, args)
	case "google_drive_get":
		return d.driveGet(ctx, args)
	case "google_drive_permissions":
		return d.drivePermissions(ctx, args)
	case "google_drive_about":
		return d.driveAbout(ctx, args)
	case "google_drive_changes_start":
		return d.driveChangesStart(ctx, args)
	case "google_drive_changes":
		return d.driveChanges(ctx, args)
	case "google_drive_revisions":
		return d.driveRevisions(ctx, args)
	case "google_drive_comments":
		return d.driveComments(ctx, args)
	case "google_drive_file_labels":
		return d.driveFileLabels(ctx, args)
	case "google_drive_shared_drives":
		return d.driveSharedDrives(ctx, args)
	case "google_drive_recent":
		return d.driveRecent(ctx, args)
	case "google_drive_read_content":
		return d.driveReadContent(ctx, args)
	case "google_drive_download":
		return d.driveDownload(ctx, args)
	case "google_drive_revision_download":
		return d.driveRevisionDownload(ctx, args)
	case "google_sheets_metadata":
		return d.sheetsMetadata(ctx, args)
	case "google_sheets_read":
		return d.sheetsRead(ctx, args)
	case "google_sheets_conditional_formats":
		return d.sheetsConditionalFormats(ctx, args)
	case "google_docs_read":
		return d.docsRead(ctx, args)
	case "google_forms_list":
		return d.formsList(ctx, args)
	case "google_forms_get":
		return d.formsGet(ctx, args)
	case "google_forms_responses":
		return d.formsResponses(ctx, args)
	case "google_gmail_search":
		return d.gmailSearch(ctx, args)
	case "google_gmail_get":
		return d.gmailGet(ctx, args)
	case "google_gmail_thread_get":
		return d.gmailThreadGet(ctx, args)
	case "google_gmail_labels_list":
		return d.gmailLabelsList(ctx, args)
	case "google_gmail_search_threads":
		return d.gmailSearchThreads(ctx, args)
	case "google_gmail_attachment_download":
		return d.gmailAttachmentDownload(ctx, args)
	case "google_calendar_list":
		return d.calendarList(ctx, args)
	case "google_calendar_get":
		return d.calendarGet(ctx, args)
	case "google_calendar_freebusy":
		return d.calendarFreeBusy(ctx, args)
	case "google_calendar_list_calendars":
		return d.calendarListCalendars(ctx, args)
	case "google_calendar_search_events":
		return d.calendarSearchEvents(ctx, args)
	case "google_calendar_suggest_time":
		return d.calendarSuggestTime(ctx, args)
	case "google_people_contacts":
		return d.peopleContacts(ctx, args)
	case "google_people_search":
		return d.peopleSearch(ctx, args)
	case "google_people_get":
		return d.peopleGet(ctx, args)
	case "google_people_profile":
		return d.peopleProfile(ctx, args)
	case "google_people_search_contacts":
		return d.peopleSearchContacts(ctx, args)
	case "google_slides_get":
		return d.slidesGet(ctx, args)
	case "google_tasks_lists":
		return d.tasksLists(ctx, args)
	case "google_tasks_list":
		return d.tasksList(ctx, args)
	case "google_tasks_get":
		return d.tasksGet(ctx, args)
	case "google_chat_spaces":
		return d.chatSpaces(ctx, args)
	case "google_chat_messages":
		return d.chatMessages(ctx, args)
	case "google_chat_members":
		return d.chatMembers(ctx, args)
	case "google_chat_search_conversations":
		return d.chatSearchConversations(ctx, args)
	case "google_meet_get_space":
		return d.meetGetSpace(ctx, args)
	case "google_universal_search":
		return d.universalSearch(ctx, args)
	default:
		return nil, fmt.Errorf("tool %q is registered but its Go handler is not implemented", name)
	}
}

func (d *Dispatcher) CallHostedCapability(ctx context.Context, capability registry.UniqueHostedCapability, args map[string]any) (any, error) {
	if d == nil || d.Hosted == nil {
		return nil, ErrUnavailable
	}
	result, attempted, err := d.Hosted.CallCapability(ctx, capability, args)
	if !attempted {
		return nil, fmt.Errorf("hosted capability %q is not configured", capability.ProposedName)
	}
	if err != nil {
		return nil, fmt.Errorf("hosted MCP %s: %w", capability.ProposedName, err)
	}
	return result, nil
}

// AllocateDriveFileID reserves a Drive file ID without creating a remote
// file. Staged uploads use the ID to make an ambiguous commit inspectable and
// avoid silently creating a second file after a transport failure.
func (d *Dispatcher) AllocateDriveFileID(ctx context.Context) (string, error) {
	if d == nil || d.API == nil {
		return "", ErrUnavailable
	}
	result, err := d.get(ctx, "/drive/v3/files/generateIds", url.Values{"count": {"1"}, "space": {"drive"}, "supportsAllDrives": {"true"}})
	if err != nil {
		return "", err
	}
	ids, ok := result["ids"].([]any)
	if !ok || len(ids) == 0 {
		return "", errors.New("Drive did not return a pre-generated file ID")
	}
	id := strings.TrimSpace(fmt.Sprint(ids[0]))
	if id == "" {
		return "", errors.New("Drive returned an empty pre-generated file ID")
	}
	return id, nil
}

func (d *Dispatcher) get(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	return d.getAt(ctx, "", path, query)
}

func (d *Dispatcher) getAt(ctx context.Context, serviceBase, path string, query url.Values) (map[string]any, error) {
	var result map[string]any
	if serviceBase == "" {
		if err := d.API.DoJSON(ctx, http.MethodGet, path, query, nil, &result); err != nil {
			return nil, err
		}
		return result, nil
	}
	if err := d.API.DoJSONAt(ctx, http.MethodGet, serviceBase+path, query, nil, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func stringArg(args map[string]any, name, fallback string) string {
	if value, ok := args[name].(string); ok && value != "" {
		return value
	}
	return fallback
}

func intArg(args map[string]any, name string, fallback int) int {
	value, ok := args[name]
	if !ok {
		return fallback
	}
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case json.Number:
		parsed, err := strconv.Atoi(typed.String())
		if err == nil {
			return parsed
		}
	}
	return fallback
}

func boolArg(args map[string]any, name string, fallback bool) bool {
	if value, ok := args[name].(bool); ok {
		return value
	}
	return fallback
}

func queryString(query url.Values, key, value string) {
	if strings.TrimSpace(value) != "" {
		query.Set(key, value)
	}
}

func queryInt(query url.Values, key string, value int) {
	if value > 0 {
		query.Set(key, strconv.Itoa(value))
	}
}

func escapedID(args map[string]any, name string) (string, error) {
	id := strings.TrimSpace(stringArg(args, name, ""))
	if id == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return url.PathEscape(id), nil
}

func resourcePathArg(args map[string]any, name string) (string, error) {
	value := strings.TrimSpace(stringArg(args, name, ""))
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	parts := strings.Split(value, "/")
	for index, part := range parts {
		if part == "" {
			return "", fmt.Errorf("%s contains an empty path segment", name)
		}
		parts[index] = url.PathEscape(part)
	}
	return strings.Join(parts, "/"), nil
}
