#!/usr/bin/env python3
"""Deterministic Go-port compatibility manifest generator for google-workspace-mcp.

Parses the checked-out Python v2.6 server.py using Python's ast module only.
Makes no network calls, imports nothing from server.py, and reads no credentials.
"""
from __future__ import annotations

import argparse
import ast
import hashlib
import json
import sys
from pathlib import Path
from typing import Any

MANIFEST_SCHEMA_VERSION = "1.0.0"
PYTHON_SOURCE_VERSION = "2.6"

SERVICE_ORDER = [
    "auth",
    "write_control",
    "sheets",
    "drive",
    "docs",
    "forms",
    "gmail",
    "calendar",
    "people",
    "slides",
    "tasks",
    "chat",
    "meet",
    "universal",
]

PREFIX_TO_SERVICE = [
    ("google_auth_", "auth"),
    ("google_write_", "write_control"),
    ("google_sheets_", "sheets"),
    ("google_drive_", "drive"),
    ("google_docs_", "docs"),
    ("google_forms_", "forms"),
    ("google_gmail_", "gmail"),
    ("google_calendar_", "calendar"),
    ("google_people_", "people"),
    ("google_slides_", "slides"),
    ("google_tasks_", "tasks"),
    ("google_chat_", "chat"),
    ("google_meet_", "meet"),
    ("google_universal_", "universal"),
]

# Official GA Google Workspace MCP servers from:
# - documents/developers.google.com/workspace/guides/mcp-server-tools
# - documents/developers.google.com/workspace/guides/configure-mcp-servers
# Documented inventory only; live hosted runtime access is verified separately.
HOSTED_GA_PRODUCTS: list[dict[str, Any]] = [
    {
        "product": "gmail",
        "base_url": "https://gmailmcp.googleapis.com",
        "v1_endpoint": "https://gmailmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://gmailmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 30,
    },
    {
        "product": "drive",
        "base_url": "https://drivemcp.googleapis.com",
        "v1_endpoint": "https://drivemcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://drivemcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 18,
    },
    {
        "product": "docs",
        "base_url": "https://docsmcp.googleapis.com",
        "v1_endpoint": "https://docsmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://docsmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 2,
    },
    {
        "product": "sheets",
        "base_url": "https://sheetsmcp.googleapis.com",
        "v1_endpoint": "https://sheetsmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://sheetsmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 9,
    },
    {
        "product": "slides",
        "base_url": "https://slidesmcp.googleapis.com",
        "v1_endpoint": "https://slidesmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://slidesmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 4,
    },
    {
        "product": "calendar",
        "base_url": "https://calendarmcp.googleapis.com",
        "v1_endpoint": "https://calendarmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://calendarmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 9,
    },
    {
        "product": "chat",
        "base_url": "https://chatmcp.googleapis.com",
        "v1_endpoint": "https://chatmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://chatmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 14,
    },
    {
        "product": "tasks",
        "base_url": "https://tasksmcp.googleapis.com",
        "v1_endpoint": "https://tasksmcp.googleapis.com/mcp/v1",
        "v1self_endpoint": "https://tasksmcp.googleapis.com/mcp/v1self",
        "supports_elicitation": True,
        "ga_tool_count": 12,
    },
    {
        "product": "people",
        "base_url": "https://people.googleapis.com",
        "v1_endpoint": "https://people.googleapis.com/mcp/v1",
        "v1self_endpoint": None,
        "supports_elicitation": False,
        "ga_tool_count": 3,
    },
]

HOSTED_EXCLUDED_TOOLS: list[dict[str, Any]] = [
    {
        "product": "people",
        "upstream_tool": "search_directory_people",
        "mutability": "read",
        "endpoints": ["/mcp/v1"],
        "reason": "organization_level_directory",
        "note": (
            "Searches the organization Google Workspace directory; excluded by "
            "the user-level personal account boundary."
        ),
    },
]

HOSTED_NON_GA_PREVIEW_SERVERS: list[dict[str, Any]] = [
    {
        "product": "classroom",
        "v1_endpoint": "https://classroommcp.googleapis.com/mcp/v1",
        "status": "developer_preview",
        "included_in_ga_boundary": False,
        "note": "Developer Preview server; excluded from the GA hosted inventory.",
    },
    {
        "product": "universal_search",
        "v1_endpoint": "https://workspacemcp.googleapis.com/mcp/v1",
        "status": "developer_preview",
        "included_in_ga_boundary": False,
        "note": (
            "Developer Preview server; legacy google_universal_search continues "
            "to use local REST fan-out across Gmail, Drive, Calendar, and Contacts."
        ),
    },
]

