# Go Port Inventory and Compatibility Manifest

This document records the Python v2.6 compatibility surface, the documented GA hosted Google Workspace MCP boundary, the overlap policy, and backend routing metadata for the Go migration.

## Source Baseline

- Source file: `server.py` (Python v2.6, server name `google-workspace`)
- Normalized LF SHA-256: `f9c86913bb92eb8a1b832d7ea97028c09f73228934f379063ce731bbab079a96`
- Machine-readable manifest: `internal/registry/manifest.json` (schema `1.0.0`)
- Deterministic generator: `scripts/google-workspace-manifest.py` (stdlib AST only, no credentials, no network calls)
- Legacy tools: `90` across `14` service groups (`38` staged writes, `28` with commit revalidation)
- Legacy prompts: `4` (`find_anything`, `prep_meeting_brief`, `summarize_thread`, `triage_inbox`)
- Legacy tools with GA hosted overlap: `53` covering `55` GA hosted tools
- Documented GA hosted inventory: `101` tools across `9` GA products (`100` in scope, `45` unique hosted-only capabilities registered by the Go server, `1` excluded org-directory tool)

## Verification Boundary

All legacy tool and prompt entries are extracted directly from the checked-out Python v2.6 `server.py` AST. All hosted Google Workspace MCP product endpoints, tool counts, and endpoint availability (`/mcp/v1` vs `/mcp/v1self`) are grounded in official Google developer documentation (`documents/developers.google.com/workspace/guides/mcp-server-tools` and `documents/developers.google.com/workspace/guides/configure-mcp-servers`).

This manifest makes no claim of live hosted MCP runtime access. The Go runtime can perform bounded hosted protocol negotiation and `tools/list` discovery when enabled, but OAuth scope behavior, elicitation handling, and live hosted results remain separate verification gates (`hosted_boundary.verification_status = "documented_only"`).

## Current Go implementation status

The Go server currently registers all `90` legacy tools, all `4` prompts, and the `45` user-level hosted-only capability names from this manifest. Hosted-only tools use the documented upstream name and a static fallback schema. Set `GOOGLE_WORKSPACE_MCP_HOSTED_SCHEMA_DISCOVERY=true` to refresh those schemas from live hosted `tools/list` responses when available.

Read-only legacy calls use hosted MCP first when a configured equivalent exists. The local REST dispatcher handles hosted gaps and retries read-only transport failures before falling back. Quota fallback remains disabled unless `GOOGLE_WORKSPACE_MCP_QUOTA_REST_FALLBACK=true` is set. Every legacy mutation is staged, and all `38` legacy writes now have concrete local REST apply handlers. Drive uploads and replacements use resumable sessions with bounded retries and checksum verification. Failed commits remain staged for inspection or cancellation, and staged targets are revalidated when a supported snapshot is available.

The Go runtime exposes standalone stdio plus a shared Streamable HTTP daemon and newline-JSON stdio shim. Python remains the rollback implementation. Live hosted OAuth, quota behavior, and Google-side mutation results still require an authenticated canary because this repository does not claim those network checks from offline tests.

## Overlap Policy and Backend Routing

