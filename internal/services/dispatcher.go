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
	"time"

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
	API               *googleapi.Client
	Hosted            *HostedRouter
	Uploads           *UploadStore
	RequireUploadRoot bool
}

func New(api *googleapi.Client) *Dispatcher { return &Dispatcher{API: api} }

// NewWithHosted enables hosted MCP routing while retaining the local REST
// dispatcher as the explicit fallback path.
func NewWithHosted(api *googleapi.Client, hosted *HostedRouter) *Dispatcher {
	return &Dispatcher{API: api, Hosted: hosted}
}

// ValidateMutationArguments performs checks that must fail at stage time so a
// rejected operation never occupies the staged-write queue.
func (d *Dispatcher) ValidateMutationArguments(name string, args map[string]any) error {
	switch name {
	case "google_sheets_update", "google_sheets_append":
		if args == nil {
			return errors.New("arguments are required")
		}
		valueInputOption := strings.ToUpper(strings.TrimSpace(stringArg(args, "value_input_option", "RAW")))
		if valueInputOption != "RAW" && valueInputOption != "USER_ENTERED" {
			return errors.New("value_input_option must be RAW or USER_ENTERED")
		}
		// Preserve the canonical Google Sheets enum in the staged arguments.
		// Validation accepts case-insensitive input, while the API contract does
		// not guarantee that lowercase enum values are accepted.
		args["value_input_option"] = valueInputOption
		majorDimension := strings.ToUpper(strings.TrimSpace(stringArg(args, "major_dimension", "ROWS")))
		if majorDimension != "ROWS" {
			return errors.New("major_dimension must be ROWS")
		}
		args["major_dimension"] = majorDimension
		if name == "google_sheets_append" {
			insertDataOption := strings.ToUpper(strings.TrimSpace(stringArg(args, "insert_data_option", "INSERT_ROWS")))
			if insertDataOption != "INSERT_ROWS" && insertDataOption != "OVERWRITE" {
				return errors.New("insert_data_option must be INSERT_ROWS or OVERWRITE")
			}
			if insertDataOption == "OVERWRITE" && !boolArg(args, "overwrite_acknowledged", false) {
				return errors.New("OVERWRITE clobbers existing cells: overwrite_acknowledged must be true")
			}
			args["insert_data_option"] = insertDataOption
		}
		if valueInputOption == "USER_ENTERED" && !boolArg(args, "allow_formulas", false) {
			if row, col, value, ok := firstFormulaCell(args["values"]); ok {
				return fmt.Errorf("blocked formula-like cell under USER_ENTERED at row %d, col %d: %q; set allow_formulas=true to confirm", row, col, value)
			}
		}
	case "google_drive_permission_remove":
		if !boolArg(args, "removal_acknowledged", false) {
			return errors.New("removal_acknowledged must be true")
		}
	case "google_drive_replace_content":
		if !boolArg(args, "replace_acknowledged", false) {
			return errors.New("replace_acknowledged must be true")
		}
		if driveSourcePath(args) == "" {
			return errors.New("source or local_path is required")
		}
	case "google_drive_revision_pin":
		if !boolArg(args, "keep_forever_acknowledged", false) {
			return errors.New("keep_forever_acknowledged must be true")
		}
	case "google_drive_share":
		if strings.TrimSpace(stringArg(args, "email", "")) == "" && !boolArg(args, "anyone_with_link_acknowledged", false) {
			return errors.New("anyone_with_link_acknowledged must be true for a public link")
		}
	case "google_docs_update":
		destructive, err := validateDocsRequests(args["requests"])
		if err != nil {
			return err
		}
		if destructive && !boolArg(args, "destructive_acknowledged", false) {
			return errors.New("batch deletes or replaces document content: destructive_acknowledged must be true")
		}
	case "google_slides_update":
		destructive, deckWide, err := validateSlidesRequests(args["requests"])
		if err != nil {
			return err
		}
		if destructive && !boolArg(args, "destructive_acknowledged", false) {
			return errors.New("batch deletes Slides content or objects: destructive_acknowledged must be true")
		}
		if deckWide && !boolArg(args, "deck_wide_acknowledged", false) {
			return errors.New("deck-wide replaceAllText requires deck_wide_acknowledged=true or pageObjectIds")
		}
	case "google_drive_upload":
		path := driveSourcePath(args)
		if path == "" {
			return errors.New("source or local_path is required")
		}
	case "google_gmail_send":
		to := strings.TrimSpace(stringArg(args, "to", ""))
		if to == "" {
			return errors.New("to is required")
		}
		if _, err := parseEmailHeader(to, "to"); err != nil {
			return err
		}
		for _, header := range []string{"cc", "bcc"} {
			if value := strings.TrimSpace(stringArg(args, header, "")); value != "" {
				if _, err := parseEmailHeader(value, header); err != nil {
					return err
				}
			}
		}
		if strings.TrimSpace(stringArg(args, "subject", "")) == "" {
			return errors.New("subject must be non-empty")
		}
		if strings.TrimSpace(stringArg(args, "body", "")) == "" {
			return errors.New("body must be non-empty")
		}
	case "google_drive_create_file":
		if strings.TrimSpace(stringArg(args, "name", "")) == "" {
			return errors.New("name is required")
		}
		if _, hasCanonicalContent := args["content"]; hasCanonicalContent {
			if _, hasMIME := args["mime_type"]; !hasMIME {
				return errors.New("mime_type is required when content is supplied")
			}
		}
		if raw, exists := args["mime_type"]; exists && raw != nil {
			mimeType, ok := raw.(string)
			if !ok || strings.TrimSpace(mimeType) == "" {
				return errors.New("mime_type must be a non-empty string")
			}
		}
	}
	return nil
}