# Overlapping GA hosted tools mapped onto preserved legacy google_* canonical names.
# Keys are legacy tool names from server.py.
LEGACY_HOSTED_ROUTING: dict[str, dict[str, Any]] = {
    # Gmail (5 legacy tools covering 8 hosted GA tools)
    "google_gmail_search_threads": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "search_threads", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_gmail_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "get_message", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; local REST fallback preserves budgeted plain/HTML body extraction when requested.",
    },
    "google_gmail_thread_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "get_thread", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; daemon shapes compact thread summary parity for legacy callers.",
    },
    "google_gmail_labels_list": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "list_labels", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_gmail_send": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "send_message", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Preserves local stage/review/commit flow; commit targets hosted /mcp/v1 when supported and never auto-fails over after uncertain write responses.",
    },
    "google_gmail_modify_labels": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "gmail", "tool": "update_message_labels", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
            {"product": "gmail", "tool": "label_message", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
            {"product": "gmail", "tool": "unlabel_message", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Canonical message label mutator covering hosted update_message_labels plus single-direction label_message/unlabel_message subsets; preserves staged revalidation.",
    },
    # Drive (15 legacy tools covering 15 hosted GA tools)
    "google_drive_search": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "search_files", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary for standard search; falls back to local REST when raw Drive v3 query syntax or explicit drive_id scoping is required.",
    },
    "google_drive_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "get_file_metadata", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; routes to local REST when full=True requests expanded Drive v3 metadata fields.",
    },
    "google_drive_recent": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "list_recent_files", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; falls back to local REST when drive_id shared-drive restriction is supplied.",
    },
    "google_drive_read_content": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "read_file_content", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; local REST preserves UTF-8 windowing and Google export formatting fallback.",
    },
    "google_drive_download": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "download_file_content", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Local REST preferred to preserve v2.6 collision-safe ID-prefixed local file publication and atomic writes; hosted equivalent recorded to prevent duplicate alias.",
    },
    "google_drive_permissions": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "get_file_permissions", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary for standard permission listing; local REST fallback preserves v2.6 discovery, expiration, and inherited permission audit fields.",
    },
    "google_drive_shared_drives": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "list_shared_drives", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Hosted /mcp/v1 primary; auto-fallback to local REST on /mcp/v1self or transport failure.",
    },
    "google_drive_revisions": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "list_file_revisions", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_drive_copy": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "copy_file", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with v2.6 destination checks, snapshot revalidation, and optional RFC 3339 timestamps; local REST preferred when v2.6 hardening parameters are used.",
    },
    "google_drive_create_file": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "create_file", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged inline UTF-8 file creation with v2.6 parent validation and optional RFC 3339 timestamps; hosted create_file overlaps standard creation without duplicate alias.",
    },
    "google_drive_share": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "share_file", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Staged write enforcing explicit anyone_with_link_acknowledged guard and permission snapshot revalidation on commit.",
    },
    "google_drive_trash": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "trash_file", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with version revalidation before commit; never auto-fails over after uncertain write responses.",
    },
    "google_drive_update": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "update_file", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged rename/move/modified_time update with version snapshot revalidation; local REST preferred for v2.6 timestamp verification.",
    },
    "google_drive_comment_reply": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "add_comment_reply", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Staged write; commit targets hosted /mcp/v1 when supported and never auto-fails over after uncertain write responses.",
    },
    "google_drive_replace_content": {
        "preferred_backend": "local_rest",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "drive", "tool": "upload_file_revision", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Local REST required to preserve v2.6 private snapshots, SHA-256 upload checksum verification, and ambiguous-response reconciliation.",
    },
    # Docs (2 legacy tools covering 2 hosted GA tools)
    "google_docs_read": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "docs", "tool": "read_doc", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; daemon preserves structured all-tabs text extraction and revisionId output parity.",
    },
    "google_docs_update": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "docs", "tool": "update_doc", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged batch update with revisionId revalidation; local REST supports arbitrary Docs batchUpdate request types not exposed by hosted update_doc.",
    },
    # Sheets (5 legacy tools covering 5 hosted GA tools)
    "google_sheets_metadata": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "sheets", "tool": "get_spreadsheet", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; local REST fallback supports legacy raw fields/include_grid_data/full passthroughs.",
    },
    "google_sheets_read": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "sheets", "tool": "get_values", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_sheets_update": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "sheets", "tool": "update_values", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with live-cell revalidation on commit; never auto-fails over after uncertain write responses.",
    },
    "google_sheets_append": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "sheets", "tool": "append_values", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write; commit targets hosted append_values when supported and never auto-fails over after uncertain write responses.",
    },
    "google_sheets_insert_dimension": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "sheets", "tool": "insert_dimension", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with sheet-tab revalidation on commit; never auto-fails over after uncertain write responses.",
    },
    # Slides (2 legacy tools covering 2 hosted GA tools)
    "google_slides_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "slides", "tool": "read_presentation", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; daemon preserves per-slide text, speaker notes, and element inventory formatting.",
    },
    "google_slides_update": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "partial_overlap",
        "hosted_equivalents": [
            {"product": "slides", "tool": "update_presentation", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged batch update with revisionId revalidation; local REST covers legacy batchUpdate request shapes not exposed by hosted update_presentation.",
    },
    # Calendar (9 legacy tools covering all 9 hosted GA tools)
    "google_calendar_list": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "list_events", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_calendar_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "get_event", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_calendar_create": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "create_event", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write; commit targets hosted create_event when supported and never auto-fails over after uncertain write responses.",
    },
    "google_calendar_delete": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "delete_event", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Staged write with event revalidation; commit targets hosted /mcp/v1 when supported and never auto-fails over after uncertain write responses.",
    },
    "google_calendar_patch": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "update_event", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with event revalidation; never auto-fails over after uncertain write responses.",
    },
    "google_calendar_list_calendars": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "list_calendars", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_calendar_search_events": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "search_events", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_calendar_respond": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "respond_to_event", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with event revalidation; never auto-fails over after uncertain write responses.",
    },
    "google_calendar_suggest_time": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "calendar", "tool": "suggest_time", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; falls back to local freebusy slot computation on unsupported/transport error.",
    },
    # Chat (6 legacy tools covering 6 hosted GA tools)
    "google_chat_messages": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "list_messages", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_chat_members": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "list_memberships", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_chat_send": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "send_message", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Staged write with space revalidation; commit targets hosted /mcp/v1 when supported and never auto-fails over after uncertain write responses.",
    },
    "google_chat_search_conversations": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "search_conversations", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST space-list filtering on unsupported/transport error.",
    },
    "google_chat_mark_read": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "mark_as_read", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write; commit targets hosted mark_as_read when supported and never auto-fails over after uncertain write responses.",
    },
    "google_chat_mark_unread": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "chat", "tool": "mark_as_unread", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write; commit targets hosted mark_as_unread when supported and never auto-fails over after uncertain write responses.",
    },
    # Tasks (6 legacy tools covering 6 hosted GA tools)
    "google_tasks_lists": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "list_task_lists", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_tasks_list": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "list_tasks", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_tasks_get": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "get_task", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Hosted primary; auto-fallback to local REST on unsupported/transport error.",
    },
    "google_tasks_create": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "create_task", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write; commit targets hosted create_task when supported and never auto-fails over after uncertain write responses.",
    },
    "google_tasks_update": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "update_task", "endpoints": ["/mcp/v1", "/mcp/v1self"]},
        ],
        "notes": "Staged write with task revalidation; never auto-fails over after uncertain write responses.",
    },
    "google_tasks_delete": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "tasks", "tool": "delete_task", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Staged write with task revalidation; commit targets hosted /mcp/v1 when supported and never auto-fails over after uncertain write responses.",
    },
    # People (2 legacy tools covering 2 in-scope hosted GA tools; search_directory_people excluded)
    "google_people_profile": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "people", "tool": "get_user_profile", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Hosted People /mcp/v1 primary (no /mcp/v1self endpoint); auto-fallback to local REST on unsupported/transport error.",
    },
    "google_people_search_contacts": {
        "preferred_backend": "hosted_mcp",
        "overlap_status": "exact_overlap",
        "hosted_equivalents": [
            {"product": "people", "tool": "search_contacts", "endpoints": ["/mcp/v1"]},
        ],
        "notes": "Hosted People /mcp/v1 primary (no /mcp/v1self endpoint); auto-fallback to local REST on unsupported/transport error.",
    },
}