1. **Preserve all 90 legacy names:** Every existing `google_*` tool name and all 4 prompt names remain canonical in the Go server.
2. **One canonical tool per capability:** Duplicate hosted/local aliases are forbidden (`allow_duplicate_hosted_aliases = false`). Overlapping hosted tools map onto the existing legacy tool rather than minting a second tool name (for example, Gmail `update_message_labels`, `label_message`, and `unlabel_message` all map to `google_gmail_modify_labels`).
3. **Additive schema extension for partial overlaps:** When a hosted tool adds compatible options, extend the existing canonical tool schema with backward-compatible optional parameters and route internally to hosted MCP or local REST based on supplied parameters.
4. **Add only genuinely new capabilities:** Mint `google_<product>_<action>` tools only for unique hosted-only capabilities or user-level REST gaps.
5. **Backend preference and fallback rules:**
   - Preferred backend: `hosted_mcp` for supported standard capabilities; `local_rest` for hosted gaps, local-file publication (`google_drive_download`, `google_drive_revision_download`, `google_gmail_attachment_download`), and v2.6 Drive hardening contracts (`google_drive_upload`, `google_drive_replace_content`, `google_drive_share`, `google_drive_copy`, `google_drive_update`, `google_drive_create_file`); `local_control` for `google_auth_status` and `google_write_*`.
   - Automatic read fallback is allowed only for unsupported hosted capabilities and genuine transport or upstream availability failures (timeouts, DNS/TLS, connection resets, HTTP 502/503/504 after bounded retry).
   - Automatic fallback is forbidden on HTTP 429, HTTP 403 quota/policy errors, HTTP 401 auth errors, HTTP 400 argument errors, elicitation denials, and MCP protocol errors such as `-32020`.
   - Quota-triggered REST fallback requires explicit operator opt-in and stays read-only.
   - Writes preserve the `stage -> review -> commit/cancel` safety flow and never auto-fail over after an uncertain commit response.
6. **Provenance metadata:** Responses record `backend`, `upstream_tool`, `endpoint_mode`, and `fallback_reason`. Backend health and circuit-breaker diagnostics belong in status output rather than duplicate alias tools.

## Account Boundary and Exclusions

- **In-scope account boundary:** User-level personal Workspace access (`user_level_workspace`).
- **Excluded organization surfaces:** Admin SDK, Google Vault, organization Directory, and Cloud Identity admin APIs.
- **Excluded GA hosted tool:** `people:search_directory_people` (organization directory search on the GA People API MCP server).
- **Excluded non-GA Developer Preview servers:** Google Classroom (`https://classroommcp.googleapis.com/mcp/v1`) and Workspace Universal Search (`https://workspacemcp.googleapis.com/mcp/v1`) are Developer Preview servers and stay outside the GA hosted boundary. Legacy `google_universal_search` continues using local REST fan-out.

## Legacy Surface Summary by Service

| Service | Legacy Tools | Staged Writes | Revalidated on Commit | Hosted Overlap |
|---|---:|---:|---:|---:|
| `auth` | 1 | 0 | 0 | 0 |
| `write_control` | 3 | 0 | 0 | 0 |
| `sheets` | 7 | 4 | 2 | 5 |
| `drive` | 30 | 16 | 16 | 15 |
| `docs` | 4 | 3 | 2 | 2 |
| `forms` | 3 | 0 | 0 | 0 |
| `gmail` | 8 | 2 | 1 | 6 |
| `calendar` | 10 | 4 | 3 | 9 |
| `people` | 5 | 0 | 0 | 2 |
| `slides` | 3 | 2 | 1 | 2 |
| `tasks` | 6 | 3 | 2 | 6 |
| `chat` | 7 | 3 | 1 | 6 |
| `meet` | 2 | 1 | 0 | 0 |
| `universal` | 1 | 0 | 0 | 0 |
| **Total** | **90** | **38** | **28** | **53** |

## Legacy Tools Inventory (90)