func firstFormulaCell(values any) (row, col int, value string, ok bool) {
	rows, ok := values.([]any)
	if !ok {
		return 0, 0, "", false
	}
	formulaLeads := "=+-@＝＋－＠"
	for rowIndex, rawRow := range rows {
		rowValues, ok := rawRow.([]any)
		if !ok {
			continue
		}
		for colIndex, rawValue := range rowValues {
			text, ok := rawValue.(string)
			if !ok {
				continue
			}
			trimmed := strings.TrimLeft(text, " \t\r\n")
			if trimmed == "" {
				continue
			}
			if strings.ContainsRune(formulaLeads, []rune(trimmed)[0]) || strings.HasPrefix(text, "\t") {
				if len([]rune(text)) > 80 {
					text = string([]rune(text)[:80])
				}
				return rowIndex + 1, colIndex + 1, text, true
			}
		}
	}
	return 0, 0, "", false
}

func docsRequestsDestructive(raw any) bool {
	destructive, _ := validateDocsRequests(raw)
	return destructive
}

var docsRequestTypes = map[string]struct{}{
	"insertText": {}, "deleteContentRange": {}, "replaceAllText": {}, "updateTextStyle": {},
}

var slidesRequestTypes = map[string]struct{}{
	"createSlide": {}, "insertText": {}, "deleteText": {}, "deleteObject": {},
	"replaceAllText": {}, "replaceAllShapesWithImage": {},
}

func validateRequestList(raw any, allowed map[string]struct{}, label string) ([]map[string]any, error) {
	requests, ok := raw.([]any)
	if !ok || len(requests) == 0 {
		return nil, fmt.Errorf("%s requests must be a non-empty list", label)
	}
	if len(requests) > 50 {
		return nil, fmt.Errorf("%s requests must contain at most 50 items", label)
	}
	validated := make([]map[string]any, 0, len(requests))
	for index, item := range requests {
		request, ok := item.(map[string]any)
		if !ok || len(request) != 1 {
			return nil, fmt.Errorf("%s request %d must be a single-key object", label, index)
		}
		for key := range request {
			if _, ok := allowed[key]; !ok {
				return nil, fmt.Errorf("unsupported %s request %q", label, key)
			}
		}
		validated = append(validated, request)
	}
	return validated, nil
}

func validateDocsRequests(raw any) (bool, error) {
	requests, err := validateRequestList(raw, docsRequestTypes, "Docs")
	if err != nil {
		return false, err
	}
	for _, request := range requests {
		for key := range request {
			switch key {
			case "deleteContentRange", "replaceAllText":
				return true, nil
			}
		}
	}
	return false, nil
}

func slidesRequestsSafety(raw any) (destructive, deckWide bool) {
	destructive, deckWide, _ = validateSlidesRequests(raw)
	return destructive, deckWide
}

func validateSlidesRequests(raw any) (destructive, deckWide bool, err error) {
	requests, err := validateRequestList(raw, slidesRequestTypes, "Slides")
	if err != nil {
		return false, false, err
	}
	for _, request := range requests {
		for key, rawValue := range request {
			switch key {
			case "deleteText", "deleteObject":
				destructive = true
			case "replaceAllText":
				destructive = true
				value, _ := rawValue.(map[string]any)
				if !hasAnyItems(value["pageObjectIds"]) {
					deckWide = true
				}
			case "replaceAllShapesWithImage":
				destructive = true
				value, _ := rawValue.(map[string]any)
				if !hasAnyItems(value["pageObjectIds"]) {
					deckWide = true
				}
			}
		}
	}
	return destructive, deckWide, nil
}