# Unique in-scope GA hosted capabilities not covered by the 90 legacy tools.
# Added later under stable google_<product>_<action> canonical names.
UNIQUE_HOSTED_ONLY_CAPABILITIES: list[dict[str, Any]] = [
    # Gmail (22)
    {"product": "gmail", "upstream_tool": "apply_sensitive_message_label", "proposed_name": "google_gmail_apply_sensitive_message_label", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Google docs recommend trash_message or mark_message_spam instead; /mcp/v1 elicitation only."},
    {"product": "gmail", "upstream_tool": "apply_sensitive_thread_label", "proposed_name": "google_gmail_apply_sensitive_thread_label", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Google docs recommend trash_thread or mark_thread_spam instead; /mcp/v1 elicitation only."},
    {"product": "gmail", "upstream_tool": "create_draft", "proposed_name": "google_gmail_create_draft", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Creates a Gmail draft."},
    {"product": "gmail", "upstream_tool": "create_filter", "proposed_name": "google_gmail_create_filter", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Requires gmail.settings.basic or gmail.settings.filters OAuth scope."},
    {"product": "gmail", "upstream_tool": "create_label", "proposed_name": "google_gmail_create_label", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Creates a user Gmail label."},
    {"product": "gmail", "upstream_tool": "forward", "proposed_name": "google_gmail_forward", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Forwards an existing message; /mcp/v1 elicitation only."},
    {"product": "gmail", "upstream_tool": "get_draft", "proposed_name": "google_gmail_get_draft", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Reads a Gmail draft by ID."},
    {"product": "gmail", "upstream_tool": "label_thread", "proposed_name": "google_gmail_label_thread", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Applies a label to an entire Gmail thread."},
    {"product": "gmail", "upstream_tool": "list_drafts", "proposed_name": "google_gmail_list_drafts", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Lists Gmail drafts."},
    {"product": "gmail", "upstream_tool": "list_filters", "proposed_name": "google_gmail_list_filters", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Lists Gmail filter rules."},
    {"product": "gmail", "upstream_tool": "mark_message_spam", "proposed_name": "google_gmail_mark_message_spam", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Marks a single message as spam."},
    {"product": "gmail", "upstream_tool": "mark_thread_spam", "proposed_name": "google_gmail_mark_thread_spam", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Marks an entire thread as spam."},
    {"product": "gmail", "upstream_tool": "reply", "proposed_name": "google_gmail_reply", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Replies in-thread to an existing message; /mcp/v1 elicitation only."},
    {"product": "gmail", "upstream_tool": "trash_message", "proposed_name": "google_gmail_trash_message", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Moves a message to Gmail trash."},
    {"product": "gmail", "upstream_tool": "trash_thread", "proposed_name": "google_gmail_trash_thread", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Moves a thread to Gmail trash."},
    {"product": "gmail", "upstream_tool": "unlabel_thread", "proposed_name": "google_gmail_unlabel_thread", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Removes a label from an entire thread."},
    {"product": "gmail", "upstream_tool": "unmark_message_spam", "proposed_name": "google_gmail_unmark_message_spam", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Removes spam classification from a message."},
    {"product": "gmail", "upstream_tool": "unmark_thread_spam", "proposed_name": "google_gmail_unmark_thread_spam", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Removes spam classification from a thread."},
    {"product": "gmail", "upstream_tool": "untrash_message", "proposed_name": "google_gmail_untrash_message", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Restores a trashed message."},
    {"product": "gmail", "upstream_tool": "untrash_thread", "proposed_name": "google_gmail_untrash_thread", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Restores a trashed thread."},
    {"product": "gmail", "upstream_tool": "update_draft", "proposed_name": "google_gmail_update_draft", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Updates an existing draft."},
    {"product": "gmail", "upstream_tool": "update_label", "proposed_name": "google_gmail_update_label", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Renames or updates an existing label."},
    # Drive (3)
    {"product": "drive", "upstream_tool": "get_shared_drive_metadata", "proposed_name": "google_drive_get_shared_drive_metadata", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Reads metadata for one shared drive."},
    {"product": "drive", "upstream_tool": "request_access", "proposed_name": "google_drive_request_access", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Requests access to a restricted Drive file; /mcp/v1 elicitation only."},
    {"product": "drive", "upstream_tool": "resolve_comment_thread", "proposed_name": "google_drive_resolve_comment_thread", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Resolves a Drive comment thread; /mcp/v1 elicitation only."},
    # Sheets (4)
    {"product": "sheets", "upstream_tool": "batch_clear_values", "proposed_name": "google_sheets_batch_clear_values", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Clears cell values across one or more A1 ranges."},
    {"product": "sheets", "upstream_tool": "copy_sheet_to_another_spreadsheet", "proposed_name": "google_sheets_copy_sheet", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Copies a single sheet tab to another spreadsheet."},
    {"product": "sheets", "upstream_tool": "update_formulas", "proposed_name": "google_sheets_update_formulas", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Writes formulas to spreadsheet ranges."},
    {"product": "sheets", "upstream_tool": "update_spreadsheet", "proposed_name": "google_sheets_update_spreadsheet", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Applies structural spreadsheet batch updates."},
    # Slides (2)
    {"product": "slides", "upstream_tool": "read_slide_page", "proposed_name": "google_slides_read_slide_page", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Reads a single slide page resource."},
    {"product": "slides", "upstream_tool": "read_slide_page_thumbnail", "proposed_name": "google_slides_read_slide_page_thumbnail", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Fetches a thumbnail image reference for a slide page."},
    # Chat (8)
    {"product": "chat", "upstream_tool": "add_membership", "proposed_name": "google_chat_add_membership", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Adds a member to a Chat space; /mcp/v1 elicitation only."},
    {"product": "chat", "upstream_tool": "add_reaction", "proposed_name": "google_chat_add_reaction", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Adds an emoji reaction to a Chat message; /mcp/v1 elicitation only."},
    {"product": "chat", "upstream_tool": "create_conversation", "proposed_name": "google_chat_create_conversation", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Creates a new Chat space or conversation; /mcp/v1 elicitation only."},
    {"product": "chat", "upstream_tool": "get_notification_settings", "proposed_name": "google_chat_get_notification_settings", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Reads notification settings for a Chat space."},
    {"product": "chat", "upstream_tool": "remove_membership", "proposed_name": "google_chat_remove_membership", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Removes a member from a Chat space; /mcp/v1 elicitation only."},
    {"product": "chat", "upstream_tool": "search_messages", "proposed_name": "google_chat_search_messages", "mutability": "read", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Searches messages across accessible Chat conversations."},
    {"product": "chat", "upstream_tool": "update_membership", "proposed_name": "google_chat_update_membership", "mutability": "write", "endpoints": ["/mcp/v1"], "notes": "Updates a member role in a Chat space; /mcp/v1 elicitation only."},
    {"product": "chat", "upstream_tool": "update_notification_settings", "proposed_name": "google_chat_update_notification_settings", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Updates notification settings for a Chat space."},
    # Tasks (6)
    {"product": "tasks", "upstream_tool": "complete_task", "proposed_name": "google_tasks_complete_task", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Marks a task completed."},
    {"product": "tasks", "upstream_tool": "create_task_list", "proposed_name": "google_tasks_create_task_list", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Creates a new task list."},
    {"product": "tasks", "upstream_tool": "move_task", "proposed_name": "google_tasks_move_task", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Reorders or reparents a task within a task list."},
    {"product": "tasks", "upstream_tool": "uncomplete_task", "proposed_name": "google_tasks_uncomplete_task", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Marks a completed task as needsAction."},
    {"product": "tasks", "upstream_tool": "undelete_task", "proposed_name": "google_tasks_undelete_task", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Restores a deleted task."},
    {"product": "tasks", "upstream_tool": "update_task_list", "proposed_name": "google_tasks_update_task_list", "mutability": "write", "endpoints": ["/mcp/v1", "/mcp/v1self"], "notes": "Renames an existing task list."},
]


def _normalize_lf(raw: bytes) -> bytes:
    return raw.replace(b"\r\n", b"\n")


def _service_for_tool(name: str) -> str:
    for prefix, service in PREFIX_TO_SERVICE:
        if name.startswith(prefix):
            return service
    raise ValueError(f"Unmapped tool prefix for {name!r}")


def _extract_server_name(tree: ast.Module) -> str:
    for node in tree.body:
        if isinstance(node, ast.Assign):
            for target in node.targets:
                if isinstance(target, ast.Name) and target.id == "mcp":
                    if isinstance(node.value, ast.Call) and node.value.args:
                        arg0 = node.value.args[0]
                        if isinstance(arg0, ast.Constant) and isinstance(arg0.value, str):
                            return arg0.value
    return "google-workspace"


def _parse_tool_decorator(dec: ast.Call) -> tuple[str, dict[str, bool]]:
    title = ""
    annotations = {
        "read_only": False,
        "destructive": False,
        "idempotent": False,
        "open_world": False,
    }
    key_map = {
        "readOnlyHint": "read_only",
        "destructiveHint": "destructive",
        "idempotentHint": "idempotent",
        "openWorldHint": "open_world",
    }
    for kw in dec.keywords:
        if kw.arg == "title" and isinstance(kw.value, ast.Constant) and isinstance(kw.value.value, str):
            title = kw.value.value
        elif kw.arg == "annotations" and isinstance(kw.value, ast.Call):
            for akw in kw.value.keywords:
                if akw.arg in key_map and isinstance(akw.value, ast.Constant) and isinstance(akw.value.value, bool):
                    annotations[key_map[akw.arg]] = akw.value.value
    return title, annotations


def _parse_parameters(func: ast.FunctionDef | ast.AsyncFunctionDef) -> list[dict[str, Any]]:
    args = func.args.args
    defaults = func.args.defaults
    first_default_idx = len(args) - len(defaults)
    params: list[dict[str, Any]] = []
    for idx, arg in enumerate(args):
        has_default = idx >= first_default_idx
        default_repr: Any = None
        if has_default:
            default_node = defaults[idx - first_default_idx]
            if isinstance(default_node, ast.Constant):
                default_repr = default_node.value
            else:
                default_repr = ast.unparse(default_node)
        param: dict[str, Any] = {
            "name": arg.arg,
            "type": ast.unparse(arg.annotation) if arg.annotation else "Any",
            "required": not has_default,
        }
        if has_default:
            param["default"] = default_repr
        params.append(param)
    return params


def _extract_summary(func: ast.FunctionDef | ast.AsyncFunctionDef) -> str:
    doc = ast.get_docstring(func) or ""
    if not doc:
        return ""
    lines = [line.strip() for line in doc.splitlines() if line.strip()]
    return lines[0] if lines else ""


def _build_service_call_graph(tree: ast.Module) -> dict[str, set[str]]:
    direct_svcs: dict[str, set[str]] = {}
    calls_by_fn: dict[str, set[str]] = {}
    for node in tree.body:
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        svcs: set[str] = set()
        callees: set[str] = set()
        for sub in ast.walk(node):
            if isinstance(sub, ast.Call) and isinstance(sub.func, ast.Name):
                if sub.func.id == "_svc":
                    if len(sub.args) >= 2 and all(isinstance(a, ast.Constant) for a in sub.args[:2]):
                        svcs.add(f"{sub.args[0].value}:{sub.args[1].value}")
                else:
                    callees.add(sub.func.id)
        direct_svcs[node.name] = svcs
        calls_by_fn[node.name] = callees

    resolved: dict[str, set[str]] = {}
    for fn_name in direct_svcs:
        seen: set[str] = set()
        acc: set[str] = set()
        stack = [fn_name]
        while stack:
            cur = stack.pop()
            if cur in seen or cur not in direct_svcs:
                continue
            seen.add(cur)
            acc.update(direct_svcs[cur])
            stack.extend(calls_by_fn[cur])
        resolved[fn_name] = acc
    return resolved


def _inspect_function_behavior(
    func: ast.FunctionDef | ast.AsyncFunctionDef,
    annotations: dict[str, bool],
    resolved_svcs: set[str],
) -> tuple[str, dict[str, Any], list[str]]:
    calls_stage = False
    has_revalidate = False
    called_names: set[str] = set()
    used_names: set[str] = set()
    str_literals: set[str] = set()
    param_names = {a.arg for a in func.args.args}

    for sub in ast.walk(func):
        if isinstance(sub, ast.Name):
            used_names.add(sub.id)
        elif isinstance(sub, ast.Constant) and isinstance(sub.value, str):
            str_literals.add(sub.value)
        elif isinstance(sub, ast.Call):
            if isinstance(sub.func, ast.Name):
                called_names.add(sub.func.id)
                if sub.func.id == "_stage":
                    calls_stage = True
                    for kw in sub.keywords:
                        if kw.arg == "revalidate":
                            if not (isinstance(kw.value, ast.Constant) and kw.value.value is None):
                                has_revalidate = True
                    if len(sub.args) >= 6:
                        if not (isinstance(sub.args[5], ast.Constant) and sub.args[5].value is None):
                            has_revalidate = True

    # Infer safety invariants directly from AST symbols in server.py.
    invariants: list[str] = []
    if calls_stage:
        invariants.append("stage_preview_before_commit")
    if has_revalidate:
        invariants.append("commit_revalidation")
    if "_drive_verified_media" in called_names:
        invariants.append("private_snapshot")
    if "_drive_verify_upload_checksum" in called_names or "sha256_file" in used_names:
        invariants.append("sha256_checksum")
    if "_drive_commit_once" in called_names:
        invariants.append("single_attempt_drive_commit")
    if "_drive_timestamp_metadata" in called_names or "created_time" in param_names or "modified_time" in param_names:
        invariants.append("rfc3339_timestamps")
    if "anyone_with_link_acknowledged" in param_names:
        invariants.append("explicit_public_link_ack")
    if "safe_drive_download_name" in used_names:
        invariants.append("collision_safe_download")
    if "HERMES_CRON_SESSION" in str_literals:
        invariants.append("cron_fail_closed")
    if func.name == "google_write_commit":
        invariants.append("single_use_commit")
        invariants.append("audit_logged")
    if func.name == "google_write_cancel":
        invariants.append("audit_logged")

    # Classify mutability and staged-write mode cleanly.
    if func.name in ("google_write_commit", "google_write_cancel", "google_write_list_staged"):
        mutability = "control" if func.name != "google_write_list_staged" else "read"
        stage_mode = "staged_control"
    elif func.name == "google_auth_status":
        mutability = "read"
        stage_mode = "local_control"
    elif calls_stage:
        mutability = "write"
        stage_mode = "staged_write"
    elif not annotations["read_only"] or func.name == "google_gmail_attachment_download":
        mutability = "local_write"
        stage_mode = "local_file_write"
    else:
        mutability = "read"
        stage_mode = "direct_read"

    staged_write = {
        "mode": stage_mode,
        "calls_stage": calls_stage,
        "has_revalidate": has_revalidate,
        "safety_invariants": sorted(set(invariants)),
    }
    return mutability, staged_write, sorted(resolved_svcs)


def _routing_for_tool(name: str, service: str, mutability: str, stage_mode: str) -> dict[str, Any]:
    if service in ("auth", "write_control"):
        return {
            "preferred_backend": "local_control",
            "fallback_backend": None,
            "fallback_policy": "none_local_control",
            "overlap_status": "local_only",
            "hosted_equivalents": [],
            "notes": "Local daemon state/control surface; never delegated upstream.",
        }

    spec = LEGACY_HOSTED_ROUTING.get(name)
    if spec is None:
        if stage_mode == "staged_write":
            fallback_policy = "no_auto_write_failover;local_rest_only"
        else:
            fallback_policy = "none_local_rest_only"
        return {
            "preferred_backend": "local_rest",
            "fallback_backend": None,
            "fallback_policy": fallback_policy,
            "overlap_status": "local_only",
            "hosted_equivalents": [],
            "notes": "No GA hosted Google Workspace MCP equivalent; served via local REST.",
        }

    preferred = spec["preferred_backend"]
    if stage_mode == "staged_write":
        fallback_backend = "local_rest" if preferred == "hosted_mcp" else None
        fallback_policy = "no_auto_write_failover;local_stage_commit_preserved"
    elif preferred == "hosted_mcp":
        fallback_backend = "local_rest"
        fallback_policy = "auto_on_unsupported_or_transport_error;opt_in_for_quota"
    else:
        fallback_backend = None
        fallback_policy = "local_rest_preferred_for_local_contract"

    return {
        "preferred_backend": preferred,
        "fallback_backend": fallback_backend,
        "fallback_policy": fallback_policy,
        "overlap_status": spec["overlap_status"],
        "hosted_equivalents": spec["hosted_equivalents"],
        "notes": spec["notes"],
    }


def build_manifest(server_path: Path) -> dict[str, Any]:
    raw_bytes = server_path.read_bytes()
    normalized = _normalize_lf(raw_bytes)
    source_sha256 = hashlib.sha256(normalized).hexdigest()
    source_text = normalized.decode("utf-8")
    tree = ast.parse(source_text, filename=server_path.name)

    server_name = _extract_server_name(tree)
    svc_graph = _build_service_call_graph(tree)

    tools: list[dict[str, Any]] = []
    prompts: list[dict[str, Any]] = []

    for node in tree.body:
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        for dec in node.decorator_list:
            if not (
                isinstance(dec, ast.Call)
                and isinstance(dec.func, ast.Attribute)
                and isinstance(dec.func.value, ast.Name)
                and dec.func.value.id == "mcp"
            ):
                continue
            if dec.func.attr == "tool":
                title, annotations = _parse_tool_decorator(dec)
                service = _service_for_tool(node.name)
                mutability, staged_write, svc_calls = _inspect_function_behavior(
                    node, annotations, svc_graph.get(node.name, set())
                )
                routing = _routing_for_tool(node.name, service, mutability, staged_write["mode"])
                tools.append(
                    {
                        "name": node.name,
                        "title": title,
                        "service": service,
                        "source_line": node.lineno,
                        "summary": _extract_summary(node),
                        "mutability": mutability,
                        "annotations": annotations,
                        "staged_write": staged_write,
                        "local_rest_services": svc_calls,
                        "return_type": ast.unparse(node.returns) if node.returns else "Any",
                        "parameters": _parse_parameters(node),
                        "routing": routing,
                    }
                )
            elif dec.func.attr == "prompt":
                prompts.append(
                    {
                        "name": node.name,
                        "source_line": node.lineno,
                        "summary": _extract_summary(node),
                        "return_type": ast.unparse(node.returns) if node.returns else "Any",
                        "parameters": _parse_parameters(node),
                    }
                )

    # Validate that every routing entry matches an extracted legacy tool.
    extracted_tool_names = {t["name"] for t in tools}
    unknown_routing = sorted(set(LEGACY_HOSTED_ROUTING) - extracted_tool_names)
    if unknown_routing:
        raise ValueError(f"LEGACY_HOSTED_ROUTING references missing server.py tools: {unknown_routing}")

    # Deterministic canonical ordering: service order, then tool name.
    service_rank = {svc: idx for idx, svc in enumerate(SERVICE_ORDER)}
    tools.sort(key=lambda t: (service_rank[t["service"]], t["name"]))
    prompts.sort(key=lambda p: p["name"])

    # Compute hosted per-product accounting and validate against GA totals.
    overlap_by_product: dict[str, set[str]] = {p["product"]: set() for p in HOSTED_GA_PRODUCTS}
    for t in tools:
        for eq in t["routing"]["hosted_equivalents"]:
            prod = eq["product"]
            upstream = eq["tool"]
            if upstream in overlap_by_product[prod]:
                raise ValueError(f"Duplicate hosted overlap mapping: {prod}:{upstream}")
            overlap_by_product[prod].add(upstream)

    unique_by_product: dict[str, set[str]] = {p["product"]: set() for p in HOSTED_GA_PRODUCTS}
    unique_caps_sorted: list[dict[str, Any]] = []
    prod_rank = {p["product"]: idx for idx, p in enumerate(HOSTED_GA_PRODUCTS)}
    for cap in sorted(
        UNIQUE_HOSTED_ONLY_CAPABILITIES,
        key=lambda c: (prod_rank[c["product"]], c["proposed_name"]),
    ):
        prod = cap["product"]
        upstream = cap["upstream_tool"]
        if upstream in overlap_by_product[prod]:
            raise ValueError(f"Hosted tool listed in both overlap and unique: {prod}:{upstream}")
        if upstream in unique_by_product[prod]:
            raise ValueError(f"Duplicate unique hosted capability: {prod}:{upstream}")
        if cap["proposed_name"] in extracted_tool_names:
            raise ValueError(f"Unique capability collides with legacy tool name: {cap['proposed_name']}")
        unique_by_product[prod].add(upstream)
        endpoints = list(cap["endpoints"])
        is_write = cap["mutability"] == "write"
        unique_caps_sorted.append(
            {
                "proposed_name": cap["proposed_name"],
                "product": prod,
                "upstream_tool": upstream,
                "mutability": cap["mutability"],
                "endpoints": endpoints,
                "requires_v1_endpoint": endpoints == ["/mcp/v1"],
                "preferred_backend": "hosted_mcp",
                "stage_policy": "staged_or_elicited_write_no_auto_failover" if is_write else "direct_read",
                "notes": cap["notes"],
            }
        )

    excluded_by_product: dict[str, set[str]] = {p["product"]: set() for p in HOSTED_GA_PRODUCTS}
    for ex in HOSTED_EXCLUDED_TOOLS:
        excluded_by_product[ex["product"]].add(ex["upstream_tool"])

    ga_products_summary: list[dict[str, Any]] = []
    for p in HOSTED_GA_PRODUCTS:
        prod = p["product"]
        ov_cnt = len(overlap_by_product[prod])
        un_cnt = len(unique_by_product[prod])
        ex_cnt = len(excluded_by_product[prod])
        accounted = ov_cnt + un_cnt + ex_cnt
        if accounted != p["ga_tool_count"]:
            raise ValueError(
                f"Hosted GA count mismatch for {prod}: accounted {accounted} != expected {p['ga_tool_count']}"
            )
        ga_products_summary.append(
            {
                **p,
                "in_scope_tool_count": ov_cnt + un_cnt,
                "overlapping_tool_count": ov_cnt,
                "hosted_only_tool_count": un_cnt,
                "excluded_tool_count": ex_cnt,
            }
        )

    # Service counts for legacy tools.
    counts_by_service = {svc: 0 for svc in SERVICE_ORDER}
    for t in tools:
        counts_by_service[t["service"]] += 1

    staged_write_count = sum(1 for t in tools if t["staged_write"]["calls_stage"])
    revalidate_count = sum(1 for t in tools if t["staged_write"]["has_revalidate"])
    overlapping_legacy_count = sum(
        1 for t in tools if t["routing"]["overlap_status"] != "local_only"
    )
    total_hosted_ga = sum(p["ga_tool_count"] for p in ga_products_summary)
    total_hosted_overlap = sum(p["overlapping_tool_count"] for p in ga_products_summary)
    total_hosted_unique = len(unique_caps_sorted)
    total_hosted_excluded = len(HOSTED_EXCLUDED_TOOLS)

    return {
        "schema_version": MANIFEST_SCHEMA_VERSION,
        "source": {
            "server_name": server_name,
            "python_version_label": PYTHON_SOURCE_VERSION,
            "source_file": "server.py",
            "source_sha256_lf": source_sha256,
            "generator": "scripts/google-workspace-manifest.py",
        },
        "counts": {
            "legacy_tools": len(tools),
            "legacy_prompts": len(prompts),
            "legacy_staged_writes": staged_write_count,
            "legacy_staged_writes_with_revalidate": revalidate_count,
            "legacy_tools_with_hosted_overlap": overlapping_legacy_count,
            "legacy_tools_by_service": counts_by_service,
            "hosted_ga_products": len(ga_products_summary),
            "hosted_ga_tools_total": total_hosted_ga,
            "hosted_ga_tools_in_scope": total_hosted_ga - total_hosted_excluded,
            "hosted_ga_tools_overlapping": total_hosted_overlap,
            "hosted_ga_tools_unique_to_add": total_hosted_unique,
            "hosted_ga_tools_excluded": total_hosted_excluded,
        },
        "overlap_policy": {
            "preserve_legacy_names": True,
            "allow_duplicate_hosted_aliases": False,
            "new_capability_naming_pattern": "google_<product>_<action>",
            "partial_overlap_rule": (
                "Keep one canonical legacy google_* tool; extend schemas additively with "
                "backward-compatible optional parameters and route internally between hosted MCP "
                "and local REST."
            ),
            "new_tool_rule": (
                "Add a new google_<product>_<action> tool only for genuinely new hosted-only "
                "capabilities or user-level REST gaps not already covered by a legacy tool."
            ),
        },
        "routing_policy": {
            "preferred_backend_default": "hosted_mcp",
            "local_rest_role": "hosted_gaps_and_hardened_local_contracts",
            "read_auto_fallback_allowed_on": [
                "unsupported_hosted_capability",
                "transport_timeout_or_connection_error",
                "dns_or_tls_error",
                "http_502_503_504_after_bounded_retry",
            ],
            "auto_fallback_forbidden_on": [
                "http_429_rate_or_quota_limit",
                "http_403_quota_or_policy_error",
                "http_401_authentication_error",
                "http_400_argument_error",
                "elicitation_denial",
                "mcp_protocol_error_e_g_minus_32020",
            ],
            "quota_rest_fallback": "explicit_operator_opt_in_read_only",
            "write_failover_policy": "never_auto_failover_after_uncertain_response",
            "provenance_fields": [
                "backend",
                "upstream_tool",
                "endpoint_mode",
                "fallback_reason",
            ],
        },
        "hosted_boundary": {
            "verification_status": "documented_only",
            "verification_note": (
                "Derived from official Google Workspace MCP documentation without live hosted "
                "credentials or network probes. Live hosted MCP protocol negotiation and tool "
                "discovery remain a separate runtime verification gate."
            ),
            "documentation_sources": [
                "documents/developers.google.com/workspace/guides/mcp-server-tools",
                "documents/developers.google.com/workspace/guides/configure-mcp-servers",
            ],
            "account_boundary": "user_level_workspace",
            "excluded_surfaces": [
                "admin_sdk",
                "google_vault",
                "organization_directory",
                "cloud_identity_admin",
            ],
            "ga_products": ga_products_summary,
            "excluded_tools": HOSTED_EXCLUDED_TOOLS,
            "non_ga_preview_servers": HOSTED_NON_GA_PREVIEW_SERVERS,
            "unique_hosted_only_capabilities": unique_caps_sorted,
        },
        "legacy_tools": tools,
        "legacy_prompts": prompts,
    }


def render_manifest_json(manifest: dict[str, Any]) -> str:
    return json.dumps(manifest, indent=2, ensure_ascii=False) + "\n"


def main(argv: list[str] | None = None) -> int:
    repo_root = Path(__file__).resolve().parent.parent
    parser = argparse.ArgumentParser(
        description="Generate or verify the deterministic Go-port compatibility manifest from server.py."
    )
    parser.add_argument(
        "--server",
        type=Path,
        default=repo_root / "server.py",
        help="Path to Python server.py (default: <repo>/server.py).",
    )
    parser.add_argument(
        "--output",
        type=Path,
        default=repo_root / "internal" / "registry" / "manifest.json",
        help="Path to manifest.json (default: <repo>/internal/registry/manifest.json).",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help="Verify that --output matches regenerated output byte-for-byte without writing.",
    )
    parser.add_argument(
        "--stdout",
        action="store_true",
        help="Write generated manifest JSON to stdout instead of --output.",
    )
    args = parser.parse_args(argv)

    manifest = build_manifest(args.server)
    rendered = render_manifest_json(manifest)

    if args.stdout:
        sys.stdout.write(rendered)
        return 0

    if args.check:
        if not args.output.exists():
            sys.stderr.write(f"manifest missing: {args.output}\n")
            return 1
        existing = args.output.read_bytes().replace(b"\r\n", b"\n").decode("utf-8")
        if existing != rendered:
            sys.stderr.write(
                f"manifest drift detected: {args.output} does not match regenerated output from {args.server}\n"
            )
            return 1
        return 0

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_bytes(rendered.encode("utf-8"))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