| Tool | Service | Mutability | Stage Mode | Revalidate | Preferred Backend | Hosted Equivalent(s) |
|---|---|---|---|---|---|---|
| `google_auth_status` | `auth` | `read` | `local_control` | no | `local_control` | - |
| `google_write_cancel` | `write_control` | `control` | `staged_control` | no | `local_control` | - |
| `google_write_commit` | `write_control` | `control` | `staged_control` | no | `local_control` | - |
| `google_write_list_staged` | `write_control` | `read` | `staged_control` | no | `local_control` | - |
| `google_sheets_append` | `sheets` | `write` | `staged_write` | no | `hosted_mcp` | `sheets:append_values` |
| `google_sheets_conditional_formats` | `sheets` | `read` | `direct_read` | no | `local_rest` | - |
| `google_sheets_create` | `sheets` | `write` | `staged_write` | no | `local_rest` | - |
| `google_sheets_insert_dimension` | `sheets` | `write` | `staged_write` | yes | `hosted_mcp` | `sheets:insert_dimension` |
| `google_sheets_metadata` | `sheets` | `read` | `direct_read` | no | `hosted_mcp` | `sheets:get_spreadsheet` |
| `google_sheets_read` | `sheets` | `read` | `direct_read` | no | `hosted_mcp` | `sheets:get_values` |
| `google_sheets_update` | `sheets` | `write` | `staged_write` | yes | `hosted_mcp` | `sheets:update_values` |
| `google_drive_about` | `drive` | `read` | `direct_read` | no | `local_rest` | - |
| `google_drive_changes` | `drive` | `read` | `direct_read` | no | `local_rest` | - |
| `google_drive_changes_start` | `drive` | `read` | `direct_read` | no | `local_rest` | - |
| `google_drive_comment_create` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_comment_reply` | `drive` | `write` | `staged_write` | yes | `hosted_mcp` | `drive:add_comment_reply` |
| `google_drive_comments` | `drive` | `read` | `direct_read` | no | `local_rest` | - |
| `google_drive_copy` | `drive` | `write` | `staged_write` | yes | `local_rest` | `drive:copy_file` |
| `google_drive_create_file` | `drive` | `write` | `staged_write` | yes | `local_rest` | `drive:create_file` |
| `google_drive_create_folder` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_download` | `drive` | `local_write` | `local_file_write` | no | `local_rest` | `drive:download_file_content` |
| `google_drive_file_labels` | `drive` | `read` | `direct_read` | no | `local_rest` | - |
| `google_drive_get` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:get_file_metadata` |
| `google_drive_label_modify` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_metadata_update` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_permission_remove` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_permissions` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:get_file_permissions` |
| `google_drive_read_content` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:read_file_content` |
| `google_drive_recent` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:list_recent_files` |
| `google_drive_replace_content` | `drive` | `write` | `staged_write` | yes | `local_rest` | `drive:upload_file_revision` |
| `google_drive_restore` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_revision_download` | `drive` | `local_write` | `local_file_write` | no | `local_rest` | - |
| `google_drive_revision_pin` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_revisions` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:list_file_revisions` |
| `google_drive_search` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:search_files` |
| `google_drive_share` | `drive` | `write` | `staged_write` | yes | `local_rest` | `drive:share_file` |
| `google_drive_shared_drives` | `drive` | `read` | `direct_read` | no | `hosted_mcp` | `drive:list_shared_drives` |
| `google_drive_shortcut` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_drive_trash` | `drive` | `write` | `staged_write` | yes | `hosted_mcp` | `drive:trash_file` |
| `google_drive_update` | `drive` | `write` | `staged_write` | yes | `local_rest` | `drive:update_file` |
| `google_drive_upload` | `drive` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_docs_append` | `docs` | `write` | `staged_write` | yes | `local_rest` | - |
| `google_docs_create` | `docs` | `write` | `staged_write` | no | `local_rest` | - |
| `google_docs_read` | `docs` | `read` | `direct_read` | no | `hosted_mcp` | `docs:read_doc` |
| `google_docs_update` | `docs` | `write` | `staged_write` | yes | `hosted_mcp` | `docs:update_doc` |
| `google_forms_get` | `forms` | `read` | `direct_read` | no | `local_rest` | - |
| `google_forms_list` | `forms` | `read` | `direct_read` | no | `local_rest` | - |
| `google_forms_responses` | `forms` | `read` | `direct_read` | no | `local_rest` | - |
| `google_gmail_attachment_download` | `gmail` | `local_write` | `local_file_write` | no | `local_rest` | - |
| `google_gmail_get` | `gmail` | `read` | `direct_read` | no | `hosted_mcp` | `gmail:get_message` |
| `google_gmail_labels_list` | `gmail` | `read` | `direct_read` | no | `hosted_mcp` | `gmail:list_labels` |
| `google_gmail_modify_labels` | `gmail` | `write` | `staged_write` | yes | `hosted_mcp` | `gmail:update_message_labels`, `gmail:label_message`, `gmail:unlabel_message` |
| `google_gmail_search` | `gmail` | `read` | `direct_read` | no | `local_rest` | - |
| `google_gmail_search_threads` | `gmail` | `read` | `direct_read` | no | `hosted_mcp` | `gmail:search_threads` |
| `google_gmail_send` | `gmail` | `write` | `staged_write` | no | `hosted_mcp` | `gmail:send_message` |
| `google_gmail_thread_get` | `gmail` | `read` | `direct_read` | no | `hosted_mcp` | `gmail:get_thread` |
| `google_calendar_create` | `calendar` | `write` | `staged_write` | no | `hosted_mcp` | `calendar:create_event` |
| `google_calendar_delete` | `calendar` | `write` | `staged_write` | yes | `hosted_mcp` | `calendar:delete_event` |
| `google_calendar_freebusy` | `calendar` | `read` | `direct_read` | no | `local_rest` | - |
| `google_calendar_get` | `calendar` | `read` | `direct_read` | no | `hosted_mcp` | `calendar:get_event` |
| `google_calendar_list` | `calendar` | `read` | `direct_read` | no | `hosted_mcp` | `calendar:list_events` |
| `google_calendar_list_calendars` | `calendar` | `read` | `direct_read` | no | `hosted_mcp` | `calendar:list_calendars` |
| `google_calendar_patch` | `calendar` | `write` | `staged_write` | yes | `hosted_mcp` | `calendar:update_event` |
| `google_calendar_respond` | `calendar` | `write` | `staged_write` | yes | `hosted_mcp` | `calendar:respond_to_event` |
| `google_calendar_search_events` | `calendar` | `read` | `direct_read` | no | `hosted_mcp` | `calendar:search_events` |
| `google_calendar_suggest_time` | `calendar` | `read` | `direct_read` | no | `hosted_mcp` | `calendar:suggest_time` |
| `google_people_contacts` | `people` | `read` | `direct_read` | no | `local_rest` | - |
| `google_people_get` | `people` | `read` | `direct_read` | no | `local_rest` | - |
| `google_people_profile` | `people` | `read` | `direct_read` | no | `hosted_mcp` | `people:get_user_profile` |
| `google_people_search` | `people` | `read` | `direct_read` | no | `local_rest` | - |
| `google_people_search_contacts` | `people` | `read` | `direct_read` | no | `hosted_mcp` | `people:search_contacts` |
| `google_slides_create` | `slides` | `write` | `staged_write` | no | `local_rest` | - |
| `google_slides_get` | `slides` | `read` | `direct_read` | no | `hosted_mcp` | `slides:read_presentation` |
| `google_slides_update` | `slides` | `write` | `staged_write` | yes | `hosted_mcp` | `slides:update_presentation` |
| `google_tasks_create` | `tasks` | `write` | `staged_write` | no | `hosted_mcp` | `tasks:create_task` |
| `google_tasks_delete` | `tasks` | `write` | `staged_write` | yes | `hosted_mcp` | `tasks:delete_task` |
| `google_tasks_get` | `tasks` | `read` | `direct_read` | no | `hosted_mcp` | `tasks:get_task` |
| `google_tasks_list` | `tasks` | `read` | `direct_read` | no | `hosted_mcp` | `tasks:list_tasks` |
| `google_tasks_lists` | `tasks` | `read` | `direct_read` | no | `hosted_mcp` | `tasks:list_task_lists` |
| `google_tasks_update` | `tasks` | `write` | `staged_write` | yes | `hosted_mcp` | `tasks:update_task` |
| `google_chat_mark_read` | `chat` | `write` | `staged_write` | no | `hosted_mcp` | `chat:mark_as_read` |
| `google_chat_mark_unread` | `chat` | `write` | `staged_write` | no | `hosted_mcp` | `chat:mark_as_unread` |
| `google_chat_members` | `chat` | `read` | `direct_read` | no | `hosted_mcp` | `chat:list_memberships` |
| `google_chat_messages` | `chat` | `read` | `direct_read` | no | `hosted_mcp` | `chat:list_messages` |
| `google_chat_search_conversations` | `chat` | `read` | `direct_read` | no | `hosted_mcp` | `chat:search_conversations` |
| `google_chat_send` | `chat` | `write` | `staged_write` | yes | `hosted_mcp` | `chat:send_message` |
| `google_chat_spaces` | `chat` | `read` | `direct_read` | no | `local_rest` | - |
| `google_meet_create_space` | `meet` | `write` | `staged_write` | no | `local_rest` | - |
| `google_meet_get_space` | `meet` | `read` | `direct_read` | no | `local_rest` | - |
| `google_universal_search` | `universal` | `read` | `direct_read` | no | `local_rest` | - |

## Legacy Prompts Inventory (4)

| Prompt | Parameters | Summary |
|---|---|---|
| `find_anything` | `query: str`, `surfaces: str` = `'all'` | Fan one query out across Gmail, Drive, Calendar, and Contacts, then merge hits. |
| `prep_meeting_brief` | `event_id: str` = `''`, `query: str` = `''` | Build a brief for one meeting: attendees, context threads, related files. |
| `summarize_thread` | `thread_id: str`, `detail: str` = `'short'` | Summarize one Gmail thread with decisions and open questions. |
| `triage_inbox` | `time_window: str`, `max_items: int` = `25` | Rank unread mail into act/waiting/fyi with draft next actions. |

## Hosted GA Products Boundary (9 Products, 101 GA Tools)

| Product | Primary Endpoint | Self-Mode Endpoint | GA Tools | Overlapping | Unique to Add | Excluded |
|---|---|---|---:|---:|---:|---:|
| `gmail` | `https://gmailmcp.googleapis.com/mcp/v1` | `https://gmailmcp.googleapis.com/mcp/v1self` | 30 | 8 | 22 | 0 |
| `drive` | `https://drivemcp.googleapis.com/mcp/v1` | `https://drivemcp.googleapis.com/mcp/v1self` | 18 | 15 | 3 | 0 |
| `docs` | `https://docsmcp.googleapis.com/mcp/v1` | `https://docsmcp.googleapis.com/mcp/v1self` | 2 | 2 | 0 | 0 |
| `sheets` | `https://sheetsmcp.googleapis.com/mcp/v1` | `https://sheetsmcp.googleapis.com/mcp/v1self` | 9 | 5 | 4 | 0 |
| `slides` | `https://slidesmcp.googleapis.com/mcp/v1` | `https://slidesmcp.googleapis.com/mcp/v1self` | 4 | 2 | 2 | 0 |
| `calendar` | `https://calendarmcp.googleapis.com/mcp/v1` | `https://calendarmcp.googleapis.com/mcp/v1self` | 9 | 9 | 0 | 0 |
| `chat` | `https://chatmcp.googleapis.com/mcp/v1` | `https://chatmcp.googleapis.com/mcp/v1self` | 14 | 6 | 8 | 0 |
| `tasks` | `https://tasksmcp.googleapis.com/mcp/v1` | `https://tasksmcp.googleapis.com/mcp/v1self` | 12 | 6 | 6 | 0 |
| `people` | `https://people.googleapis.com/mcp/v1` | none | 3 | 2 | 0 | 1 |
| **Total** | - | - | **101** | **55** | **45** | **1** |