func hasAnyItems(value any) bool {
	switch items := value.(type) {
	case []any:
		if len(items) == 0 {
			return false
		}
		for _, item := range items {
			if text, ok := item.(string); !ok || strings.TrimSpace(text) == "" {
				return false
			}
		}
		return true
	case []string:
		if len(items) == 0 {
			return false
		}
		for _, item := range items {
			if strings.TrimSpace(item) == "" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (d *Dispatcher) Call(ctx context.Context, name string, args map[string]any) (result any, err error) {
	defer recoverDispatcherPanic(name, &result, &err)
	if d == nil || d.API == nil {
		return nil, ErrUnavailable
	}
	if err := validatePaginationArgs(name, args); err != nil {
		return nil, err
	}
	if isMutationTool(name) {
		return nil, ErrWriteRequiresStage
	}
	// The hosted Drive search backend has been observed to return the same item
	// with a fresh cursor when pageSize=1. Stateless callers cannot reconcile a
	// duplicate across requests, so keep that narrow pagination shape on the
	// REST path where the canonical Drive cursor is reliable.
	if d.Hosted != nil && !preferLocalDrivePagination(name, args) {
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
					normalized, normalizeErr := finalizeReadResult(name, args, result)
					if normalizeErr != nil {
						return nil, normalizeErr
					}
					if descriptor.Annotations.ReadOnly && isListTool(name) && !hasListEnvelope(normalized) {
						local, localErr := d.callLocal(ctx, name, args)
						if localErr != nil {
							return nil, fmt.Errorf("hosted MCP %s returned no list items and local fallback failed: %w", name, localErr)
						}
						localResult, localNormalizeErr := finalizeReadResult(name, args, local)
						if localNormalizeErr != nil {
							return nil, localNormalizeErr
						}
						return attachLocalProvenance(localResult, "hosted_malformed_result"), nil
					}
					return normalized, nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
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
				classified := fallback.Classify(err)
				delay := time.Duration(1<<(attempts-1)) * 250 * time.Millisecond
				if classified != nil && classified.RetryAfter > 0 {
					delay = classified.RetryAfter
				}
				if delay > 30*time.Second {
					delay = 30 * time.Second
				}
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
			}
			if lastErr != nil {
				result, err := d.callLocalAfterHostedFailure(ctx, name, args, descriptor, lastErr)
				if err != nil {
					return nil, err
				}
				return finalizeReadResult(name, args, result)
			}
		}
	}
	result, err = d.callLocal(ctx, name, args)
	if err != nil {
		return nil, err
	}
	return finalizeReadResult(name, args, result)
}

func preferLocalDrivePagination(name string, args map[string]any) bool {
	if name != "google_drive_search" || args == nil {
		return false
	}
	value, exists := args["max_results"]
	if !exists || value == nil {
		return false
	}
	limit, ok := paginationInt(value)
	return ok && limit <= 1
}

// finalizeReadResult keeps hosted and REST reads on the same cursor contract.
// Google occasionally returns the input cursor again after a partial or stale
// response. Returning an error here prevents an agent from looping forever or
// duplicating a page while keeping the canonical legacy tool name unchanged.
func finalizeReadResult(name string, args map[string]any, result any) (any, error) {
	normalized := normalizeLegacyResult(name, args, result)
	if err := rejectRepeatedPageToken(name, args, normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

func rejectRepeatedPageToken(name string, args map[string]any, result any) error {
	if !isListTool(name) || args == nil {
		return nil
	}
	input, _ := args["page_token"].(string)
	if input == "" {
		return nil
	}
	object, ok := result.(map[string]any)
	if !ok {
		return nil
	}
	output, _ := object["next_page_token"].(string)
	if output != "" && output == input {
		return fmt.Errorf("pagination cursor repeated for %s: %q", name, input)
	}
	return nil
}

func validatePaginationArgs(name string, args map[string]any) error {
	if !isListTool(name) || args == nil {
		return nil
	}
	if raw, exists := args["page_token"]; exists && raw != nil {
		token, ok := raw.(string)
		if !ok {
			return errors.New("page_token must be a string")
		}
		if len(token) > 2048 {
			return errors.New("page_token must be no more than 2048 characters")
		}
		for _, character := range token {
			if character < 0x20 || character == 0x7f {
				return errors.New("page_token contains a control character; use next_page_token verbatim from a prior call")
			}
		}
	}
	if raw, exists := args["max_results"]; exists && raw != nil {
		value, ok := paginationInt(raw)
		if !ok || value < 1 {
			return errors.New("max_results must be a positive integer")
		}
	}
	return nil
}

func paginationInt(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int8:
		return int(typed), true
	case int16:
		return int(typed), true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case uint:
		return int(typed), uint64(typed) <= uint64(^uint(0)>>1)
	case uint8:
		return int(typed), true
	case uint16:
		return int(typed), true
	case uint32:
		return int(typed), uint64(typed) <= uint64(^uint(0)>>1)
	case uint64:
		return int(typed), typed <= uint64(^uint(0)>>1)
	case float64:
		if typed != float64(int(typed)) {
			return 0, false
		}
		return int(typed), true
	case json.Number:
		parsed, err := strconv.Atoi(typed.String())
		return parsed, err == nil
	default:
		return 0, false
	}
}

func isListTool(name string) bool {
	switch name {
	case "google_drive_search", "google_drive_recent", "google_drive_shared_drives", "google_drive_changes", "google_drive_revisions", "google_drive_permissions", "google_drive_file_labels", "google_forms_list", "google_forms_responses", "google_gmail_search", "google_gmail_search_threads", "google_gmail_labels_list", "google_calendar_list", "google_calendar_search_events", "google_calendar_list_calendars", "google_people_contacts", "google_people_search", "google_people_search_contacts", "google_tasks_lists", "google_tasks_list", "google_chat_spaces", "google_chat_messages", "google_chat_members", "google_chat_search_conversations":
		return true
	default:
		return false
	}
}

func hasListEnvelope(value any) bool {
	object, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if isListMetadataOnly(object) {
		return true
	}
	items, ok := object["items"]
	if !ok || items == nil {
		return false
	}
	_, ok = items.([]any)
	return ok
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
		result, err := d.callLocal(ctx, name, args)
		return attachLocalProvenance(result, decision.Reason), err
	}
	return nil, fmt.Errorf("hosted MCP %s: %w", name, hostedErr)
}

func attachLocalProvenance(result any, reason string) any {
	object, ok := result.(map[string]any)
	if !ok {
		return result
	}
	object["provenance"] = map[string]any{
		"backend":         "google_rest",
		"upstream_tool":   "",
		"endpoint_mode":   "local_rest",
		"fallback_reason": reason,
	}
	return object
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

// CallReadOnly dispatches a canonical read tool, including hosted-only
// capabilities that do not have a local REST implementation. Mutating tools
// are rejected before either backend is contacted so application-level batch
// callers cannot bypass the normal staged-write boundary.
func (d *Dispatcher) CallReadOnly(ctx context.Context, name string, args map[string]any) (any, error) {
	if d == nil {
		return nil, ErrUnavailable
	}
	if manifest, err := registry.Load(); err == nil {
		if capability, ok := manifest.HostedCapabilityByName(name); ok {
			if capability.Mutability == "write" || capability.Mutability == "local_write" {
				return nil, ErrWriteRequiresStage
			}
			return d.CallHostedCapability(ctx, capability, args)
		}
	}
	return d.Call(ctx, name, args)
}

func (d *Dispatcher) CallHostedCapability(ctx context.Context, capability registry.UniqueHostedCapability, args map[string]any) (result any, err error) {
	defer recoverDispatcherPanic(capability.ProposedName, &result, &err)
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

func recoverDispatcherPanic(name string, result *any, err *error) {
	if recovered := recover(); recovered != nil {
		*result = nil
		*err = fmt.Errorf("tool %q recovered panic: %v", name, recovered)
	}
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

func normalizeLegacyResult(name string, args map[string]any, result any) any {
	if result == nil {
		return nil
	}
	if name == "google_docs_read" {
		return result
	}
	object, ok := result.(map[string]any)
	if !ok {
		return result
	}
	if structured, ok := object["structuredContent"].(map[string]any); ok {
		normalized := normalizeLegacyResult(name, args, structured)
		if normalizedObject, ok := normalized.(map[string]any); ok {
			if provenance, exists := object["provenance"]; exists {
				normalizedObject["provenance"] = provenance
			}
			return normalizedObject
		}
		return normalized
	}
	if name == "google_drive_get" {
		normalizeDriveItemAliases(object)
		return result
	}
	keys := map[string][]string{
		"google_drive_search":              {"files"},
		"google_drive_recent":              {"files"},
		"google_drive_shared_drives":       {"drives"},
		"google_drive_changes":             {"changes"},
		"google_drive_revisions":           {"revisions"},
		"google_drive_permissions":         {"permissions"},
		"google_drive_file_labels":         {"labels"},
		"google_forms_list":                {"files"},
		"google_forms_responses":           {"responses"},
		"google_gmail_search":              {"messages"},
		"google_gmail_search_threads":      {"threads"},
		"google_gmail_labels_list":         {"labels"},
		"google_calendar_list":             {"items"},
		"google_calendar_search_events":    {"items"},
		"google_calendar_list_calendars":   {"items", "calendars"},
		"google_people_contacts":           {"connections"},
		"google_people_search":             {"people"},
		"google_people_search_contacts":    {"people", "results"},
		"google_tasks_lists":               {"items", "taskLists"},
		"google_tasks_list":                {"items", "tasks"},
		"google_chat_spaces":               {"spaces"},
		"google_chat_messages":             {"messages"},
		"google_chat_members":              {"memberships"},
		"google_chat_search_conversations": {"spaces"},
	}
	candidateKeys, ok := keys[name]
	if !ok {
		return result
	}
	if object["items"] != nil && (object["has_more"] != nil || object["next_page_token"] != nil) {
		if _, ok := object["items"].([]any); ok {
			return result
		}
		return result
	}
	var items []any
	for _, key := range candidateKeys {
		if candidate, exists := object[key].([]any); exists {
			items = candidate
			break
		}
	}
	if items == nil {
		if !isListMetadataOnly(object) {
			return result
		}
		items = []any{}
	}
	for _, item := range items {
		if itemObject, ok := item.(map[string]any); ok {
			normalizeDriveItemAliases(itemObject)
			if name == "google_drive_changes" {
				if file, ok := itemObject["file"].(map[string]any); ok {
					normalizeDriveItemAliases(file)
				}
			}
		}
	}
	token := stringValue(object["nextPageToken"])
	if token == "" {
		token = stringValue(object["next_page_token"])
	}
	hasMore := token != ""
	if value, ok := object["hasMoreItems"].(bool); ok {
		hasMore = value
	}
	out := map[string]any{
		"items":           items,
		"next_page_token": token,
		"has_more":        hasMore,
		"result_count":    len(items),
	}
	if incomplete, ok := object["incompleteSearch"].(bool); ok {
		out["incomplete_search"] = incomplete
	}
	// Drive changes returns a new cursor when the page stream is exhausted.
	// Preserve it so callers can persist the cursor before polling again.
	if newStartPageToken := stringValue(object["newStartPageToken"]); newStartPageToken != "" {
		out["new_start_page_token"] = newStartPageToken
	}
	if total, ok := object["resultSizeEstimate"]; ok {
		out["result_size_estimate"] = total
	}
	if accessRole, ok := object["accessRole"]; ok {
		out["access_role"] = accessRole
	}
	if provenance, ok := object["provenance"]; ok {
		out["provenance"] = provenance
	}
	if name == "google_drive_file_labels" {
		if value, ok := args["file_id"]; ok {
			out["file_id"] = value
		}
	}
	return out
}

// normalizeDriveItemAliases keeps hosted Drive results useful to callers that
// consume the stable local REST vocabulary. Google-hosted Workspace MCP uses
// title, fileSize, viewUrl, and parentId for several file fields, while Drive
// v3 uses name, size, webViewLink, and parents. Preserve every upstream field
// and add only absent canonical aliases.
func normalizeDriveItemAliases(item map[string]any) {
	if item == nil {
		return
	}
	if _, ok := item["name"]; !ok {
		if value, ok := item["title"]; ok {
			item["name"] = value
		}
	}
	if _, ok := item["size"]; !ok {
		if value, ok := item["fileSize"]; ok {
			item["size"] = value
		}
	}
	if _, ok := item["webViewLink"]; !ok {
		if value, ok := item["viewUrl"]; ok {
			item["webViewLink"] = value
		}
	}
	if _, ok := item["parents"]; !ok {
		if parentID, ok := item["parentId"].(string); ok && parentID != "" {
			item["parents"] = []any{parentID}
		}
	}
}

func isListMetadataOnly(object map[string]any) bool {
	for key := range object {
		switch key {
		case "nextPageToken", "next_page_token", "hasMoreItems", "has_more", "result_count",
			"incompleteSearch", "incomplete_search", "resultSizeEstimate", "result_size_estimate",
			"accessRole", "access_role", "provenance":
		default:
			return false
		}
	}
	return true
}