## Unique Hosted-Only Capabilities to Add Later (45)

These capabilities exist in GA hosted Google Workspace MCP servers, fall within the user-level account boundary, and have no existing legacy `google_*` tool. The Go server registers them under the stable `google_<product>_<action>` names below. Their authoritative hosted schemas still require live `tools/list` verification.

| Proposed Name | Product | Upstream Hosted Tool | Mutability | Endpoints | Notes |
|---|---|---|---|---|---|
| `google_gmail_apply_sensitive_message_label` | `gmail` | `apply_sensitive_message_label` | `write` | `/mcp/v1` | Google docs recommend trash_message or mark_message_spam instead; /mcp/v1 elicitation only. |
| `google_gmail_apply_sensitive_thread_label` | `gmail` | `apply_sensitive_thread_label` | `write` | `/mcp/v1` | Google docs recommend trash_thread or mark_thread_spam instead; /mcp/v1 elicitation only. |
| `google_gmail_create_draft` | `gmail` | `create_draft` | `write` | `/mcp/v1`, `/mcp/v1self` | Creates a Gmail draft. |
| `google_gmail_create_filter` | `gmail` | `create_filter` | `write` | `/mcp/v1`, `/mcp/v1self` | Requires gmail.settings.basic or gmail.settings.filters OAuth scope. |
| `google_gmail_create_label` | `gmail` | `create_label` | `write` | `/mcp/v1`, `/mcp/v1self` | Creates a user Gmail label. |
| `google_gmail_forward` | `gmail` | `forward` | `write` | `/mcp/v1` | Forwards an existing message; /mcp/v1 elicitation only. |
| `google_gmail_get_draft` | `gmail` | `get_draft` | `read` | `/mcp/v1`, `/mcp/v1self` | Reads a Gmail draft by ID. |
| `google_gmail_label_thread` | `gmail` | `label_thread` | `write` | `/mcp/v1`, `/mcp/v1self` | Applies a label to an entire Gmail thread. |
| `google_gmail_list_drafts` | `gmail` | `list_drafts` | `read` | `/mcp/v1`, `/mcp/v1self` | Lists Gmail drafts. |
| `google_gmail_list_filters` | `gmail` | `list_filters` | `read` | `/mcp/v1`, `/mcp/v1self` | Lists Gmail filter rules. |
| `google_gmail_mark_message_spam` | `gmail` | `mark_message_spam` | `write` | `/mcp/v1`, `/mcp/v1self` | Marks a single message as spam. |
| `google_gmail_mark_thread_spam` | `gmail` | `mark_thread_spam` | `write` | `/mcp/v1`, `/mcp/v1self` | Marks an entire thread as spam. |
| `google_gmail_reply` | `gmail` | `reply` | `write` | `/mcp/v1` | Replies in-thread to an existing message; /mcp/v1 elicitation only. |
| `google_gmail_trash_message` | `gmail` | `trash_message` | `write` | `/mcp/v1`, `/mcp/v1self` | Moves a message to Gmail trash. |
| `google_gmail_trash_thread` | `gmail` | `trash_thread` | `write` | `/mcp/v1`, `/mcp/v1self` | Moves a thread to Gmail trash. |
| `google_gmail_unlabel_thread` | `gmail` | `unlabel_thread` | `write` | `/mcp/v1`, `/mcp/v1self` | Removes a label from an entire thread. |
| `google_gmail_unmark_message_spam` | `gmail` | `unmark_message_spam` | `write` | `/mcp/v1`, `/mcp/v1self` | Removes spam classification from a message. |
| `google_gmail_unmark_thread_spam` | `gmail` | `unmark_thread_spam` | `write` | `/mcp/v1`, `/mcp/v1self` | Removes spam classification from a thread. |
| `google_gmail_untrash_message` | `gmail` | `untrash_message` | `write` | `/mcp/v1`, `/mcp/v1self` | Restores a trashed message. |
| `google_gmail_untrash_thread` | `gmail` | `untrash_thread` | `write` | `/mcp/v1`, `/mcp/v1self` | Restores a trashed thread. |
| `google_gmail_update_draft` | `gmail` | `update_draft` | `write` | `/mcp/v1`, `/mcp/v1self` | Updates an existing draft. |
| `google_gmail_update_label` | `gmail` | `update_label` | `write` | `/mcp/v1`, `/mcp/v1self` | Renames or updates an existing label. |
| `google_drive_get_shared_drive_metadata` | `drive` | `get_shared_drive_metadata` | `read` | `/mcp/v1`, `/mcp/v1self` | Reads metadata for one shared drive. |
| `google_drive_request_access` | `drive` | `request_access` | `write` | `/mcp/v1` | Requests access to a restricted Drive file; /mcp/v1 elicitation only. |
| `google_drive_resolve_comment_thread` | `drive` | `resolve_comment_thread` | `write` | `/mcp/v1` | Resolves a Drive comment thread; /mcp/v1 elicitation only. |
| `google_sheets_batch_clear_values` | `sheets` | `batch_clear_values` | `write` | `/mcp/v1`, `/mcp/v1self` | Clears cell values across one or more A1 ranges. |
| `google_sheets_copy_sheet` | `sheets` | `copy_sheet_to_another_spreadsheet` | `write` | `/mcp/v1`, `/mcp/v1self` | Copies a single sheet tab to another spreadsheet. |
| `google_sheets_update_formulas` | `sheets` | `update_formulas` | `write` | `/mcp/v1`, `/mcp/v1self` | Writes formulas to spreadsheet ranges. |
| `google_sheets_update_spreadsheet` | `sheets` | `update_spreadsheet` | `write` | `/mcp/v1`, `/mcp/v1self` | Applies structural spreadsheet batch updates. |
| `google_slides_read_slide_page` | `slides` | `read_slide_page` | `read` | `/mcp/v1`, `/mcp/v1self` | Reads a single slide page resource. |
| `google_slides_read_slide_page_thumbnail` | `slides` | `read_slide_page_thumbnail` | `read` | `/mcp/v1`, `/mcp/v1self` | Fetches a thumbnail image reference for a slide page. |
| `google_chat_add_membership` | `chat` | `add_membership` | `write` | `/mcp/v1` | Adds a member to a Chat space; /mcp/v1 elicitation only. |
| `google_chat_add_reaction` | `chat` | `add_reaction` | `write` | `/mcp/v1` | Adds an emoji reaction to a Chat message; /mcp/v1 elicitation only. |
| `google_chat_create_conversation` | `chat` | `create_conversation` | `write` | `/mcp/v1` | Creates a new Chat space or conversation; /mcp/v1 elicitation only. |
| `google_chat_get_notification_settings` | `chat` | `get_notification_settings` | `read` | `/mcp/v1`, `/mcp/v1self` | Reads notification settings for a Chat space. |
| `google_chat_remove_membership` | `chat` | `remove_membership` | `write` | `/mcp/v1` | Removes a member from a Chat space; /mcp/v1 elicitation only. |
| `google_chat_search_messages` | `chat` | `search_messages` | `read` | `/mcp/v1`, `/mcp/v1self` | Searches messages across accessible Chat conversations. |
| `google_chat_update_membership` | `chat` | `update_membership` | `write` | `/mcp/v1` | Updates a member role in a Chat space; /mcp/v1 elicitation only. |
| `google_chat_update_notification_settings` | `chat` | `update_notification_settings` | `write` | `/mcp/v1`, `/mcp/v1self` | Updates notification settings for a Chat space. |
| `google_tasks_complete_task` | `tasks` | `complete_task` | `write` | `/mcp/v1`, `/mcp/v1self` | Marks a task completed. |
| `google_tasks_create_task_list` | `tasks` | `create_task_list` | `write` | `/mcp/v1`, `/mcp/v1self` | Creates a new task list. |
| `google_tasks_move_task` | `tasks` | `move_task` | `write` | `/mcp/v1`, `/mcp/v1self` | Reorders or reparents a task within a task list. |
| `google_tasks_uncomplete_task` | `tasks` | `uncomplete_task` | `write` | `/mcp/v1`, `/mcp/v1self` | Marks a completed task as needsAction. |
| `google_tasks_undelete_task` | `tasks` | `undelete_task` | `write` | `/mcp/v1`, `/mcp/v1self` | Restores a deleted task. |
| `google_tasks_update_task_list` | `tasks` | `update_task_list` | `write` | `/mcp/v1`, `/mcp/v1self` | Renames an existing task list. |

## Regeneration and Verification

Regenerate `internal/registry/manifest.json` from `server.py` (no credentials or network calls):

```bash
python scripts/google-workspace-manifest.py
```

Check that the committed manifest matches `server.py` byte-for-byte:

```bash
python scripts/google-workspace-manifest.py --check
```

Run Go registry validation and determinism tests once `go.mod` is present on the integration branch:

```bash
go test -v ./internal/registry
```
