#!/usr/bin/env python3
"""Google Workspace MCP server: Sheets, Drive, Docs, Forms, Gmail, Calendar,
People, Slides, Tasks, Chat, Meet.

Auth: uses the token created by the setup flow (`setup/setup.py --auth-url`, then `--auth-code`):
  token  -> <GOOGLE_WORKSPACE_HOME>/google_token.json
  client -> <GOOGLE_WORKSPACE_HOME>/google_client_secret.json
Auto-refreshes via google-auth-oauthlib. State home resolution:
`GOOGLE_WORKSPACE_HOME` env, else legacy `HERMES_HOME`, else `<server.py dir>/state`.

Return-payload policy (v2.1): read tools return masked subsets by default in
envelopes {items, next_page_token, has_more, result_count} (or budgeted extractions
with truncation flags for docs/slides/gmail bodies); pass full=True where offered
for complete resources. Identity/status fields are never truncated.

Write safety policy (2026-08-11): NO write tool touches Google directly.
Every write tool STAGES the operation: it takes a snapshot, runs deterministic
checks, and returns an operation_id + preview WITHOUT applying anything. The
agent reviews the preview, then applies via google_write_commit(operation_id)
(single-use; revalidates against live state first) or discards via
google_write_cancel(operation_id). Read tools are never gated.
"""
from __future__ import annotations

import base64
import errno
import hashlib
import io
import json
import os
import random
import secrets
import sys
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path

import httplib2
from filelock import FileLock
from google_auth_httplib2 import AuthorizedHttp
from html.parser import HTMLParser
from http.client import HTTPException
from mcp.server import MCPServer
from google.oauth2.credentials import Credentials
from google.auth.transport.requests import Request
from googleapiclient.discovery import build
from googleapiclient.discovery_cache.base import Cache
from googleapiclient.errors import HttpError
from googleapiclient.http import MediaIoBaseDownload, MediaIoBaseUpload
from mcp.types import ToolAnnotations

mcp = MCPServer(
    "google-workspace",
    instructions=(
        "Google Workspace (staged writes). Reads run immediately; every mutating tool "
        "only STAGES and returns operation_id + preview - nothing external changes until "
        "google_write_commit. Flow: read-first (get/search/metadata) -> stage -> "
        "google_write_list_staged to review -> google_write_commit or google_write_cancel "
        "(single-use, revalidates on commit)."
    ),
)


def _state_home() -> Path:
    for var in ("GOOGLE_WORKSPACE_HOME", "HERMES_HOME"):
        env = (os.environ.get(var) or "").strip()
        if env:
            return Path(env)
    return Path(__file__).resolve().parent / "state"


TOKEN_PATH = Path(os.environ.get("GOOGLE_TOKEN_PATH", _state_home() / "google_token.json"))
CLIENT_PATH = Path(os.environ.get("GOOGLE_CLIENT_SECRET_PATH", _state_home() / "google_client_secret.json"))
DOWNLOAD_DIR = Path(os.environ.get("GOOGLE_DOWNLOAD_DIR", _state_home() / "downloads" / "google"))
AUDIT_LOG = _state_home() / "logs" / "google-write-audit.jsonl"


def _check_page_token(page_token: str) -> str:
    """Validate an opaque API cursor: length + charset only, never logged."""
    token = page_token or ""
    if len(token) > 2048 or any(ord(c) < 32 or ord(c) == 127 for c in token):
        raise RuntimeError("page_token looks invalid; use next_page_token verbatim from a prior call.")
    return token


class _MemoryDiscoveryCache(Cache):
    """In-memory discovery-doc cache (FileCache is unavailable with google-auth).

    v2 stdio is single-threaded: no lock. A daemon migration must guard this."""

    def __init__(self, max_entries: int = 16):
        self._docs: dict = {}
        self._max = max_entries

    def get(self, url):
        return self._docs.get(url)

    def set(self, url, content):
        if len(self._docs) >= self._max:
            self._docs.pop(next(iter(self._docs)))
        self._docs[url] = content


_DISCOVERY_CACHE = _MemoryDiscoveryCache()
_CREDS = None            # process-singleton Credentials (v2 stdio: single-threaded)
_SERVICES: dict = {}     # (api_name, version) -> built Resource
_HTTP_LOCAL = threading.local()  # one keep-alive Http per thread (v2.5: was fresh per call)
_STAGED_LOCK = threading.RLock()  # guards _STAGED under fan-out threads (v2.5)
_MAX_GMAIL_FANOUT = 20
_READ_TIMEOUT, _MEDIA_TIMEOUT, _UPLOAD_TIMEOUT = 30, 60, 120
_WRITE_TIMEOUT = 60  # batchUpdate commits (v2.4 first _exec kind=commit consumer)
_BATCH_MAX_REQUESTS = 50  # per-op cap: batches apply sequentially, keep them small
_BATCH_MAX_CHARS = 50000  # total inserted/replacement text per staged op


def _secure_write_json(path: Path, obj: dict) -> None:
    """Atomic JSON write with owner-only perms where supported."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + f".tmp.{os.getpid()}")
    tmp.write_text(json.dumps(obj, indent=2), encoding="utf-8")
    try:
        os.chmod(tmp, 0o600)
    except Exception:
        pass
    os.replace(tmp, path)
    try:
        os.chmod(path, 0o600)
    except Exception:
        pass


def _token_lock() -> FileLock:
    return FileLock(str(TOKEN_PATH) + ".lock", timeout=10)


def _get_creds() -> Credentials:
    global _CREDS
    if _CREDS is not None and _CREDS.valid:
        return _CREDS
    if not TOKEN_PATH.exists():
        raise RuntimeError(
            f"No token at {TOKEN_PATH}. Run the setup flow "
            "(setup.py --auth-url, then --auth-code) first."
        )
    with _token_lock():
        info = json.loads(TOKEN_PATH.read_text(encoding="utf-8"))
        creds = Credentials.from_authorized_user_info(info, scopes=info.get("scopes"))
        if creds.valid:
            _CREDS = creds
            return creds
        if not creds.expired or not creds.refresh_token:
            raise RuntimeError("Token invalid and not refreshable. Re-run setup.py.")
        if CLIENT_PATH.exists():
            # google-auth >= 2.55 makes client_id read-only; rebuild from merged info
            # instead of mutating attributes.
            client = json.loads(CLIENT_PATH.read_text(encoding="utf-8"))
            c = client.get("installed") or client.get("web") or {}
            merged = dict(info)
            merged["client_id"] = c.get("client_id") or info.get("client_id")
            merged["client_secret"] = c.get("client_secret") or info.get("client_secret")
            merged["token_uri"] = c.get("token_uri") or info.get("token_uri")
            creds = Credentials.from_authorized_user_info(merged, scopes=info.get("scopes"))
        creds.refresh(Request())
        _secure_write_json(TOKEN_PATH, json.loads(creds.to_json()))
        _CREDS = creds
        return creds


def _invalidate_auth() -> None:
    """Drop cached creds/services (after 401). Next call re-reads + refreshes."""
    global _CREDS
    _CREDS = None
    _SERVICES.clear()


def _svc(name: str, version: str):
    key = (name, version)
    if key not in _SERVICES:
        _SERVICES[key] = build(
            name, version, credentials=_get_creds(),
            cache=_DISCOVERY_CACHE, num_retries=0,
        )
    return _SERVICES[key]


def _shared_http(timeout: int):
    """Per-thread keep-alive Http: reuses TLS across _exec calls on one thread.
    httplib2.Http is not safe for concurrent sharing, hence thread-local."""
    http = getattr(_HTTP_LOCAL, "http", None)
    if http is None or getattr(_HTTP_LOCAL, "timeout", None) != timeout:
        http = httplib2.Http(timeout=timeout)
        _HTTP_LOCAL.http = http
        _HTTP_LOCAL.timeout = timeout
    return http


def _retryable(exc: Exception) -> bool:
    if isinstance(exc, (TimeoutError, ConnectionError, OSError)):
        return True
    if isinstance(exc, HttpError):
        status = exc.resp.status if exc.resp is not None else 0
        if status in (429, 500, 502, 503, 504):
            return True
        if status == 403:
            reason = ""
            try:
                reason = (exc.error_details or [{}])[0].get("reason", "")
            except Exception:
                pass
            if not reason:
                try:
                    reason = json.loads(exc.content.decode("utf-8", "ignore"))["error"].get("status", "")
                except Exception:
                    pass
            return reason in ("rateLimitExceeded", "userRateLimitExceeded",
                              "quotaExceeded", "backendError")
    return False


def _exec(req, kind: str = "read", timeout: int | None = None):
    """Execute a Google API request with timeouts + bounded retries.

    kind: read | revalidate | commit. Commits retry at most once and only
    pre-response rate limits; ambiguous timeouts surface instead of blind retry."""
    timeout = _READ_TIMEOUT if timeout is None else timeout
    attempts = 4 if kind == "read" else (2 if kind == "revalidate" else 2)
    tried_auth_refresh = False
    for attempt in range(attempts):
        # NOTE: never pass a bare httplib2.Http here - it replaces the
        # credentials-authorized transport and every call 401s.
        # v2.5: thread-local keep-alive transport instead of a fresh socket each call.
        http = AuthorizedHttp(_get_creds(), http=_shared_http(timeout))
        try:
            return req.execute(http=http)
        except HttpError as e:
            status = e.resp.status if e.resp is not None else 0
            if status == 401 and not tried_auth_refresh:
                tried_auth_refresh = True
                _invalidate_auth()
                continue
            if kind == "commit" and status not in (429, 503):
                raise
            if not _retryable(e) or attempt >= attempts - 1:
                raise
            delay = _retry_delay(e, attempt)
            time.sleep(delay)
        except Exception as e:
            if kind == "commit" and attempt >= 1:
                raise
            if not _retryable(e):
                raise
            if attempt >= attempts - 1:
                raise
            delay = min(1.0 * 2 ** attempt + random.uniform(0, 0.5), 20)
            time.sleep(delay)
    raise RuntimeError("unreachable: retry loop exhausted")


def _retry_delay(exc: Exception, attempt: int) -> float:
    """Backoff honoring the server's Retry-After (v2.5); falls back to exponential."""
    try:
        resp = getattr(exc, "resp", None)
        get = getattr(resp, "get", None)
        raw = get("retry-after") if callable(get) else None
        if isinstance(raw, str) and float(raw.strip() or "x") >= 0:
            return min(float(raw.strip()), 60)
    except (TypeError, ValueError):
        pass
    return min(1.0 * 2 ** attempt + random.uniform(0, 0.5), 20)


# ---------------------------------------------------------------- Staged writes

_STAGED: dict = {}  # operation_id -> operation record (in-memory, per session)
STAGED_TTL_SECONDS = 24 * 3600  # staged ops expire after 24h (never applied, just dropped)
STAGED_MAX_OPS = 20


def _purge_expired() -> int:
    """Drop expired staged ops (never applied, just forgotten). Returns count purged."""
    now = time.time()
    with _STAGED_LOCK:
        expired = [oid for oid, op in _STAGED.items()
                   if now - op.get("created_ts", 0) > STAGED_TTL_SECONDS]
        for oid in expired:
            _STAGED.pop(oid, None)
        return len(expired)


_AUDIT_MAX_BYTES = 5 * 1024 * 1024


def _audit_rotate() -> None:
    try:
        if AUDIT_LOG.exists() and AUDIT_LOG.stat().st_size > _AUDIT_MAX_BYTES:
            for i in (3, 2, 1):
                src, dst = f"{AUDIT_LOG}.{i}.gz", f"{AUDIT_LOG}.{i + 1}.gz"
                if Path(src).exists():
                    Path(src).replace(dst)
            import gzip
            with open(AUDIT_LOG, "rb") as fh:
                data = fh.read()
            with gzip.open(f"{AUDIT_LOG}.1.gz", "wb") as fh:
                fh.write(data)
            AUDIT_LOG.write_text("", encoding="utf-8")
            try:
                os.chmod(AUDIT_LOG, 0o600)
            except Exception:
                pass
    except Exception:
        pass


def _audit_scrub_args(tool: str, args: dict | None = None) -> dict:
    """Keep identity + counts, drop bodies. Never logs values/text/attendees."""
    kept: dict = {}
    for k, v in (args or {}).items():
        if k == "requests" and isinstance(v, list):
            # Structural batches: histogram + insert volume, never the text.
            hist: dict = {}
            chars = 0
            for req in v:
                kind = next(iter(req), "?") if isinstance(req, dict) else "?"
                hist[kind] = hist.get(kind, 0) + 1
                try:
                    blob = json.dumps(req, ensure_ascii=False)
                except Exception:
                    blob = ""
                if kind in ("insertText", "replaceAllText"):
                    chars += len(blob)
            kept["requests_count"] = len(v)
            kept["requests_by_kind"] = hist
            kept["requests_chars"] = chars
        elif k.endswith("_id") or k.endswith("_ids") or k in (
                "range_", "range", "role", "status", "space_name",
                "tasklist_id", "calendar_id", "mimeType",
                "created_time", "modified_time"):
            kept[k] = v
        elif k in ("title", "name", "subject", "summary") and isinstance(v, str):
            kept[k] = v[:120]
        elif isinstance(v, (list, tuple)):
            kept[k + "_count"] = len(v)
        elif isinstance(v, str):
            kept[k + "_chars"] = len(v)
        elif isinstance(v, (int, float, bool)) or v is None:
            kept[k] = v
        else:
            kept[k + "_type"] = type(v).__name__
    return kept


def _audit_scrub_result(result) -> dict:
    if not isinstance(result, dict):
        return {"result_type": type(result).__name__}
    kept: dict = {}
    for k in ("id", "documentId", "spreadsheetId", "presentationId",
              "name", "title", "status", "trashed", "htmlLink",
              "spreadsheetUrl", "url", "createdTime", "modifiedTime",
              "timestamp_verification"):
        if k in result:
            v = result[k]
            kept[k] = v[:200] if isinstance(v, str) else v
    return kept


def _audit_event(event: str, op_id: str, tool: str,
                 args: dict | None = None, result=None, error: str | None = None) -> None:
    try:
        AUDIT_LOG.parent.mkdir(parents=True, exist_ok=True)
        _audit_rotate()
        entry = {
            "ts": datetime.now(timezone.utc).isoformat(),
            "event": event,
            "operation_id": op_id,
            "tool": tool,
        }
        if args is not None:
            entry["args"] = _audit_scrub_args(tool, args)
        if result is not None:
            entry["result"] = _audit_scrub_result(result)
        if error is not None:
            entry["error"] = error[:300]
        with open(AUDIT_LOG, "a", encoding="utf-8") as fh:
            fh.write(json.dumps(entry, ensure_ascii=False, default=str) + "\n")
            fh.flush()
            try:
                os.fsync(fh.fileno())
            except Exception:
                pass
    except Exception:
        pass  # audit must never break the flow


def _audit(op_id: str, tool: str, args: dict, result) -> None:
    _audit_event("commit", op_id, tool, args=args, result=result)


def _stage(tool: str, args: dict, apply_fn, checks: list, preview: dict, revalidate=None) -> dict:
    """Register a staged write operation. Nothing touches Google until commit."""
    if not callable(apply_fn):
        raise TypeError(
            f"_stage called without a callable apply_fn for {tool} (got {type(apply_fn).__name__}); "
            "arguments were probably passed in the wrong order"
        )
    op_id = secrets.token_hex(6)
    _purge_expired()
    with _STAGED_LOCK:
        if len(_STAGED) >= STAGED_MAX_OPS:
            raise RuntimeError(
                f"Too many staged operations ({STAGED_MAX_OPS} max). Commit or cancel "
                "existing ones first (google_write_list_staged)."
            )
        _STAGED[op_id] = {
            "tool": tool, "args": args, "apply": apply_fn,
            "revalidate": revalidate, "checks": checks, "preview": preview,
            "staged_at": datetime.now(timezone.utc).isoformat(),
            "created_ts": time.time(),
        }
    _audit_event("stage", op_id, tool, args=args)
    return {
        "staged": True,
        "operation_id": op_id,
        "tool": tool,
        "checks": checks,
        "preview": preview,
        "next_step": (
            "Nothing has been applied. Review the preview and checks, then call "
            "google_write_commit(operation_id) to apply, or "
            "google_write_cancel(operation_id) to discard."
        ),
    }


@mcp.tool(title='Commit Staged Write', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_write_commit(operation_id: str) -> dict:
    """APPLY a staged Google Workspace write operation. Single-use: after commit the
    operation is gone. Revalidates against live state first (refuses if the resource
    changed or disappeared since staging). Logs every commit to the audit file.
    FAILS CLOSED in unattended cron runs (HERMES_CRON_SESSION set) unless
    HERMES_ALLOW_CRON_WRITES=1 is explicitly set."""
    if os.environ.get("HERMES_CRON_SESSION") and not os.environ.get("HERMES_ALLOW_CRON_WRITES"):
        raise RuntimeError(
            "Commit blocked: this is an unattended cron session (HERMES_CRON_SESSION set). "
            "Google writes fail closed in cron. Re-run interactively to apply staged "
            "operations, or set HERMES_ALLOW_CRON_WRITES=1 to explicitly allow."
        )
    _purge_expired()
    with _STAGED_LOCK:
        op = _STAGED.pop(operation_id, None)
    if op is None:
        raise RuntimeError(f"Unknown, cancelled, or already-applied operation: {operation_id}")
    if op.get("revalidate"):
        try:
            op["revalidate"]()
        except Exception as e:
            _audit_event("revalidate_fail", operation_id, op["tool"],
                         args=op.get("args"), error=str(e))
            raise
    try:
        result = op["apply"]()
    except Exception as e:
        _audit_event("commit_error", operation_id, op["tool"],
                     args=op.get("args"), error=str(e))
        raise
    _audit(operation_id, op["tool"], op["args"], result)
    return {"applied": True, "operation_id": operation_id, "tool": op["tool"], "result": result}


@mcp.tool(title='Cancel Staged Write', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=False))
def google_write_cancel(operation_id: str) -> dict:
    """Discard a staged Google Workspace write operation without applying anything."""
    _purge_expired()
    with _STAGED_LOCK:
        op = _STAGED.pop(operation_id, None)
    if op is None:
        raise RuntimeError(f"Unknown, cancelled, or already-applied operation: {operation_id}")
    _audit_event("cancel", operation_id, op["tool"], args=op.get("args"))
    return {"cancelled": True, "operation_id": operation_id, "tool": op["tool"]}


@mcp.tool(title='List Staged Writes', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=False))
def google_write_list_staged() -> list:
    """List all staged (not yet committed/cancelled) Google Workspace write operations."""
    _purge_expired()
    with _STAGED_LOCK:
        return [
            {"operation_id": oid, "tool": op["tool"], "checks": op["checks"],
             "preview": op["preview"], "staged_at": op["staged_at"]}
            for oid, op in _STAGED.items()
        ]


@mcp.tool(title='Auth Status', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=False))
def google_auth_status() -> str:
    """Report whether the Google OAuth token exists and is valid. Use this first."""
    if not TOKEN_PATH.exists():
        return f"NOT_AUTHENTICATED: no token at {TOKEN_PATH}"
    try:
        creds = _get_creds()
    except Exception as exc:  # noqa: BLE001
        return f"AUTH_ERROR: {exc}"
    scopes = getattr(creds, "scopes", None) or []
    return f"AUTHENTICATED: scopes={len(scopes)} valid={creds.valid}"


# ---------------------------------------------------------------- Sheets

@mcp.tool(title='Get Spreadsheet Metadata', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_sheets_metadata(spreadsheet_id: str, ranges: list | None = None,
                         include_grid_data: bool = False, fields: str = "",
                         full: bool = False) -> dict:
    """Get a spreadsheet's full metadata: title, all sheet tabs with sheetId, index,
    gridProperties (row/column counts), sheetType, tab color, hidden state, etc.
    ranges/include_grid_data/fields are passthroughs to spreadsheets.get for large sheets.
    full=True fetches the complete metadata resource (theme, named ranges, filters...)."""
    s = _svc("sheets", "v4")
    params: dict = {"spreadsheetId": spreadsheet_id}
    if ranges:
        params["ranges"] = ranges
    if include_grid_data:
        params["includeGridData"] = True
    if fields:
        params["fields"] = fields
    elif not full:
        params["fields"] = ("spreadsheetId,properties(title,locale,timeZone),"
                            "sheets(properties(sheetId,title,index,gridProperties,sheetType,hidden,tabColor),merges)")
    return _exec(s.spreadsheets().get(**params), kind="read")


@mcp.tool(title='Read Sheet Range', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_sheets_read(spreadsheet_id: str, range_: str, major_dimension: str = "ROWS",
                     value_render_option: str = "FORMATTED_VALUE",
                     date_time_render_option: str = "SERIAL_NUMBER") -> dict:
    """Read cells from a spreadsheet. range_ like 'Sheet1!A1:D10' or 'A1:D10'.
    Returns the full response: range, majorDimension, and the values grid.
    value_render_option FORMATTED_VALUE/UNFORMATTED_VALUE/FORMULA;
    date_time_render_option SERIAL_NUMBER/FORMATTED_STRING."""
    s = _svc("sheets", "v4")
    return _exec(s.spreadsheets().values().get(
        spreadsheetId=spreadsheet_id, range=range_, majorDimension=major_dimension,
        valueRenderOption=value_render_option,
        dateTimeRenderOption=date_time_render_option), kind="read")


_FORMULA_LEADS = ("=", "+", "-", "@", "\uff1d", "\uff0b", "\uff0d", "\uff20")


def _find_formula_cells(values: list) -> list:
    """Cells that Sheets would evaluate as formulas under USER_ENTERED.

    Returns [(row, col, preview)] using 1-based A1-style positions."""
    hits = []
    for r, row in enumerate(values or []):
        if not isinstance(row, (list, tuple)):
            continue
        for c, v in enumerate(row):
            if not isinstance(v, str):
                continue
            s = v.lstrip(" \t\r\n")
            if s[:1] in _FORMULA_LEADS or s[:1] in ("\t",):
                hits.append((r + 1, c + 1, v[:80]))
    return hits


@mcp.tool(title='Update Sheet Range (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_sheets_update(spreadsheet_id: str, range_: str, values: list,
                       value_input_option: str = "RAW",
                       major_dimension: str = "ROWS",
                       allow_formulas: bool = False) -> dict:
    """STAGED write: overwrite cells in a spreadsheet. values = list of rows, each a list
    of cell values. value_input_option RAW stores literal strings (safe default);
    USER_ENTERED parses dates/formulas/currency like the UI (requires allow_formulas=True
    when any cell looks like a formula, to block formula injection). major_dimension
    default 'ROWS'. Returns a preview
    (current vs new values) + operation_id; apply with google_write_commit. Refuses to
    commit if the range changed since staging."""
    s = _svc("sheets", "v4")
    flagged = _find_formula_cells(values) if value_input_option == "USER_ENTERED" else []
    if flagged and not allow_formulas:
        raise RuntimeError(
            f"BLOCKED: {len(flagged)} cell(s) look like formulas under USER_ENTERED "
            f"(first at row {flagged[0][0]}, col {flagged[0][1]}: {flagged[0][2]!r}). "
            "Prefix with ' to store as text, or re-stage with allow_formulas=True."
        )
    before = s.spreadsheets().values().get(
        spreadsheetId=spreadsheet_id, range=range_).execute().get("values", [])

    def apply():
        s2 = _svc("sheets", "v4")
        body = {"values": values, "majorDimension": major_dimension}
        return s2.spreadsheets().values().update(
            spreadsheetId=spreadsheet_id, range=range_,
            valueInputOption=value_input_option, body=body
        ).execute()

    def revalidate():
        cur = _svc("sheets", "v4").spreadsheets().values().get(
            spreadsheetId=spreadsheet_id, range=range_).execute().get("values", [])
        if cur != before:
            raise RuntimeError(
                f"Range {range_} changed since staging; refusing to overwrite. Re-stage the update."
            )

    preview = {"range": range_, "before": before, "after": values,
               "value_input_option": value_input_option}
    if flagged:
        preview["formula_warning"] = (f"{len(flagged)} formula-like cell(s) explicitly allowed "
                                      f"(first at row {flagged[0][0]}, col {flagged[0][1]})")
    return _stage("google_sheets_update",
                  {"spreadsheet_id": spreadsheet_id, "range": range_, "values": values,
                   "value_input_option": value_input_option, "major_dimension": major_dimension,
                   "allow_formulas": allow_formulas},
                  apply, [f"range {range_} read OK, {len(before)} row(s) currently present"],
                  preview, revalidate)


@mcp.tool(title='Append Sheet Rows (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_sheets_append(spreadsheet_id: str, range_: str, values: list,
                       value_input_option: str = "RAW",
                       insert_data_option: str = "INSERT_ROWS",
                       allow_formulas: bool = False,
                       overwrite_acknowledged: bool = False) -> dict:
    """STAGED write: append rows to a spreadsheet. values = list of rows, each a list of cell values.
    value_input_option RAW stores literal strings (safe default); USER_ENTERED parses like the UI
    (requires allow_formulas=True when any cell looks like a formula). insert_data_option
    INSERT_ROWS appends; OVERWRITE clobbers from the range down (requires
    overwrite_acknowledged=True). Returns a preview + operation_id; apply with
    google_write_commit."""
    if insert_data_option not in {"INSERT_ROWS", "OVERWRITE"}:
        raise RuntimeError("insert_data_option must be INSERT_ROWS or OVERWRITE.")
    if insert_data_option == "OVERWRITE" and not overwrite_acknowledged:
        raise RuntimeError(
            "OVERWRITE clobbers existing cells: re-stage with overwrite_acknowledged=True to confirm.")
    flagged = _find_formula_cells(values) if value_input_option == "USER_ENTERED" else []
    if flagged and not allow_formulas:
        raise RuntimeError(
            f"BLOCKED: {len(flagged)} cell(s) look like formulas under USER_ENTERED "
            f"(first at row {flagged[0][0]}, col {flagged[0][1]}: {flagged[0][2]!r}). "
            "Prefix with ' to store as text, or re-stage with allow_formulas=True."
        )
    s = _svc("sheets", "v4")
    current = s.spreadsheets().values().get(
        spreadsheetId=spreadsheet_id, range=range_).execute().get("values", [])

    def apply():
        s2 = _svc("sheets", "v4")
        body = {"values": values}
        return s2.spreadsheets().values().append(
            spreadsheetId=spreadsheet_id, range=range_, valueInputOption=value_input_option,
            insertDataOption=insert_data_option, body=body,
        ).execute()

    preview = {"range": range_, "current_row_count": len(current), "rows_to_append": values,
               "value_input_option": value_input_option,
               "insert_data_option": insert_data_option}
    if insert_data_option == "OVERWRITE":
        preview["danger"] = f"DESTRUCTIVE OVERWRITE starting at {range_}"
    if flagged:
        preview["formula_warning"] = (f"{len(flagged)} formula-like cell(s) explicitly allowed "
                                      f"(first at row {flagged[0][0]}, col {flagged[0][1]})")
    return _stage("google_sheets_append",
                  {"spreadsheet_id": spreadsheet_id, "range": range_, "values": values,
                   "value_input_option": value_input_option, "insert_data_option": insert_data_option,
                   "allow_formulas": allow_formulas,
                   "overwrite_acknowledged": overwrite_acknowledged},
                  apply, [f"range {range_} read OK, {len(current)} row(s) present"],
                  preview, None)


@mcp.tool(title='Create Spreadsheet (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_sheets_create(title: str, sheet_name: str = "Sheet1", locale: str = "",
                         time_zone: str = "", row_count: int = 0,
                         column_count: int = 0) -> dict:
    """STAGED write: create a new spreadsheet with the given title and one tab
    (sheet_name default 'Sheet1'). locale like 'en_US', time_zone like
    'America/New_York', row_count/column_count default 0 = auto. Returns a preview +
    operation_id; apply with google_write_commit."""
    import re as _re
    if locale and not _re.fullmatch(r"[a-z]{2}_[A-Z]{2}", locale):
        raise RuntimeError(f"locale must look like 'en_US' (got {locale!r}).")
    if time_zone:
        try:
            from zoneinfo import available_timezones
            zones = available_timezones()
            if zones and time_zone not in zones:
                raise RuntimeError(f"Unknown time_zone {time_zone!r}.")
        except ImportError:
            pass
    if not (0 <= row_count <= 10000) or not (0 <= column_count <= 1000):
        raise RuntimeError("row_count must be 0-10000 and column_count 0-1000.")
    def apply():
        s = _svc("sheets", "v4")
        props: dict = {"title": title}
        if locale:
            props["locale"] = locale
        if time_zone:
            props["timeZone"] = time_zone
        grid: dict = {"title": sheet_name}
        if row_count > 0 or column_count > 0:
            grid["gridProperties"] = {}
            if row_count > 0:
                grid["gridProperties"]["rowCount"] = row_count
            if column_count > 0:
                grid["gridProperties"]["columnCount"] = column_count
        body = {"properties": props, "sheets": [{"properties": grid}]}
        return s.spreadsheets().create(body=body).execute()

    return _stage("google_sheets_create",
                  {"title": title, "sheet_name": sheet_name, "locale": locale,
                   "time_zone": time_zone},
                  apply, ["title non-empty"],
                  {"title": title, "first_tab": sheet_name, "locale": locale,
                   "time_zone": time_zone}, None)


# ---------------------------------------------------------------- Drive

_DRIVE_FIELDS = ("id,name,mimeType,size,createdTime,modifiedTime,trashed,"
                 "parents,webViewLink,md5Checksum,sha256Checksum,version")
_DRIVE_LIST_FIELDS = (
    "nextPageToken,incompleteSearch,files(id,name,mimeType,size,createdTime,"
    "modifiedTime,trashed,parents,owners(displayName,emailAddress),webViewLink,"
    "capabilities(canDownload))"
)
_DRIVE_FOLDER_MIME = "application/vnd.google-apps.folder"
_DRIVE_PERMISSION_FIELDS = (
    "id,type,role,emailAddress,displayName,domain,allowFileDiscovery,expirationTime,"
    "permissionDetails(permissionType,role,inherited,inheritedFrom)"
)


def _drive_page_size(value: int) -> int:
    if value < 1:
        raise ValueError("max_results must be a positive integer.")
    return min(value, 1000)


def _drive_parent(parent_folder_id: str) -> dict | None:
    """Verify a destination is a live folder and the user can add children."""
    if not parent_folder_id:
        return None
    d = _svc("drive", "v3")
    folder = _exec(d.files().get(
        fileId=parent_folder_id, supportsAllDrives=True,
        fields="id,name,mimeType,trashed,capabilities(canAddChildren)"),
        kind="read")
    if folder.get("trashed") or folder.get("mimeType") != _DRIVE_FOLDER_MIME:
        raise RuntimeError(f"Drive destination {parent_folder_id} is not an active folder.")
    if (folder.get("capabilities") or {}).get("canAddChildren") is not True:
        raise RuntimeError(f"No permission to add files to folder {parent_folder_id}.")
    return folder


def _drive_file(file_id: str, fields: str = "") -> dict:
    return _exec(_svc("drive", "v3").files().get(
        fileId=file_id, supportsAllDrives=True,
        fields=fields or "id,name,mimeType,trashed,version,modifiedTime,parents,"
                         "capabilities(canEdit,canCopy,canShare,canTrash)"),
        kind="read")


def _drive_live_file(meta: dict, capability: str = "") -> None:
    if meta.get("trashed"):
        raise RuntimeError("Target file is trashed; stage the operation again.")
    if capability and (meta.get("capabilities") or {}).get(capability) is not True:
        raise RuntimeError(f"Drive denies {capability} on this file.")


class _DriveCommitHttp(httplib2.Http):
    def _conn_request(self, conn, request_uri, method, body, headers):
        # httplib2 0.32.0 can replay a request after BadStatusLine even
        # when RETRIES is 1. Send once at the connection layer.
        try:
            if conn.sock is None:
                conn.connect()
            conn.request(method, request_uri, body, headers)
            response = conn.getresponse()
            content = response.read()
        except (OSError, HTTPException):
            conn.close()
            raise
        response = httplib2.Response(response)
        return response, httplib2._decompressContent(response, content, self.limit_kwargs)


def _drive_upload_resumable(req, http):
    """Retry explicit transient responses and recover chunks within their session."""
    retries = 0
    while True:
        try:
            _, result = req.next_chunk(http=http, num_retries=0)
        except (OSError, HTTPException, httplib2.HttpLib2Error, HttpError) as exc:
            if retries == 3:
                raise
            if isinstance(exc, HttpError):
                status = exc.resp.status
                if status != 429 and not 500 <= status < 600:
                    raise
            elif req.resumable_uri is None:
                # An ambiguous initiation has no session to query.
                raise
            # After a failed chunk, next_chunk queries the session's byte range.
            time.sleep(_retry_delay(exc, retries))
            retries += 1
        else:
            if result is not None:
                return result
            retries = 0


def _drive_commit_once(req, file_id: str = "", *, resumable: bool = False):
    """Execute a Drive write without replaying an unconfirmed request."""
    transport = _DriveCommitHttp(timeout=_WRITE_TIMEOUT)
    transport.follow_redirects = False
    http = AuthorizedHttp(_get_creds(), http=transport)
    try:
        if resumable:
            return _drive_upload_resumable(req, http)
        return req.execute(http=http, num_retries=0)
    except (OSError, HTTPException, httplib2.HttpLib2Error, ValueError, HttpError) as exc:
        if isinstance(exc, HttpError) and exc.resp.status < 500:
            raise
        target = f"Drive file {file_id}" if file_id else "Drive"
        raise RuntimeError(
            f"Drive write outcome is unknown. Inspect {target} before staging again."
        ) from exc
    finally:
        transport.close()


def _drive_allocate_file_id() -> str:
    """Reserve an ID before a binary upload so retries cannot duplicate it.

    If a commit becomes ambiguous, inspect this file ID in Drive before
    staging a new upload. Generating an ID does not create the file.
    """
    result = _exec(_svc("drive", "v3").files().generateIds(
        count=1, space="drive"), kind="read")
    ids = result.get("ids") or []
    if len(ids) != 1 or not isinstance(ids[0], str) or not ids[0]:
        raise RuntimeError("Drive did not return a usable pre-generated file ID.")
    return ids[0]


def _drive_snapshot(meta: dict) -> tuple:
    """Include version to catch metadata changes even when timestamps are preserved."""
    return (meta.get("version"), meta.get("modifiedTime"),
            meta.get("name"), tuple(meta.get("parents") or ()))


def _drive_timestamp_metadata(created_time: str = "", modified_time: str = "") -> dict:
    from drive_safety import validate_drive_timestamp
    body = {}
    if created_time:
        body["createdTime"] = validate_drive_timestamp(created_time, "created_time")
    if modified_time:
        body["modifiedTime"] = validate_drive_timestamp(modified_time, "modified_time")
    return body


def _drive_timestamp_verification(requested: dict, actual: dict) -> dict:
    from drive_safety import timestamps_match
    return {key: {
        "requested": value,
        "actual": actual.get(key),
        "matches": timestamps_match(value, actual.get(key, "")),
    } for key, value in requested.items() if key in {"createdTime", "modifiedTime"}}


@mcp.tool(title='Search Drive', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_search(query: str = "", max_results: int = 10, page_token: str = "",
                        full: bool = False, drive_id: str = "") -> dict:
    """Search Drive, optionally limiting results to one shared drive via drive_id.
    Returns items, next_page_token, has_more, incomplete_search and result_count.
    Supply a Drive API query, not a natural-language query."""
    d = _svc("drive", "v3")
    params = dict(q=query or None, pageSize=_drive_page_size(max_results),
                  fields="nextPageToken,incompleteSearch,files(*)" if full else _DRIVE_LIST_FIELDS,
                  orderBy="modifiedTime desc", pageToken=_check_page_token(page_token) or None,
                  supportsAllDrives=True, includeItemsFromAllDrives=True)
    if drive_id:
        params.update(corpora="drive", driveId=drive_id)
    resp = _exec(d.files().list(**params), kind="read")
    items = resp.get("files", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "incomplete_search": bool(resp.get("incompleteSearch")),
            "result_count": len(items)}


@mcp.tool(title='Get Drive File Metadata', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_get(file_id: str, full: bool = False) -> dict:
    """Return Drive file metadata; full=True requests all fields explicitly."""
    d = _svc("drive", "v3")
    return _exec(d.files().get(
        fileId=file_id, supportsAllDrives=True,
        fields="*" if full else
               "id,name,mimeType,size,createdTime,modifiedTime,trashed,parents,"
               "owners(displayName,emailAddress),webViewLink,webContentLink,shared,"
               "capabilities(canDownload,canEdit,canShare),"
               "permissions(type,role,emailAddress)"), kind="read")


def _drive_rename_noreplace(temp: Path, out: Path) -> None:
    """Use the platform's exclusive rename on volumes without hard links."""
    import ctypes

    libc = ctypes.CDLL(None, use_errno=True)
    src, dst = os.fsencode(temp), os.fsencode(out)
    try:
        if sys.platform == "linux":
            at_fdcwd, rename_noreplace = -100, 1
            result = libc.renameat2(at_fdcwd, src, at_fdcwd, dst, rename_noreplace)
        elif sys.platform == "darwin":
            rename_excl = 0x00000004
            result = libc.renamex_np(src, dst, rename_excl)
        else:
            raise AttributeError("no exclusive rename API for this platform")
    except AttributeError as exc:
        raise OSError(errno.ENOTSUP, "Atomic no-replace rename is unavailable") from exc
    if result != 0:
        error = ctypes.get_errno()
        raise OSError(error, os.strerror(error), out)


def _drive_publish_download(temp: Path, out: Path) -> Path:
    """Publish the completed file atomically without replacing an existing name."""
    use_link = os.name != "nt"
    rename = _drive_rename_noreplace if use_link else os.rename
    for attempt in range(10):
        candidate = (out if not attempt else
                     out.with_name(f"{out.stem}-{secrets.token_hex(6)}{out.suffix}"))
        try:
            if use_link:
                try:
                    os.link(temp, candidate)
                except OSError as exc:
                    if exc.errno not in (errno.EPERM, errno.ENOTSUP, errno.EOPNOTSUPP,
                                         errno.EXDEV, errno.ENOSYS):
                        raise
                    use_link = False
            if not use_link:
                rename(temp, candidate)
        except FileExistsError:
            continue
        except OSError as exc:
            raise RuntimeError(
                f"Could not publish download. Completed data kept at {temp.absolute()}."
            ) from exc
        if use_link:
            try:
                temp.unlink()
            except OSError as exc:
                raise RuntimeError(
                    f"Download published at {candidate.absolute()}. "
                    f"Could not remove temporary file at {temp.absolute()}."
                ) from exc
        return candidate
    raise RuntimeError(
        f"Could not allocate a unique download filename. Completed data kept at {temp.absolute()}.")


@mcp.tool(title='Download Drive File', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_download(file_id: str, export_mime: str = "") -> dict:
    """Download/export a Drive file to an ID-prefixed local path.
    Download to a unique .part file and publish atomically only on success."""
    from drive_safety import safe_drive_download_name
    d = _svc("drive", "v3")
    meta = _drive_file(file_id, "id,name,mimeType,trashed,sha256Checksum,capabilities(canDownload)")
    _drive_live_file(meta, "canDownload")
    name = meta.get("name", file_id)
    mime = meta.get("mimeType", "")
    DOWNLOAD_DIR.mkdir(parents=True, exist_ok=True)
    safe = safe_drive_download_name(name, file_id)
    if mime.startswith("application/vnd.google-apps"):
        target = export_mime or {
            "application/vnd.google-apps.document": "application/pdf",
            "application/vnd.google-apps.spreadsheet": "text/csv",
            "application/vnd.google-apps.presentation": "application/pdf",
            "application/vnd.google-apps.drawing": "image/png",
        }.get(mime)
        if not target:
            raise RuntimeError(f"Cannot export Google-native MIME type {mime}.")
        ext = {
            "application/pdf": "pdf", "text/plain": "txt", "text/csv": "csv",
            "image/png": "png",
            "application/vnd.openxmlformats-officedocument.wordprocessingml.document": "docx",
        }.get(target, "bin")
        out = DOWNLOAD_DIR / f"{safe}.{ext}"
        req = d.files().export_media(fileId=file_id, mimeType=target)
    else:
        out = DOWNLOAD_DIR / safe
        req = d.files().get_media(fileId=file_id, supportsAllDrives=True)
    from drive_safety import sha256_file
    temp = out.with_name(f"{out.name}.part.{secrets.token_hex(6)}")
    try:
        with io.FileIO(str(temp), "wb") as stream:
            downloader = MediaIoBaseDownload(stream, req, chunksize=8 * 1024 * 1024)
            done = False
            while not done:
                _, done = downloader.next_chunk(num_retries=3)
        remote_sha256 = meta.get("sha256Checksum")
        if remote_sha256 and sha256_file(temp).lower() != remote_sha256.lower():
            raise RuntimeError("Downloaded bytes do not match Drive's SHA-256 checksum.")
    except BaseException:
        temp.unlink(missing_ok=True)
        raise
    out = _drive_publish_download(temp, out)
    return {"path": str(out), "name": name, "mimeType": mime,
            "size": out.stat().st_size, "exported": mime.startswith("application/vnd.google-apps"),
            "sha256_verified": bool(meta.get("sha256Checksum")) if not mime.startswith("application/vnd.google-apps") else None}


@contextmanager
def _drive_verified_media(path: Path, size: int, mtime_ns: int, expected: str, mime: str):
    """Copy approved bytes to a private stream and keep it open through transfer."""
    digest = hashlib.sha256()
    with tempfile.TemporaryFile(mode="w+b") as snapshot:
        with path.open("rb") as source:
            for chunk in iter(lambda: source.read(1024 * 1024), b""):
                snapshot.write(chunk)
                digest.update(chunk)
                if snapshot.tell() > size:
                    break
            stat = os.fstat(source.fileno())
            if (stat.st_mtime_ns != mtime_ns or stat.st_size != size
                    or snapshot.tell() != size or digest.hexdigest() != expected):
                raise RuntimeError("Local file changed after staging; stage again.")
        snapshot.seek(0)
        yield MediaIoBaseUpload(snapshot, mimetype=mime, resumable=True,
                                chunksize=8 * 1024 * 1024)


def _drive_verify_upload_checksum(result: dict, expected: str, file_id: str) -> None:
    remote = result.get("sha256Checksum")
    if remote and remote.lower() != expected:
        raise RuntimeError(
            f"Drive SHA-256 checksum mismatch. Drive file {file_id} may already "
            "have changed. Inspect it before staging again."
        )
    result["sha256_verified"] = True if remote else None


@mcp.tool(title='Upload to Drive (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_upload(local_path: str, name: str = "", parent_folder_id: str = "",
                        created_time: str = "", modified_time: str = "") -> dict:
    """STAGE a resumable upload. Optional RFC 3339 timestamps require an offset.
    Commit validates the file and destination again; response reports actual dates.
    These metadata dates do NOT alter Google Drive activity/audit history."""
    import mimetypes
    from drive_safety import sha256_file
    p = Path(local_path).expanduser()
    if not p.is_file():
        raise RuntimeError(f"Local file not found or not a regular file: {local_path}")
    if not (name or p.name).strip():
        raise ValueError("Drive filename must be non-empty.")
    timestamps = _drive_timestamp_metadata(created_time, modified_time)
    parent = _drive_parent(parent_folder_id)
    digest = sha256_file(p)
    stat = p.stat()
    size, mtime_ns = stat.st_size, stat.st_mtime_ns
    target_name = name or p.name
    allocated_id = _drive_allocate_file_id()

    def apply():
        d = _svc("drive", "v3")
        body = {"id": allocated_id, "name": target_name, **timestamps}
        if parent_folder_id:
            body["parents"] = [parent_folder_id]
        mime = mimetypes.guess_type(target_name)[0] or "application/octet-stream"
        with _drive_verified_media(p, size, mtime_ns, digest, mime) as media:
            req = d.files().create(body=body, media_body=media,
                                   fields=_DRIVE_FIELDS, supportsAllDrives=True)
            result = _drive_commit_once(req, allocated_id, resumable=True)
        _drive_verify_upload_checksum(result, digest, allocated_id)
        if timestamps:
            result["timestamp_verification"] = _drive_timestamp_verification(timestamps, result)
        result["reserved_file_id"] = allocated_id
        return result

    def revalidate():
        if not p.is_file():
            raise RuntimeError("Local file disappeared before commit; stage again.")
        current = p.stat()
        if current.st_size != size or current.st_mtime_ns != mtime_ns:
            raise RuntimeError("Local file changed after staging; stage again.")
        if parent_folder_id:
            _drive_parent(parent_folder_id)

    return _stage("google_drive_upload",
                  {"local_path": str(p), "name": target_name,
                   "parent_folder_id": parent_folder_id,
                   "created_time": created_time, "modified_time": modified_time,
                   "allocated_file_id": allocated_id},
                  apply,
                  [f"regular local file ({size} bytes, sha256:{digest[:16]})",
                   "destination folder verified" if parent else "upload to My Drive root",
                   "custom timestamps validated" if timestamps else "Drive default timestamps"],
                  {"local_path": str(p), "target_name": target_name,
                   "parent_folder_id": parent_folder_id, "size": size,
                   "sha256": digest[:16], "allocated_file_id": allocated_id,
                   "requested_timestamps": timestamps}, revalidate)


@mcp.tool(title='Create Drive Folder (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_create_folder(name: str, parent_folder_id: str = "") -> dict:
    """STAGE folder creation; validate the parent at stage and again at commit."""
    if not name.strip():
        raise ValueError("Folder name must be non-empty.")
    _drive_parent(parent_folder_id)

    def apply():
        body = {"name": name, "mimeType": _DRIVE_FOLDER_MIME}
        if parent_folder_id:
            body["parents"] = [parent_folder_id]
        return _drive_commit_once(_svc("drive", "v3").files().create(
            body=body, fields=_DRIVE_FIELDS, supportsAllDrives=True))

    def revalidate():
        _drive_parent(parent_folder_id)

    return _stage("google_drive_create_folder",
                  {"name": name, "parent_folder_id": parent_folder_id},
                  apply, ["nonempty name", "destination verified"],
                  {"name": name, "parent_folder_id": parent_folder_id}, revalidate)


@mcp.tool(title='Share Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_drive_share(file_id: str, email: str = "", role: str = "reader",
                       anyone_with_link_acknowledged: bool = False) -> dict:
    """STAGE sharing. Public link sharing requires an explicit acknowledgement."""
    import re
    if role not in {"reader", "writer", "commenter"}:
        raise ValueError("role must be reader, writer or commenter.")
    if email and (not re.fullmatch(r"[^@\s]+@[^@\s]+", email)):
        raise ValueError("email must be an email address without whitespace.")
    if not email and not anyone_with_link_acknowledged:
        raise ValueError(
            "Refusing public-link sharing without anyone_with_link_acknowledged=True.")
    meta = _drive_file(file_id)
    _drive_live_file(meta, "canShare")
    d = _svc("drive", "v3")

    def current_permissions():
        return sorted(_drive_list_permissions(d, file_id), key=lambda entry: entry.get("id", ""))

    existing = current_permissions()

    def apply():
        body = {"role": role, "type": "user" if email else "anyone"}
        if email:
            body["emailAddress"] = email
        else:
            body["allowFileDiscovery"] = False
        return _drive_commit_once(d.permissions().create(
            fileId=file_id, body=body, fields=_DRIVE_PERMISSION_FIELDS,
            supportsAllDrives=True))

    def revalidate():
        _drive_live_file(_drive_file(file_id), "canShare")
        if current_permissions() != existing:
            raise RuntimeError("Sharing permissions changed since staging; stage again.")

    return _stage("google_drive_share",
                  {"file_id": file_id, "email": email, "role": role,
                   "anyone_with_link_acknowledged": anyone_with_link_acknowledged},
                  apply, ["file is available", "sharing target explicitly approved"],
                  {"file_id": file_id, "new_permission": {
                      "type": "user" if email else "anyone", "email": email, "role": role,
                      **({} if email else {"allowFileDiscovery": False})},
                   "danger": "PUBLIC LINK ACCESS" if not email else "",
                   "current_permissions": existing}, revalidate)


@mcp.tool(title='Trash Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_drive_trash(file_id: str) -> dict:
    """STAGE moving a file to trash; refuse if its version changed before commit."""
    meta = _drive_file(file_id)
    _drive_live_file(meta, "canTrash")
    snap = _drive_snapshot(meta)

    def apply():
        changed = _exec(_svc("drive", "v3").files().update(
            fileId=file_id, body={"trashed": True},
            fields="id,name,trashed,modifiedTime", supportsAllDrives=True),
            kind="commit", timeout=_WRITE_TIMEOUT)
        return {"trashed": file_id, "name": changed.get("name"),
                "trashed_time": changed.get("modifiedTime")}

    def revalidate():
        current = _drive_file(file_id)
        _drive_live_file(current, "canTrash")
        if _drive_snapshot(current) != snap:
            raise RuntimeError("Target file changed since staging; stage again.")

    return _stage("google_drive_trash", {"file_id": file_id},
                  apply, ["file is not trashed", "trash capability verified"],
                  {"file_id": file_id, "name": meta.get("name"),
                   "mimeType": meta.get("mimeType")}, revalidate)


# ---------------------------------------------------------------- Drive v2.6 coverage

@mcp.tool(title='Drive Account Capabilities', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_about() -> dict:
    """Read the current account's Drive identity, storage quota and supported formats."""
    return _exec(_svc("drive", "v3").about().get(
        fields="user(displayName,emailAddress,permissionId),"
               "storageQuota(limit,usage,usageInDrive,usageInDriveTrash),"
               "importFormats,exportFormats,canCreateDrives"), kind="read")


@mcp.tool(title='List Shared Drives', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_shared_drives(max_results: int = 100, page_token: str = "",
                               full: bool = False) -> dict:
    """List shared drives accessible to the current account, with cursor pagination."""
    fields = "nextPageToken,drives(*)" if full else (
        "nextPageToken,drives(id,name,createdTime,hidden)")
    result = _exec(_svc("drive", "v3").drives().list(
        pageSize=min(_drive_page_size(max_results), 100),
        pageToken=_check_page_token(page_token) or None,
        fields=fields), kind="read")
    token = result.get("nextPageToken") or ""
    drives = result.get("drives", [])
    return {"items": drives, "next_page_token": token,
            "has_more": bool(token), "result_count": len(drives)}


@mcp.tool(title='Get Drive Changes Cursor', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_changes_start(drive_id: str = "") -> dict:
    """Fetch the start-page token for subsequent Drive change polling."""
    params = {"supportsAllDrives": True, "fields": "startPageToken"}
    if drive_id:
        params["driveId"] = drive_id
    result = _exec(_svc("drive", "v3").changes().getStartPageToken(**params), kind="read")
    return {"start_page_token": result.get("startPageToken", ""),
            "drive_id": drive_id}


@mcp.tool(title='Read Drive Changes', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_changes(page_token: str, max_results: int = 100,
                         drive_id: str = "", include_removed: bool = True,
                         full: bool = False) -> dict:
    """Poll Drive changes using a cursor from changes_start or a previous page.
    At the end, persist new_start_page_token for the next polling interval."""
    if not page_token:
        raise ValueError("page_token is required; first call google_drive_changes_start.")
    params = {"pageToken": _check_page_token(page_token),
              "pageSize": _drive_page_size(max_results),
              "includeRemoved": include_removed,
              "supportsAllDrives": True, "includeItemsFromAllDrives": True,
              "fields": "nextPageToken,newStartPageToken,changes(*)" if full else
                        "nextPageToken,newStartPageToken,"
                        "changes(fileId,removed,time,changeType,driveId,"
                        "file(id,name,mimeType,trashed,modifiedTime,parents))"}
    if drive_id:
        params["driveId"] = drive_id
    resp = _exec(_svc("drive", "v3").changes().list(**params), kind="read")
    items = resp.get("changes", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "new_start_page_token": resp.get("newStartPageToken") or "",
            "result_count": len(items), "drive_id": drive_id}


@mcp.tool(title='List Drive File Revisions', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_revisions(file_id: str, max_results: int = 100,
                           page_token: str = "", full: bool = False) -> dict:
    """List Drive revisions. Editor revision history may be more complete in the UI."""
    meta = _drive_file(file_id, "id,trashed,capabilities(canReadRevisions)")
    _drive_live_file(meta, "canReadRevisions")
    result = _exec(_svc("drive", "v3").revisions().list(
        fileId=file_id, pageSize=min(_drive_page_size(max_results), 1000),
        pageToken=_check_page_token(page_token) or None,
        fields="nextPageToken,revisions(*)" if full else
               "nextPageToken,revisions(id,mimeType,modifiedTime,size,keepForever)"),
        kind="read")
    token = result.get("nextPageToken") or ""
    items = result.get("revisions", [])
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items), "file_id": file_id}


@mcp.tool(title='List Drive File Comments', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_comments(file_id: str, max_results: int = 100,
                          page_token: str = "", include_deleted: bool = False,
                          full: bool = False) -> dict:
    """List Drive comments. Unanchored comments may appear differently in Docs UI."""
    resp = _exec(_svc("drive", "v3").comments().list(
        fileId=file_id, pageSize=min(_drive_page_size(max_results), 100),
        pageToken=_check_page_token(page_token) or None,
        includeDeleted=include_deleted,
        fields="nextPageToken,comments(*)" if full else
               "nextPageToken,comments(id,content,createdTime,modifiedTime,"
               "resolved,deleted,author(displayName,emailAddress,me),"
               "replies(id,content,createdTime,action))"), kind="read")
    token = resp.get("nextPageToken") or ""
    items = resp.get("comments", [])
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items), "file_id": file_id}


@mcp.tool(title='List Drive File Labels', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_file_labels(file_id: str, max_results: int = 100,
                             page_token: str = "") -> dict:
    """List labels already applied to a file. No separate Drive Labels scope required."""
    resp = _exec(_svc("drive", "v3").files().listLabels(
        fileId=file_id, maxResults=min(_drive_page_size(max_results), 100),
        pageToken=_check_page_token(page_token) or None), kind="read")
    token = resp.get("nextPageToken") or ""
    labels = resp.get("labels", [])
    return {"items": labels, "next_page_token": token,
            "has_more": bool(token), "result_count": len(labels), "file_id": file_id}


@mcp.tool(title='Restore Drive File from Trash (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_restore(file_id: str) -> dict:
    """STAGE restoration of a trashed file. Requires Drive's canUntrash capability."""
    fields = ("id,name,trashed,version,modifiedTime,parents,"
              "capabilities(canUntrash)")
    meta = _drive_file(file_id, fields)
    if not meta.get("trashed"):
        raise RuntimeError("File is not trashed; nothing to restore.")
    if (meta.get("capabilities") or {}).get("canUntrash") is not True:
        raise RuntimeError("Drive denies canUntrash for this file.")
    snap = _drive_snapshot(meta)

    def revalidate():
        current = _drive_file(file_id, fields)
        if not current.get("trashed") or _drive_snapshot(current) != snap:
            raise RuntimeError("Trashed file changed since staging; stage again.")
        if (current.get("capabilities") or {}).get("canUntrash") is not True:
            raise RuntimeError("Restore capability is no longer granted.")

    def apply():
        return _exec(_svc("drive", "v3").files().update(
            fileId=file_id, body={"trashed": False},
            fields=_DRIVE_FIELDS, supportsAllDrives=True),
            kind="commit", timeout=_WRITE_TIMEOUT)

    return _stage("google_drive_restore", {"file_id": file_id}, apply,
                  ["file trashed", "canUntrash verified", "version pinned"],
                  {"file_id": file_id, "name": meta.get("name"),
                   "trashed": True, "restore": True}, revalidate)


@mcp.tool(title='Create Drive Shortcut (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_shortcut(target_file_id: str, name: str = "",
                          parent_folder_id: str = "") -> dict:
    """STAGE creation of a shortcut pointing to a readable Drive file or folder."""
    target = _drive_file(target_file_id, "id,name,mimeType,trashed,version,modifiedTime,parents")
    _drive_live_file(target)
    _drive_parent(parent_folder_id)
    target_name = name or target.get("name", "")
    if not target_name.strip():
        raise ValueError("Shortcut name must be non-empty.")
    snapshot = _drive_snapshot(target)

    def revalidate():
        latest = _drive_file(
            target_file_id, "id,name,mimeType,trashed,version,modifiedTime,parents")
        _drive_live_file(latest)
        if _drive_snapshot(latest) != snapshot:
            raise RuntimeError("Shortcut target changed since staging; stage again.")
        _drive_parent(parent_folder_id)

    def apply():
        body = {"name": target_name,
                "mimeType": "application/vnd.google-apps.shortcut",
                "shortcutDetails": {"targetId": target_file_id}}
        if parent_folder_id:
            body["parents"] = [parent_folder_id]
        return _drive_commit_once(_svc("drive", "v3").files().create(
            body=body, supportsAllDrives=True,
            fields="id,name,mimeType,parents,shortcutDetails,webViewLink"))

    return _stage("google_drive_shortcut",
                  {"target_file_id": target_file_id, "name": target_name,
                   "parent_folder_id": parent_folder_id}, apply,
                  ["target exists", "destination verified", "shortcut is not a copy"],
                  {"target_id": target_file_id, "name": target_name,
                   "parent_folder_id": parent_folder_id}, revalidate)


@mcp.tool(title='Remove Drive Permission (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_drive_permission_remove(file_id: str, permission_id: str,
                                   removal_acknowledged: bool = False) -> dict:
    """STAGE revocation of a direct, non-owner permission after explicit approval."""
    if not removal_acknowledged:
        raise ValueError("Set removal_acknowledged=True to stage permission removal.")
    file_meta = _drive_file(file_id)
    _drive_live_file(file_meta, "canShare")
    initial = google_drive_permissions(file_id)["permissions"]
    matched = next((p for p in initial if p.get("id") == permission_id), None)
    if not matched:
        raise RuntimeError("Permission is not present on this file.")
    details = matched.get("permissionDetails") or []
    inherited = [detail for detail in details if detail.get("inherited") is True]
    if inherited and not any(detail.get("inherited") is False for detail in details):
        raise RuntimeError("This permission is inherited. Manage access at its source.")
    if matched.get("role") in {"owner", "organizer", "fileOrganizer"}:
        raise RuntimeError("Removing privileged owner/organizer roles is not supported.")
    snap = _drive_snapshot(file_meta)

    def revalidate():
        latest = _drive_file(file_id)
        _drive_live_file(latest, "canShare")
        if _drive_snapshot(latest) != snap:
            raise RuntimeError("File changed since staging; stage again.")
        if google_drive_permissions(file_id)["permissions"] != initial:
            raise RuntimeError("Permissions changed since staging; stage again.")

    def apply():
        _drive_commit_once(_svc("drive", "v3").permissions().delete(
            fileId=file_id, permissionId=permission_id, supportsAllDrives=True))
        return {"file_id": file_id, "permission_id": permission_id, "removed": True,
                "inherited_access_remaining": inherited}

    return _stage("google_drive_permission_remove",
                  {"file_id": file_id, "permission_id": permission_id,
                   "removal_acknowledged": True}, apply,
                  ["file share capability verified", "non-owner role",
                   "explicit removal approval"],
                  {"file_id": file_id, "remove_permission": matched,
                   "inherited_access_remaining": inherited}, revalidate)


@mcp.tool(title='Edit Drive File Metadata (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_metadata_update(file_id: str, description: str = "__unchanged__",
                                 starred: str = "", properties_json: str = "",
                                 app_properties_json: str = "") -> dict:
    """STAGE description, starred flag, public or app-private file properties.

    Explicit description='' clears description; starred='true'/'false'.
    JSON maps use string keys and string/null values (null clears a key).
    """
    patch: dict = {}
    if description != "__unchanged__":
        if len(description) > 10000:
            raise ValueError("Description exceeds 10,000 characters.")
        patch["description"] = description
    if starred:
        if starred.lower() not in {"true", "false"}:
            raise ValueError("starred must be 'true', 'false', or blank.")
        patch["starred"] = starred.lower() == "true"
    for arg, field in ((properties_json, "properties"),
                       (app_properties_json, "appProperties")):
        if arg:
            if len(arg) > 10000:
                raise ValueError(f"{field} JSON exceeds the safety limit.")
            props = json.loads(arg)
            if not isinstance(props, dict):
                raise ValueError(f"{field} must be a JSON object.")
            for key, value in props.items():
                if not key or (value is not None and not isinstance(value, str)):
                    raise ValueError(f"{field} requires non-empty keys and string or null values.")
                try:
                    size = len(key.encode("utf-8")) + len((value or "").encode("utf-8"))
                except UnicodeEncodeError as exc:
                    raise ValueError(f"{field} keys and values must be valid UTF-8.") from exc
                if size > 124:
                    raise ValueError(f"{field} keys and values may use at most 124 UTF-8 bytes together.")
            patch[field] = props
    if not patch:
        raise ValueError("No metadata changes requested.")
    property_fields = [field for field in ("properties", "appProperties") if field in patch]
    fields = ("id,name,trashed,version,modifiedTime,parents,capabilities(canEdit),"
              + ",".join(property_fields)) if property_fields else ""
    meta = _drive_file(file_id, fields)
    _drive_live_file(meta, "canEdit")
    for field in property_fields:
        merged = {**(meta.get(field) or {}), **patch[field]}
        if sum(value is not None for value in merged.values()) > 30:
            raise ValueError(f"{field} may contain at most 30 properties after the update.")
    snap = _drive_snapshot(meta)

    def revalidate():
        latest = _drive_file(file_id)
        _drive_live_file(latest, "canEdit")
        if _drive_snapshot(latest) != snap:
            raise RuntimeError("File changed since staging; stage again.")

    def apply():
        return _exec(_svc("drive", "v3").files().update(
            fileId=file_id, body=patch, supportsAllDrives=True,
            fields="id,name,description,starred,properties,appProperties,"
                   "modifiedTime,version"), kind="commit", timeout=_WRITE_TIMEOUT)

    return _stage("google_drive_metadata_update",
                  {"file_id": file_id, "description": description,
                   "starred": starred, "properties_json": properties_json,
                   "app_properties_json": app_properties_json}, apply,
                  ["file editable", "metadata fields allowlisted", "version pinned"],
                  {"file_id": file_id, "fields_to_change": list(patch),
                   "description_preview": description[:120] if description != "__unchanged__" else "",
                   "property_keys": list(patch.get("properties", {})),
                   "private_property_keys": list(patch.get("appProperties", {}))}, revalidate)


@mcp.tool(title='Comment on Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_comment_create(file_id: str, content: str) -> dict:
    """STAGE an unanchored Drive comment. Google Docs UI displays it in All Comments."""
    if not content.strip() or len(content) > 50000:
        raise ValueError("Comment must be nonempty and no more than 50,000 characters.")
    meta = _drive_file(
        file_id, "id,name,trashed,version,modifiedTime,parents,capabilities(canComment)")
    _drive_live_file(meta, "canComment")
    snap = _drive_snapshot(meta)

    def revalidate():
        current = _drive_file(
            file_id, "id,name,trashed,version,modifiedTime,parents,capabilities(canComment)")
        _drive_live_file(current, "canComment")
        if _drive_snapshot(current) != snap:
            raise RuntimeError("File changed since staging; stage comment again.")

    def apply():
        return _drive_commit_once(_svc("drive", "v3").comments().create(
            fileId=file_id, body={"content": content},
            fields="id,content,createdTime,author(displayName,emailAddress)"))

    return _stage("google_drive_comment_create", {"file_id": file_id, "content": content},
                  apply, ["file comment capability verified", "comment text present"],
                  {"file_id": file_id, "content_preview": content[:300],
                   "content_chars": len(content)}, revalidate)


@mcp.tool(title='Reply to Drive Comment (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_comment_reply(file_id: str, comment_id: str, content: str) -> dict:
    """STAGE an unanchored reply to an existing Drive comment."""
    if not content.strip() or len(content) > 50000:
        raise ValueError("Reply must be nonempty and no more than 50,000 characters.")
    meta = _drive_file(
        file_id, "id,name,trashed,capabilities(canComment)")
    _drive_live_file(meta, "canComment")
    d = _svc("drive", "v3")

    def comment_state():
        return _exec(d.comments().get(
            fileId=file_id, commentId=comment_id,
            fields="id,content,modifiedTime,resolved,deleted"), kind="read")

    existing = comment_state()
    if existing.get("deleted"):
        raise RuntimeError("Cannot reply to a deleted comment.")

    def revalidate():
        _drive_live_file(_drive_file(
            file_id, "id,trashed,capabilities(canComment)"), "canComment")
        current = comment_state()
        if current != existing:
            raise RuntimeError("Comment changed since staging; stage reply again.")

    def apply():
        return _drive_commit_once(d.replies().create(
            fileId=file_id, commentId=comment_id,
            body={"content": content},
            fields="id,content,createdTime,author(displayName,emailAddress)"))

    return _stage("google_drive_comment_reply",
                  {"file_id": file_id, "comment_id": comment_id, "content": content},
                  apply, ["file comment capability verified", "comment exists",
                          "reply text present"],
                  {"file_id": file_id, "comment_id": comment_id,
                   "reply_preview": content[:300], "reply_chars": len(content)}, revalidate)



# ---------------------------------------------------------------- Drive v2.6 binary/revision/label workflows

@mcp.tool(title='Replace Drive Binary Content (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_drive_replace_content(file_id: str, local_path: str,
                                 replace_acknowledged: bool = False,
                                 keep_revision_forever: bool = False) -> dict:
    """STAGE replacing a Drive binary file's bytes while preserving its file ID.

    Produces a new revision. Only regular binary files are supported; native
    Google Docs, Sheets, Slides, folders and shortcuts are rejected. If a
    commit fails ambiguously, inspect the file's revision list before retrying.
    """
    from drive_safety import sha256_file
    if not replace_acknowledged:
        raise ValueError("Set replace_acknowledged=True to stage content replacement.")
    path = Path(local_path).expanduser()
    if not path.is_file():
        raise RuntimeError(f"Local replacement is not a regular file: {local_path}")
    meta_fields = ("id,name,mimeType,size,trashed,version,modifiedTime,parents,"
                   "sha256Checksum,capabilities(canModifyContent)")
    original = _drive_file(file_id, meta_fields)
    _drive_live_file(original, "canModifyContent")
    mime = original.get("mimeType") or ""
    if not mime or mime.startswith("application/vnd.google-apps"):
        raise ValueError("Only existing binary Drive files can be replaced; use Docs/Sheets/Slides tools for native files.")
    digest = sha256_file(path)
    stat = path.stat()
    size, mtime_ns = stat.st_size, stat.st_mtime_ns
    snapshot = _drive_snapshot(original)
    old_digest = original.get("sha256Checksum")

    def revalidate():
        if not path.is_file():
            raise RuntimeError("Local replacement disappeared; stage again.")
        latest_stat = path.stat()
        if latest_stat.st_size != size or latest_stat.st_mtime_ns != mtime_ns:
            raise RuntimeError("Local replacement changed since staging; stage again.")

    def apply():
        with _drive_verified_media(path, size, mtime_ns, digest, mime) as media:
            latest = _drive_file(file_id, meta_fields)
            _drive_live_file(latest, "canModifyContent")
            if (_drive_snapshot(latest) != snapshot
                    or latest.get("sha256Checksum") != old_digest
                    or latest.get("mimeType") != mime):
                raise RuntimeError("Drive file content or metadata changed since staging; stage again.")
            request = _svc("drive", "v3").files().update(
                fileId=file_id, media_body=media, supportsAllDrives=True,
                keepRevisionForever=keep_revision_forever, fields=_DRIVE_FIELDS)
            result = _drive_commit_once(request, file_id, resumable=True)
        _drive_verify_upload_checksum(result, digest, file_id)
        result["replacement_file_id"] = file_id
        return result

    return _stage(
        "google_drive_replace_content",
        {"file_id": file_id, "local_path": str(path),
         "replace_acknowledged": True, "keep_revision_forever": keep_revision_forever},
        apply, ["content replacement explicitly acknowledged",
                "Drive canModifyContent verified", "existing file version pinned",
                f"local file ({size} bytes, sha256:{digest[:16]})"],
        {"file_id": file_id, "name": original.get("name"),
         "local_path": str(path), "old_size": original.get("size"),
         "new_size": size, "previous_sha256": old_digest,
         "new_sha256": digest, "existing_version": original.get("version"),
         "keep_revision_forever": keep_revision_forever,
         "impact": "replaces existing binary content; preserves Drive file ID"},
        revalidate)


@mcp.tool(title='Pin Drive Binary Revision (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_drive_revision_pin(file_id: str, revision_id: str,
                              keep_forever_acknowledged: bool = False) -> dict:
    """STAGE permanent Keep Forever retention of a binary revision.

    Google counts pinned revisions against storage and caps them at 200 per
    file. Setting Keep Forever cannot simply be undone: the pinned revision
    must be deleted to stop keeping it. Requires explicit acknowledgement.
    """
    if not keep_forever_acknowledged:
        raise ValueError("Set keep_forever_acknowledged=True after reviewing retention implications.")
    if not revision_id or not revision_id.strip():
        raise ValueError("revision_id must be non-empty.")
    file_fields = ("id,name,mimeType,trashed,version,modifiedTime,parents,"
                   "capabilities(canReadRevisions,canModifyContent)")
    file_meta = _drive_file(file_id, file_fields)
    _drive_live_file(file_meta, "canReadRevisions")
    _drive_live_file(file_meta, "canModifyContent")
    if (file_meta.get("mimeType") or "").startswith("application/vnd.google-apps"):
        raise ValueError("Keep Forever is supported only for Drive binary revisions.")
    d = _svc("drive", "v3")
    rev_fields = "id,mimeType,keepForever,modifiedTime,size,md5Checksum"

    def revision_state():
        return _exec(d.revisions().get(
            fileId=file_id, revisionId=revision_id, fields=rev_fields), kind="read")

    revision = revision_state()
    if revision.get("keepForever") is True:
        raise ValueError("This revision is already marked Keep Forever.")
    file_snapshot = _drive_snapshot(file_meta)

    def revalidate():
        current_file = _drive_file(file_id, file_fields)
        _drive_live_file(current_file, "canReadRevisions")
        _drive_live_file(current_file, "canModifyContent")
        if _drive_snapshot(current_file) != file_snapshot:
            raise RuntimeError("File changed since staging; stage pin again.")
        if revision_state() != revision:
            raise RuntimeError("Revision changed since staging; stage pin again.")

    def apply():
        return _drive_commit_once(d.revisions().update(
            fileId=file_id, revisionId=revision_id,
            body={"keepForever": True},
            fields="id,keepForever,modifiedTime,size"))

    return _stage(
        "google_drive_revision_pin",
        {"file_id": file_id, "revision_id": revision_id,
         "keep_forever_acknowledged": True},
        apply, ["binary revision exists", "file version checked",
                "irreversible retention explicitly acknowledged"],
        {"file_id": file_id, "name": file_meta.get("name"),
         "revision_id": revision_id, "revision": revision,
         "impact": "marks revision Keep Forever; counts against storage and 200-pinned-revision limit"},
        revalidate)


@mcp.tool(title='Download Drive Binary Revision', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_revision_download(file_id: str, revision_id: str) -> dict:
    """Download a pinned historical binary revision into a new local file.

    Google limits revision media downloads to Keep Forever blob revisions.
    Google-native Docs, Sheets and Slides revisions are deliberately excluded:
    revisions.get alt=media cannot retrieve their historical editor content.
    """
    from drive_safety import safe_drive_download_name, sha256_file
    if not revision_id or not revision_id.strip():
        raise ValueError("revision_id must be non-empty.")
    file_meta = _drive_file(
        file_id, "id,name,mimeType,trashed,capabilities(canDownload,canReadRevisions)")
    _drive_live_file(file_meta, "canDownload")
    _drive_live_file(file_meta, "canReadRevisions")
    mime = file_meta.get("mimeType") or ""
    if not mime or mime.startswith("application/vnd.google-apps"):
        raise ValueError("Historical downloads via revisions.get require binary files, not Google-native editor files.")
    d = _svc("drive", "v3")
    revision = _exec(d.revisions().get(
        fileId=file_id, revisionId=revision_id,
        fields="id,mimeType,modifiedTime,size,keepForever,md5Checksum,originalFilename"),
        kind="read")
    if revision.get("keepForever") is not True:
        raise RuntimeError("Historical binary revision must be marked Keep Forever first; use google_drive_revision_pin (staged) or the Drive UI.")
    original_name = revision.get("originalFilename") or file_meta.get("name") or file_id
    safe = safe_drive_download_name(original_name, f"{file_id}-rev-{revision_id}")
    DOWNLOAD_DIR.mkdir(parents=True, exist_ok=True)
    out = DOWNLOAD_DIR / safe
    temp = out.with_name(f"{out.name}.part.{secrets.token_hex(6)}")
    expected_md5 = revision.get("md5Checksum") or ""
    try:
        with io.FileIO(str(temp), "wb") as stream:
            downloader = MediaIoBaseDownload(
                stream, d.revisions().get_media(fileId=file_id, revisionId=revision_id),
                chunksize=8 * 1024 * 1024)
            done = False
            while not done:
                _, done = downloader.next_chunk(num_retries=3)
        if expected_md5:
            digest = hashlib.md5(usedforsecurity=False)
            with temp.open("rb") as stream:
                for part in iter(lambda: stream.read(1024 * 1024), b""):
                    digest.update(part)
            if digest.hexdigest().lower() != expected_md5.lower():
                raise RuntimeError("Downloaded revision does not match the revision MD5 checksum.")
    except BaseException:
        temp.unlink(missing_ok=True)
        raise
    out = _drive_publish_download(temp, out)
    return {"file_id": file_id, "revision_id": revision_id, "path": str(out),
            "name": original_name, "mimeType": revision.get("mimeType") or mime,
            "size": out.stat().st_size, "keepForever": True,
            "md5_verified": True if expected_md5 else None}


def _drive_label_snapshot(file_id: str, label_id: str) -> dict:
    """Read one label assignment and editing capability in a single Drive GET."""
    return _exec(_svc("drive", "v3").files().get(
        fileId=file_id, supportsAllDrives=True, includeLabels=label_id,
        fields="id,name,trashed,version,modifiedTime,parents,"
               "capabilities(canModifyLabels),labelInfo(labels(*))"), kind="read")


def _drive_label_field_modifications(serialized: str) -> list:
    """Validate the Drive v3 FieldModification wire schema, not arbitrary JSON."""
    import re
    if not serialized:
        return []
    if len(serialized.encode("utf-8")) > 16000:
        raise ValueError("field_modifications_json exceeds 16 KB.")
    try:
        items = json.loads(serialized)
    except (TypeError, ValueError) as exc:
        raise ValueError("field_modifications_json must be a JSON array.") from exc
    if not isinstance(items, list) or not 1 <= len(items) <= 30:
        raise ValueError("field_modifications_json must contain 1..30 field operations.")
    accepted = {"setDateValues", "setTextValues", "setSelectionValues",
                "setIntegerValues", "setUserValues", "unsetValues"}
    result = []
    field_ids = set()
    for item in items:
        if not isinstance(item, dict) or not set(item).issubset({"fieldId", *accepted}):
            raise ValueError("Each field modification must contain only supported Drive keys.")
        field_id = item.get("fieldId")
        if (not isinstance(field_id, str) or not field_id.strip()
                or len(field_id) > 160 or field_id in field_ids):
            raise ValueError("Each fieldId must be a unique nonempty identifier.")
        field_ids.add(field_id)
        operations = [key for key in accepted if key in item]
        if len(operations) != 1:
            raise ValueError("Each field modification must perform exactly one operation.")
        key = operations[0]
        value = item[key]
        if key == "unsetValues":
            if value is not True:
                raise ValueError("unsetValues must be true.")
        else:
            if (not isinstance(value, list) or not 1 <= len(value) <= 20
                    or any(not isinstance(v, str) or not v or len(v) > 500
                           for v in value)):
                raise ValueError(f"{key} must be a nonempty list of short strings.")
            if key == "setIntegerValues" and any(
                    not re.fullmatch(r"-?(?:0|[1-9]\d*)", v) or
                    not -(2**63) <= int(v) < 2**63 for v in value):
                raise ValueError("Integer label values must be signed 64-bit decimal strings.")
            if key == "setDateValues":
                from datetime import date
                for v in value:
                    if not re.fullmatch(r"\d{4}-\d{2}-\d{2}", v):
                        raise ValueError("Date labels must use YYYY-MM-DD.")
                    try:
                        date.fromisoformat(v)
                    except ValueError as exc:
                        raise ValueError("Invalid calendar date in label.") from exc
        result.append({"fieldId": field_id, key: value})
    return result


@mcp.tool(title='Modify Drive File Label (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_drive_label_modify(file_id: str, label_id: str,
                              remove_label: bool = False,
                              field_modifications_json: str = "") -> dict:
    """STAGE applying/removing a Drive label or changing its typed field values.

    Examples: empty field modifications applies a fieldless label;
    [{"fieldId":"FIELD","setTextValues":["value"]}] sets text;
    [{"fieldId":"FIELD","unsetValues":true}] clears one field.
    remove_label=True removes the entire label including field values.
    """
    if not isinstance(label_id, str) or not label_id.strip() or len(label_id) > 160:
        raise ValueError("label_id must be a nonempty Drive label ID.")
    modifications = _drive_label_field_modifications(field_modifications_json)
    if remove_label and modifications:
        raise ValueError("Cannot remove a label and modify its fields simultaneously.")
    label_modification = {"labelId": label_id}
    if remove_label:
        label_modification["removeLabel"] = True
    if modifications:
        label_modification["fieldModifications"] = modifications
    original = _drive_label_snapshot(file_id, label_id)
    _drive_live_file(original, "canModifyLabels")
    snapshot = _drive_snapshot(original)
    labels_before = (original.get("labelInfo") or {}).get("labels") or []

    def revalidate():
        latest = _drive_label_snapshot(file_id, label_id)
        _drive_live_file(latest, "canModifyLabels")
        if (_drive_snapshot(latest) != snapshot or
                ((latest.get("labelInfo") or {}).get("labels") or []) != labels_before):
            raise RuntimeError("File or selected Drive label changed since staging; stage again.")

    def apply():
        result = _drive_commit_once(_svc("drive", "v3").files().modifyLabels(
            fileId=file_id, body={"labelModifications": [label_modification]}))
        return {"file_id": file_id, "label_id": label_id,
                "modifiedLabels": result.get("modifiedLabels", []),
                "removed": remove_label}

    return _stage(
        "google_drive_label_modify",
        {"file_id": file_id, "label_id": label_id, "remove_label": remove_label,
         "field_modifications_json": field_modifications_json},
        apply, ["Drive canModifyLabels verified",
                "current label assignment pinned",
                "typed field modifications validated"],
        {"file_id": file_id, "name": original.get("name"), "label_id": label_id,
         "remove_label": remove_label, "fields": modifications,
         "label_currently_applied": bool(labels_before),
         "impact": "remove all label fields" if remove_label else "apply or update file label"},
        revalidate)


# ---------------------------------------------------------------- Docs

def _doc_text(document: dict) -> str:
    out = []
    tabs = document.get("tabs") or [{"documentTab": {"body": document.get("body", {})}}]
    for tab in tabs:
        body = (tab.get("documentTab") or {}).get("body", {})
        for el in body.get("content", []):
            if "paragraph" in el:
                for run in el["paragraph"].get("elements", []):
                    tr = run.get("textRun")
                    if tr:
                        out.append(tr.get("content", ""))
            elif "table" in el:
                for row in el["table"].get("tableRows", []):
                    cells = []
                    for cell in row.get("tableCells", []):
                        txt = ""
                        for cel in cell.get("content", []):
                            for run in cel.get("paragraph", {}).get("elements", []):
                                tr = run.get("textRun")
                                if tr:
                                    txt += tr.get("content", "")
                    cells.append(txt.strip())
                out.append(" | ".join(cells) + "\n")
            elif "tableOfContents" in el:
                for cel in el["tableOfContents"].get("content", []):
                    for run in cel.get("paragraph", {}).get("elements", []):
                        tr = run.get("textRun")
                        if tr:
                            out.append(tr.get("content", ""))
    return "".join(out)


@mcp.tool(title='Read Doc', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_docs_read(document_id: str, max_chars: int = 30000, full: bool = False) -> dict:
    """Read a Google Doc: title, revisionId, and the extracted text (all tabs, paragraphs,
    tables, TOC). Text is budgeted at max_chars with truncation flags; full=True also
    returns the raw fetched body. (The raw document JSON is enormous; this returns the
    readable content plus identifiers.)"""
    d = _svc("docs", "v1")
    # NOTE: with includeTabsContent=true the API rejects `body` in fields.
    fields = None if full else "title,revisionId,tabs(documentTab(body(content)))"
    doc = _exec(d.documents().get(documentId=document_id, includeTabsContent=True,
                                  fields=fields), kind="read")
    text = _doc_text(doc)
    cut = len(text) > max_chars
    out: dict = {
        "document_id": document_id,
        "title": doc.get("title"),
        "revisionId": doc.get("revisionId"),
        "text": text[:max_chars],
        "text_truncated": cut,
        "text_chars": len(text),
    }
    if full:
        out["raw"] = doc
    return out


@mcp.tool(title='Create Doc (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_docs_create(title: str, body: str = "") -> dict:
    """STAGED write: create a new Google Doc, optionally seeded with body text.
    Returns a preview + operation_id; apply with google_write_commit."""
    d = _svc("docs", "v1")

    def apply():
        doc = d.documents().create(body={"title": title}).execute()
        doc_id = doc.get("documentId")
        if body:
            d.documents().batchUpdate(
                documentId=doc_id,
                body={"requests": [{"insertText": {"location": {"index": 1}, "text": body}}]},
            ).execute()
        doc["url"] = f"https://docs.google.com/document/d/{doc_id}/edit"
        return doc

    return _stage("google_docs_create", {"title": title, "body_length": len(body)},
                  apply, ["title non-empty"], {"title": title, "body_chars": len(body)}, None)


@mcp.tool(title='Append to Doc (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_docs_append(document_id: str, text: str) -> dict:
    """STAGED write: append text to the end of an existing Google Doc.
    Returns a preview (current length vs text to add) + operation_id; apply with google_write_commit.
    Refuses to commit if the doc disappeared or changed since staging."""
    try:
        doc = _svc("docs", "v1").documents().get(
            documentId=document_id, fields="title,revisionId,body/content").execute()
    except Exception as exc:
        raise RuntimeError(f"Document {document_id} not accessible: {exc}") from exc
    content = doc.get("body", {}).get("content", [])
    end_index = content[-1].get("endIndex", 1) if content else 1
    doc_title = doc.get("title", document_id)
    base_revision = doc.get("revisionId")

    def apply():
        d = _svc("docs", "v1")
        # v2.5: reuse the staged end_index; revalidate() already proved the
        # revision is unchanged, and writeControl pins it server-side.
        resp = _exec(d.documents().batchUpdate(
            documentId=document_id,
            body={"requests": [{"insertText": {"location": {"index": end_index - 1}, "text": text}}],
                  "writeControl": {"requiredRevisionId": base_revision}},
        ), kind="commit", timeout=_WRITE_TIMEOUT)
        replies = resp.get("replies", [{}])
        return {"document_id": document_id, "inserted_at": replies[0].get("insertText", {}).get("endIndex"),
                "replies": replies}

    def revalidate():
        cur = _svc("docs", "v1").documents().get(documentId=document_id, fields="revisionId").execute()
        if cur.get("revisionId") != base_revision:
            raise RuntimeError("Document changed since staging; refusing to append at stale offset. Re-stage.")

    return _stage("google_docs_append", {"document_id": document_id, "text_length": len(text)},
                  apply, ["document exists and is accessible"],
                  {"document_id": document_id, "title": doc_title,
                   "current_end_index": end_index, "revision": (base_revision or "")[:8],
                   "text_preview": text[:500], "text_to_append_chars": len(text)}, revalidate)


# ---------------------------------------------------------------- Forms

@mcp.tool(title='List Forms', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_forms_list(max_results: int = 20, page_token: str = "", full: bool = False) -> dict:
    """List Google Forms in Drive. Returns an envelope {items, next_page_token, has_more,
    result_count} of file entries (id, name, mimeType, createdTime, modifiedTime, size,
    webViewLink, ...). full=True adds owners, sharing, and capabilities. Feed
    next_page_token back as page_token."""
    d = _svc("drive", "v3")
    fields = ("files(id,name,mimeType,createdTime,modifiedTime,size,webViewLink),nextPageToken"
              if not full else
              "files(id,name,mimeType,createdTime,modifiedTime,size,webViewLink,owners,"
              "parents,shared,starred,capabilities,thumbnailLink),nextPageToken")
    resp = _exec(d.files().list(
        q="mimeType='application/vnd.google-apps.form'",
        pageSize=min(max_results, 500),
        fields=fields,
        orderBy="modifiedTime desc",
        pageToken=_check_page_token(page_token) or None,
    ), kind="read")
    items = resp.get("files", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Get Form', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_forms_get(form_id: str, full: bool = False) -> dict:
    """Get a form's resource: info (title, description), settings
    (emailCollectionType, quiz settings), revisionId, responderUri, and every item —
    question type, required flag, validation rules, choice options, date/time
    config, scale limits, file-upload constraints, section/page structure.
    Default trims item media blobs; full=True returns the raw resource."""
    f = _svc("forms", "v1")
    form = _exec(f.forms().get(formId=form_id), kind="read")
    if full:
        return form
    items = []
    for it in form.get("items", []):
        items.append({"itemId": it.get("itemId"), "title": it.get("title"),
                      "description": (it.get("description") or "")[:500],
                      "questionItem": it.get("questionItem"),
                      "questionGroupItem": it.get("questionGroupItem"),
                      "pageBreakItem": it.get("pageBreakItem"),
                      "textItem": it.get("textItem")})
    return {"formId": form.get("formId"),
            "info": {"title": (form.get("info") or {}).get("title"),
                     "description": ((form.get("info") or {}).get("description") or "")[:1000]},
            "settings": form.get("settings"),
            "revisionId": form.get("revisionId"),
            "responderUri": form.get("responderUri"),
            "linkedSheetId": form.get("linkedSheetId"),
            "publishSettings": form.get("publishSettings"),
            "items": items}


@mcp.tool(title='Read Form Responses', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_forms_responses(form_id: str, max_results: int = 50, page_token: str = "",
                         filter_: str = "") -> dict:
    """Read submitted responses of a Google Form. Returns an envelope {items,
    next_page_token, has_more, result_count}: each response with responseId, createTime,
    lastSubmittedTime, respondentEmail, totalScore, and full answers (text and file
    uploads) keyed by question id. filter_ is an API timestamp filter
    (e.g. 'timestamp > 2026-01-01T00:00:00Z'). Feed next_page_token back as page_token."""
    f = _svc("forms", "v1")
    params: dict = {"formId": form_id, "pageSize": min(max_results, 5000)}
    if page_token:
        params["pageToken"] = page_token
    if filter_:
        params["filter"] = filter_
    resp = _exec(f.forms().responses().list(**params), kind="read")
    items = resp.get("responses", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


# ---------------------------------------------------------------- Gmail (read)

class _HTMLStripper(HTMLParser):
    def __init__(self):
        super().__init__()
        self.parts: list = []

    def handle_data(self, data):
        if data.strip():
            self.parts.append(data.strip())

    def text(self) -> str:
        return "\n".join(self.parts)


def _strip_html(html: str) -> str:
    try:
        s = _HTMLStripper()
        s.feed(html)
        return s.text()
    except Exception:
        return html


def _gmail_body(payload: dict) -> str:
    if payload.get("mimeType") == "text/plain" and payload.get("body", {}).get("data"):
        return base64.urlsafe_b64decode(payload["body"]["data"]).decode("utf-8", "replace")
    if payload.get("mimeType") == "text/html" and payload.get("body", {}).get("data"):
        html = base64.urlsafe_b64decode(payload["body"]["data"]).decode("utf-8", "replace")
        return _strip_html(html)
    parts = payload.get("parts", [])
    if parts:
        plain, fallback = "", ""
        for part in parts:
            txt = _gmail_body(part)
            if not txt:
                continue
            if part.get("mimeType") == "text/plain":
                if len(txt) > len(plain):
                    plain = txt
            elif not fallback:
                fallback = txt
        return plain or fallback
    return ""


def _gmail_attachments(payload: dict) -> list:
    out = []
    if payload.get("body", {}).get("attachmentId"):
        out.append({
            "filename": payload.get("filename"),
            "mimeType": payload.get("mimeType"),
            "attachmentId": payload["body"]["attachmentId"],
            "size": payload.get("body", {}).get("size"),
        })
    for part in payload.get("parts", []):
        out.extend(_gmail_attachments(part))
    return out


@mcp.tool(title='Search Gmail', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_search(query: str = "", max_results: int = 10, page_token: str = "",
                        full: bool = False) -> dict:
    """Search Gmail (read-only). query = Gmail search syntax, e.g. 'is:unread' or 'from:x newer_than:1d'.
    Returns an envelope {items, next_page_token, has_more, result_count,
    result_size_estimate}; each item has id, threadId, headers, labelIds, snippet, internalDate.
    full=True adds routing headers + sizeEstimate. Feed next_page_token back as page_token."""
    g = _svc("gmail", "v1")
    resp = _exec(g.users().messages().list(
        userId="me", q=query or None, maxResults=min(max_results, 500),
        pageToken=_check_page_token(page_token) or None), kind="read")
    ids = [m["id"] for m in resp.get("messages", [])]
    headers = (["From", "Subject", "Date"] if not full else
               ["From", "To", "Cc", "Subject", "Date", "Reply-To",
                "Message-ID", "In-Reply-To", "References", "List-Unsubscribe"])
    chunks = [ids[i:i + _MAX_GMAIL_FANOUT]
              for i in range(0, len(ids), _MAX_GMAIL_FANOUT)]

    def _fetch_chunk(chunk: list) -> dict:
        """One batch of metadata GETs; per-chunk results (thread-confined)."""
        local: dict = {}

        def _cb(request_id, response, exception):
            local[request_id] = (response, exception)

        batch = g.new_batch_http_request(callback=_cb)
        for mid in chunk:
            batch.add(g.users().messages().get(
                userId="me", id=mid, format="metadata", metadataHeaders=headers,
                fields="id,threadId,labelIds,snippet,internalDate" + (",sizeEstimate" if full else "") + ",payload/headers"),
                request_id=mid)
        _exec(batch, kind="read", timeout=_READ_TIMEOUT)
        return local

    got: dict = {}
    if len(chunks) > 1:
        # v2.5: chunks in parallel; order restored below from ids.
        with ThreadPoolExecutor(max_workers=min(len(chunks), 5)) as pool:
            for chunk, local in zip(chunks, pool.map(_fetch_chunk, chunks)):
                got.update(local)
    elif chunks:
        got = _fetch_chunk(chunks[0])
    out = []
    for mid in ids:
        response, exception = got.get(mid, (None, None))
        if exception is not None or response is None:
            continue
        full_msg = response
        hdrs = {h["name"]: h["value"] for h in full_msg.get("payload", {}).get("headers", [])}
        item = {"id": mid, "threadId": full_msg.get("threadId"),
                "headers": hdrs, "labelIds": full_msg.get("labelIds"),
                "snippet": full_msg.get("snippet"), "internalDate": full_msg.get("internalDate")}
        if full:
            item["sizeEstimate"] = full_msg.get("sizeEstimate")
        out.append(item)
    token = resp.get("nextPageToken") or ""
    return {"items": out, "next_page_token": token, "has_more": bool(token),
            "result_count": len(out),
            "result_size_estimate": resp.get("resultSizeEstimate")}


@mcp.tool(title='Get Gmail Message', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_get(message_id: str, max_body_chars: int = 8000, start_char: int = 0,
                     full: bool = False) -> dict:
    """Read one Gmail message: ALL headers, labels, snippet, internalDate, sizeEstimate,
    plain-text body (HTML stripped to text), and the attachment list (id, filename,
    mimeType, size). Body is budgeted at max_body_chars with body_truncated/body_chars
    flags; re-call with start_char advanced to page long bodies. full=True removes
    the budget."""
    g = _svc("gmail", "v1")
    full_msg = _exec(g.users().messages().get(userId="me", id=message_id, format="full"), kind="read")
    headers = {h["name"]: h["value"] for h in full_msg.get("payload", {}).get("headers", [])}
    raw_body = _gmail_body(full_msg.get("payload", {}))
    start = max(0, start_char)
    cap = None if full else max_body_chars
    window = raw_body[start:] if cap is None else raw_body[start:start + cap]
    cut = (start + len(window)) < len(raw_body)
    return {
        "id": message_id,
        "threadId": full_msg.get("threadId"),
        "headers": headers,
        "labelIds": full_msg.get("labelIds"),
        "snippet": full_msg.get("snippet"),
        "internalDate": full_msg.get("internalDate"),
        "sizeEstimate": full_msg.get("sizeEstimate"),
        "attachments": _gmail_attachments(full_msg.get("payload", {})),
        "body": window,
        "body_start": start,
        "next_start_char": (start + len(window)) if cut else None,
        "body_truncated": cut,
        "body_chars": len(raw_body),
    }


# ---------------------------------------------------------------- Calendar

@mcp.tool(title='List Calendar Events', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_list(start: str = "", end: str = "", max_results: int = 25,
                         page_token: str = "", q: str = "", time_zone: str = "",
                         calendar_id: str = "primary", full: bool = False) -> dict:
    """List calendar events. start/end = ISO 8601 (e.g. '2026-08-11T00:00:00Z'); empty start = now, empty end = +7 days.
    q = free-text search, time_zone overrides, max_results default 25.
    calendar_id defaults to 'primary'; use google_calendar_list_calendars to discover others.
    Returns an envelope {items, next_page_token, has_more, result_count} of event
    resources. Default mask keeps scheduling fields with descriptions cut at 2KB;
    full=True returns complete events. Feed next_page_token back as page_token."""
    c = _svc("calendar", "v3")
    if not start:
        start = datetime.now(timezone.utc).isoformat()
    if not end:
        end = (datetime.now(timezone.utc) + timedelta(days=7)).isoformat()
    params: dict = {"calendarId": calendar_id or "primary", "timeMin": start, "timeMax": end,
                    "singleEvents": True, "orderBy": "startTime",
                    "maxResults": min(max_results, 2500),
                    "fields": ("items,nextPageToken" if full else
                               "items(id,summary,description,location,start,end,status,"
                               "visibility,organizer,attendees,recurrence,"
                               "recurringEventId,hangoutLink,htmlLink),nextPageToken")}
    if page_token:
        params["pageToken"] = page_token
    if q:
        params["q"] = q
    if time_zone:
        params["timeZone"] = time_zone
    resp = _exec(c.events().list(**params), kind="read")
    items = resp.get("items", [])
    if not full:
        for ev in items:
            if isinstance(ev.get("description"), str) and len(ev["description"]) > 2000:
                ev["description"] = ev["description"][:2000] + "…[truncated]"
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Get Calendar Event', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_get(event_id: str, calendar_id: str = "primary") -> dict:
    """Get one calendar event by ID. Returns the FULL event resource
    (attendees, organizer, status, description, reminders, attachments, conference data...)."""
    c = _svc("calendar", "v3")
    return _exec(c.events().get(calendarId=calendar_id or "primary", eventId=event_id), kind="read")


@mcp.tool(title='Create Calendar Event (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_calendar_create(summary: str, start: str, end: str, description: str = "",
                           location: str = "", attendees: str = "",
                           calendar_id: str = "primary") -> dict:
    """STAGED write: create a calendar event. start/end = ISO 8601 WITH timezone
    (e.g. '2026-08-11T09:00:00+08:00'). attendees = comma-separated emails.
    calendar_id defaults to 'primary'. Returns a preview + operation_id; apply with google_write_commit."""
    try:
        start_dt = datetime.fromisoformat(start)
        end_dt = datetime.fromisoformat(end)
    except ValueError:
        raise RuntimeError(f"start/end must be ISO 8601 with timezone (got {start!r} / {end!r}).")
    if start_dt.tzinfo is None or end_dt.tzinfo is None:
        raise RuntimeError("start/end must include a timezone offset.")
    if end_dt <= start_dt:
        raise RuntimeError("end must be after start.")
    attendee_list = [a.strip() for a in attendees.split(",") if a.strip()]
    ical_uid = f"{secrets.token_hex(8)}@mcps"

    def apply():
        c = _svc("calendar", "v3")
        body = {"summary": summary, "start": {"dateTime": start}, "end": {"dateTime": end},
                "iCalUID": ical_uid}
        if description:
            body["description"] = description
        if location:
            body["location"] = location
        if attendee_list:
            body["attendees"] = [{"email": a} for a in attendee_list]
        return c.events().insert(calendarId=calendar_id or "primary", body=body).execute()

    return _stage("google_calendar_create",
                  {"summary": summary, "start": start, "end": end, "attendees": attendees,
                   "calendar_id": calendar_id},
                  apply,
                  ["start/end valid ISO8601 with tz", "end after start"],
                  {"summary": summary, "start": start, "end": end,
                   "description": description[:500], "location": location,
                   "attendees": attendee_list, "calendar_id": calendar_id or "primary"}, None)


@mcp.tool(title='Delete Calendar Event (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_calendar_delete(event_id: str, calendar_id: str = "primary") -> dict:
    """STAGED write: delete a calendar event by ID. calendar_id defaults to 'primary'.
    Returns a preview (the event being
    deleted) + operation_id; apply with google_write_commit. Refuses to stage if the
    event does not exist, and refuses to commit if it was deleted meanwhile."""
    cid = calendar_id or "primary"
    try:
        ev = _svc("calendar", "v3").events().get(calendarId=cid, eventId=event_id).execute()
    except Exception as exc:
        raise RuntimeError(f"Event {event_id} not found or not accessible: {exc}") from exc
    base_etag, base_updated = ev.get("etag"), ev.get("updated")
    start = ev.get("start", {})

    def apply():
        _svc("calendar", "v3").events().delete(calendarId=cid, eventId=event_id).execute()
        return {"deleted": event_id}

    def revalidate():
        cur = _svc("calendar", "v3").events().get(
            calendarId=cid, eventId=event_id, fields="etag,updated").execute()
        if cur.get("etag") != base_etag or cur.get("updated") != base_updated:
            raise RuntimeError("Event changed since staging; refusing to delete. Re-stage.")

    return _stage("google_calendar_delete", {"event_id": event_id, "calendar_id": cid},
                  apply, ["event exists"],
                  {"event_id": event_id, "calendar_id": cid, "summary": ev.get("summary"),
                   "start": start.get("dateTime") or start.get("date"),
                   "end": (ev.get("end") or {}).get("dateTime"),
                   "attendees": [a.get("emailAddress", a.get("email", "")) for a in ev.get("attendees", [])],
                   "status": ev.get("status")}, revalidate)


# ---------------------------------------------------------------- People

@mcp.tool(title='List Contacts', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_people_contacts(max_results: int = 50, page_token: str = "",
                         full: bool = False) -> dict:
    """List the user's Google contacts. Returns an envelope {items, next_page_token,
    has_more, result_count, total_items} of person resources. Default fields cover names,
    emails, phones, and organizations; full=True restores addresses, birthdays,
    memberships, urls, biographies, user-defined fields, and metadata. Feed
    next_page_token back as page_token."""
    p = _svc("people", "v1")
    fields = ("names,emailAddresses,phoneNumbers,organizations,birthdays,memberships" if not full else
              "names,emailAddresses,phoneNumbers,organizations,addresses,"
              "birthdays,memberships,urls,userDefined,biographies,metadata")
    resp = _exec(p.people().connections().list(
        resourceName="people/me",
        pageSize=min(max_results, 1000),
        personFields=fields,
        pageToken=_check_page_token(page_token) or None,
    ), kind="read")
    items = resp.get("connections", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items), "total_items": resp.get("totalItems")}


# ---------------------------------------------------------------- Slides

def _shape_runs_text(shape: dict) -> str:
    return " ".join(
        te.get("textRun", {}).get("content", "").strip()
        for te in shape.get("text", {}).get("textElements", [])
        if te.get("textRun", {}).get("content", "").strip()
    )


def _slide_text(page_element: dict) -> str:
    if "shape" in page_element:
        return _shape_runs_text(page_element["shape"])
    if "table" in page_element:
        cells = []
        for row in page_element["table"].get("tableRows", []):
            for cell in row.get("tableCells", []):
                # v2.5: cell text lives under text/TextContent, not content.
                for te in cell.get("text", {}).get("textElements", []):
                    tr = te.get("textRun")
                    if tr and tr.get("content", "").strip():
                        cells.append(tr["content"].strip())
        return " | ".join(cells)
    if "wordArt" in page_element:
        return page_element["wordArt"].get("renderedText", "")
    if "group" in page_element:
        return " ".join(filter(None, (_slide_text(c) for c in
                                      page_element["group"].get("children", []))))
    return ""


@mcp.tool(title='Get Presentation', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_slides_get(presentation_id: str, full: bool = False, max_text_chars: int = 20000) -> dict:
    """Read a Google Slides presentation: title, revision, slide count, and per-slide detail —
    layout, extracted text (shapes, tables, word art, groups), speaker notes, and element
    inventory (objectId + type + size). Text is budgeted with truncation flags;
    full=True returns the raw fetched slides as well."""
    s = _svc("slides", "v1")
    # NOTE (v2.5): a bounded pageElements mask was probed live and reverted:
    # the API rejects selection of group.children and placeholder, so any mask
    # either 400s or silently drops group text. Full fetch stays; the table-text
    # fix above works with it. Revisit if the API gains proper sub-selection.
    fields = None if full else (
        "title,presentationId,revisionId,locale,pageSize,"
        "slides(objectId,slideProperties(layoutObjectId,notesPage(pageElements)),pageElements)")
    pres = _exec(s.presentations().get(presentationId=presentation_id, fields=fields), kind="read")
    slides = []
    total = 0
    for sl in pres.get("slides", []):
        elements = []
        texts = []
        for el in sl.get("pageElements", []):
            kind = "shape" if "shape" in el else next(iter(k for k in
                   ("image", "line", "video", "table", "group", "wordArt", "sheetsChart", "placeholder")
                   if k in el), "unknown")
            entry: dict = {"objectId": el.get("objectId"), "type": kind}
            if isinstance(el.get("size"), dict):
                entry["size"] = el["size"]
            if isinstance(el.get("title"), str):
                entry["title"] = el["title"]
            if isinstance(el.get("description"), str):
                entry["description"] = el["description"][:300]
            elements.append(entry)
            txt = _slide_text(el)
            if txt:
                texts.append(txt)
        notes = []
        for el in sl.get("slideProperties", {}).get("notesPage", {}).get("pageElements", []):
            txt = _slide_text(el)
            if txt:
                notes.append(txt)
        text = " ".join(texts)
        total += len(text)
        slides.append({
            "id": sl.get("objectId"),
            "layout": sl.get("slideProperties", {}).get("layoutObjectId"),
            "text": text[:max_text_chars],
            "text_truncated": len(text) > max_text_chars,
            "notes": " ".join(notes),
            "elements": elements,
        })
    out: dict = {"presentation_id": presentation_id, "title": pres.get("title"),
                 "revision_id": pres.get("revisionId"), "slide_count": len(slides),
                 "slides": slides, "text_chars": total}
    if full:
        out["raw_slides"] = pres.get("slides", [])
    return out


@mcp.tool(title='Create Slides (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_slides_create(title: str) -> dict:
    """STAGED write: create a new Google Slides presentation with the given title.
    Returns a preview + operation_id; apply with google_write_commit."""
    s = _svc("slides", "v1")

    def apply():
        pres = s.presentations().create(body={"title": title}).execute()
        pid = pres.get("presentationId")
        pres["url"] = f"https://docs.google.com/presentation/d/{pid}/edit"
        return pres

    return _stage("google_slides_create", {"title": title},
                  apply,
                  ["title non-empty"],
                  {"title": title}, None)


# ---------------------------------------------------------------- Tasks

@mcp.tool(title='List Task Lists', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_tasks_lists(page_token: str = "") -> dict:
    """List the user's task lists. Returns an envelope {items, next_page_token, has_more,
    result_count} of full task list resources (id, title, updated, ...). Feed
    next_page_token back as page_token."""
    t = _svc("tasks", "v1")
    resp = _exec(t.tasklists().list(maxResults=100, pageToken=_check_page_token(page_token) or None), kind="read")
    items = resp.get("items", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='List Tasks', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_tasks_list(tasklist_id: str, max_results: int = 50, page_token: str = "",
                      show_completed: bool | None = None, show_deleted: bool | None = None,
                      show_hidden: bool | None = None, due_min: str = "", due_max: str = "") -> dict:
    """List tasks in a task list. tasklist_id = '@default' for the default list.
    Returns an envelope {items, next_page_token, has_more, result_count} of full task
    resources (id, title, status, due, notes, completed, deleted, hidden, position,
    updated, links, ...). Filter flags default to API behavior when unset. Feed
    next_page_token back as page_token."""
    t = _svc("tasks", "v1")
    params: dict = {"tasklist": tasklist_id, "maxResults": min(max_results, 100)}
    if page_token:
        params["pageToken"] = page_token
    if show_completed is not None:
        params["showCompleted"] = show_completed
    if show_deleted is not None:
        params["showDeleted"] = show_deleted
    if show_hidden is not None:
        params["showHidden"] = show_hidden
    if due_min:
        params["dueMin"] = due_min
    if due_max:
        params["dueMax"] = due_max
    resp = _exec(t.tasks().list(**params), kind="read")
    items = resp.get("items", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Create Task (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_tasks_create(tasklist_id: str, title: str, notes: str = "", due: str = "") -> dict:
    """STAGED write: create a task (title, optional notes, optional due). tasklist_id = '@default'
    for the default list. due = ISO 8601 (e.g. '2026-08-20T00:00:00.000Z'). Returns a preview +
    operation_id; apply with google_write_commit."""
    t = _svc("tasks", "v1")

    def apply():
        body = {"title": title}
        if notes:
            body["notes"] = notes
        if due:
            body["due"] = due
        return t.tasks().insert(tasklist=tasklist_id, body=body).execute()

    return _stage("google_tasks_create", {"tasklist_id": tasklist_id, "title": title,
                                          "notes": notes, "due": due},
                  apply,
                  ["title non-empty"],
                  {"tasklist_id": tasklist_id, "title": title, "notes": notes, "due": due}, None)


@mcp.tool(title='Update Task (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_tasks_update(tasklist_id: str, task_id: str, status: str = "completed",
                        title: str = "", notes: str = "", due: str = "") -> dict:
    """STAGED write: update a task (status, and optionally title/notes/due).
    Uses PATCH (never full-replace). Returns a preview (current vs requested)
    + operation_id; apply with google_write_commit. Refuses to commit if the
    task changed since staging."""
    if status not in {"completed", "needsAction"}:
        raise RuntimeError(f"Invalid status '{status}'; use 'completed' or 'needsAction'.")
    try:
        tk = _svc("tasks", "v1").tasks().get(tasklist=tasklist_id, task=task_id).execute()
    except Exception as exc:
        raise RuntimeError(f"Task {task_id} not found: {exc}") from exc
    patch = {"id": task_id, "status": status}
    if title:
        patch["title"] = title
    if notes:
        patch["notes"] = notes
    if due:
        patch["due"] = due
    base_etag, base_updated = tk.get("etag"), tk.get("updated")

    def apply():
        t = _svc("tasks", "v1")
        return t.tasks().patch(tasklist=tasklist_id, task=task_id, body=patch).execute()

    def revalidate():
        cur = _svc("tasks", "v1").tasks().get(tasklist=tasklist_id, task=task_id).execute()
        if cur.get("etag") != base_etag or cur.get("updated") != base_updated:
            raise RuntimeError("Task changed since staging; refusing to overwrite. Re-stage.")

    return _stage("google_tasks_update",
                  {"tasklist_id": tasklist_id, "task_id": task_id, "status": status,
                   "title": title, "notes": notes, "due": due},
                  apply, ["status valid", "task exists"],
                  {"task_id": task_id, "title": tk.get("title"), "notes": tk.get("notes"),
                   "due": tk.get("due"), "current_status": tk.get("status"),
                   "requested": {k: v for k, v in patch.items() if k != "id"}}, revalidate)


@mcp.tool(title='Delete Task (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_tasks_delete(tasklist_id: str, task_id: str) -> dict:
    """STAGED write: delete a task permanently. Returns a preview (the task being deleted)
    + operation_id; apply with google_write_commit. Refuses to stage if the task does not
    exist, and refuses to commit if it was deleted meanwhile."""
    t = _svc("tasks", "v1")
    try:
        tk = _svc("tasks", "v1").tasks().get(tasklist=tasklist_id, task=task_id).execute()
    except Exception as exc:
        raise RuntimeError(f"Task {task_id} not found: {exc}") from exc
    base_etag, base_updated = tk.get("etag"), tk.get("updated")

    def apply():
        _svc("tasks", "v1").tasks().delete(tasklist=tasklist_id, task=task_id).execute()
        return {"deleted": task_id}

    def revalidate():
        cur = _svc("tasks", "v1").tasks().get(tasklist=tasklist_id, task=task_id).execute()
        if cur.get("etag") != base_etag or cur.get("updated") != base_updated:
            raise RuntimeError("Task changed since staging; refusing to delete. Re-stage.")

    return _stage("google_tasks_delete", {"tasklist_id": tasklist_id, "task_id": task_id},
                  apply, ["task exists"],
                  {"task_id": task_id, "title": tk.get("title"), "status": tk.get("status"),
                   "notes": (tk.get("notes") or "")[:300], "due": tk.get("due")},
                  revalidate)


# ---------------------------------------------------------------- Chat

@mcp.tool(title='List Chat Spaces', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_spaces(max_results: int = 50, page_token: str = "", full: bool = False) -> dict:
    """List Google Chat spaces the user belongs to. Returns an envelope {items,
    next_page_token, has_more, result_count} of space resources. Default mask keeps
    identity and activity fields; full=True returns complete resources. Feed
    next_page_token back as page_token."""
    ch = _svc("chat", "v1")
    fields = ("spaces,nextPageToken" if full else
              "spaces(name,displayName,spaceType,spaceThreadingState,lastActiveTime),nextPageToken")
    resp = _exec(ch.spaces().list(pageSize=min(max_results, 1000),
                                  pageToken=_check_page_token(page_token) or None, fields=fields), kind="read")
    items = resp.get("spaces", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='List Chat Messages', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_messages(space_name: str, max_results: int = 50, page_token: str = "",
                         filter_: str = "", order_by: str = "", full: bool = False) -> dict:
    """List recent messages in a Chat space. space_name like 'spaces/AAAA...'.
    filter_ is a messages.list filter (e.g. 'createTime > "2026-01-01T00:00:00Z"');
    order_by like 'createTime DESC'. Returns an envelope {items, next_page_token,
    has_more, result_count} of message resources. Default mask keeps text, sender,
    time, thread, and attachments; full=True returns complete resources. Feed
    next_page_token back as page_token."""
    ch = _svc("chat", "v1")
    fields = ("messages,nextPageToken" if full else
              "messages(name,text,sender,createTime,thread,attachment),nextPageToken")
    params: dict = {"parent": space_name, "pageSize": min(max_results, 1000),
                    "pageToken": _check_page_token(page_token) or None, "fields": fields}
    if filter_:
        params["filter"] = filter_
    if order_by:
        params["orderBy"] = order_by
    resp = _exec(ch.spaces().messages().list(**params), kind="read")
    items = resp.get("messages", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Send Chat Message (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_chat_send(space_name: str, text: str, thread_key: str = "", thread_name: str = "") -> dict:
    """STAGED write: send a message to a Chat space the user is in. space_name like 'spaces/AAAA...'.
    thread_key replies inside an app-created thread (letters/digits/-/_); thread_name
    (like 'spaces/AAAA/threads/BBBB') replies inside any thread including human-created ones.
    Pass exactly one of them, or neither to start a new thread.
    Returns a preview (space + exact message text) + operation_id; apply with google_write_commit."""
    if not text.strip():
        raise RuntimeError("Message text must be non-empty.")
    if thread_key and thread_name:
        raise RuntimeError("Pass thread_key or thread_name, not both.")
    if thread_key and (len(thread_key) > 64 or
                       any(c not in "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
                           for c in thread_key)):
        raise RuntimeError("thread_key must be 1-64 chars of letters, digits, - or _.")
    try:
        space = _svc("chat", "v1").spaces().get(name=space_name).execute()
    except Exception as exc:
        raise RuntimeError(f"Chat space {space_name} not accessible: {exc}") from exc

    def apply():
        ch = _svc("chat", "v1")
        body: dict = {"text": text}
        params: dict = {"parent": space_name, "body": body,
                        "messageId": f"client-{secrets.token_hex(8)}"}
        # Without messageReplyOption the API ignores threadKey and starts a new
        # thread (v2.3 fix); FALLBACK posts new instead of failing when gone.
        if thread_key:
            body["thread"] = {"threadKey": thread_key}
            params["messageReplyOption"] = "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"
        elif thread_name:
            body["thread"] = {"name": thread_name}
            params["messageReplyOption"] = "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"
        return ch.spaces().messages().create(**params).execute()

    def revalidate():
        _svc("chat", "v1").spaces().get(name=space_name).execute()  # 404 -> refuse

    return _stage("google_chat_send", {"space_name": space_name, "text": text,
                                       "thread_key": thread_key, "thread_name": thread_name},
                  apply,
                  ["text non-empty", f"space exists ({space.get('displayName', space_name)})"],
                  {"space_name": space_name, "space_display": space.get("displayName", ""),
                   "thread_key": thread_key, "thread_name": thread_name,
                   "text": text, "text_chars": len(text)}, revalidate)


# ---------------------------------------------------------------- Meet

@mcp.tool(title='Create Meet Space (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_meet_create_space(config: dict | None = None) -> dict:
    """STAGED write: create a new Google Meet video conference space.
    config is an optional Meet space config; only accessType TRUSTED/RESTRICTED is
    accepted (OPEN meetings need explicit human setup outside this tool).
    Returns a preview + operation_id; apply with google_write_commit."""
    config = config or {}
    unknown = set(config) - {"accessType"}
    if unknown:
        raise RuntimeError(f"Unsupported Meet config keys: {sorted(unknown)}; only accessType is accepted.")
    if config.get("accessType", "TRUSTED") not in {"TRUSTED", "RESTRICTED"}:
        raise RuntimeError("accessType must be TRUSTED or RESTRICTED; OPEN links are refused by this tool.")
    mt = _svc("meet", "v2")

    def apply():
        return mt.spaces().create(body={"config": config} if config else {}).execute()

    return _stage("google_meet_create_space", {"config": config},
                  apply,
                  ["config allowlisted"],
                  {"note": "Creates a brand-new Meet space (a real meeting link).",
                   "config": config}, None)


@mcp.tool(title='Get Meet Space', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_meet_get_space(space_name: str) -> dict:
    """Get details for a Meet space. space_name like 'spaces/ABC-XYZ123'.
    Returns the full space resource (name, meetingUri, meetingCode, config, activeConference)."""
    mt = _svc("meet", "v2")
    return mt.spaces().get(name=space_name).execute()


# ---------------------------------------------------------------- v2 additions

@mcp.tool(title='Get Gmail Thread', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_thread_get(thread_id: str) -> dict:
    """Get a Gmail thread summary in one call (id + per-message metadata: From/Subject/Date
    headers, snippet, labelIds, internalDate; no bodies). Read-only."""
    g = _svc("gmail", "v1")
    th = g.users().threads().get(userId="me", id=thread_id, format="metadata",
                                 metadataHeaders=["From", "Subject", "Date"]).execute()
    return {"id": th.get("id"), "historyId": th.get("historyId"),
            "messages": [{"id": m.get("id"),
                          "headers": {h["name"]: h["value"] for h in m.get("payload", {}).get("headers", [])},
                          "labelIds": m.get("labelIds"), "snippet": m.get("snippet"),
                          "internalDate": m.get("internalDate")}
                         for m in th.get("messages", [])]}


@mcp.tool(title='Download Gmail Attachment', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_attachment_download(message_id: str, attachment_id: str, filename: str = "") -> dict:
    """Download a Gmail attachment to the local download dir (mirrors drive_download).
    Returns local path, name, mimeType, and size."""
    g = _svc("gmail", "v1")
    att = g.users().messages().attachments().get(
        userId="me", messageId=message_id, id=attachment_id).execute()
    DOWNLOAD_DIR.mkdir(parents=True, exist_ok=True)
    safe = "".join(c for c in (filename or attachment_id) if c not in '\\/:*?"<>|').strip() or attachment_id
    out = DOWNLOAD_DIR / safe
    out.write_bytes(base64.urlsafe_b64decode(att.get("data", "")))
    return {"path": str(out), "name": safe, "mimeType": att.get("mimeType", ""),
            "size": out.stat().st_size}


@mcp.tool(title='Search Contacts', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_people_search(query: str, max_results: int = 10, full: bool = False) -> dict:
    """Search contacts by name/email/org substring (filters the connections list
    client-side; needs no extra scopes). Returns an envelope {items, result_count}.
    full=True also matches against addresses, birthdays, notes, and urls."""
    p = _svc("people", "v1")
    q = (query or "").lower()
    fields = ("names,emailAddresses,phoneNumbers,organizations" if not full else
              "names,emailAddresses,phoneNumbers,organizations,addresses,"
              "birthdays,memberships,urls,userDefined,biographies,metadata")
    out = []
    token = ""
    while len(out) < max_results:
        resp = _exec(p.people().connections().list(
            resourceName="people/me", pageSize=min(200, max(50, max_results * 2)),
            personFields=fields,
            pageToken=token or None), kind="read")
        for person in resp.get("connections", []):
            blob = json.dumps(person, ensure_ascii=False, default=str).lower()
            if q in blob:
                out.append(person)
                if len(out) >= max_results:
                    break
        token = resp.get("nextPageToken", "")
        if not token:
            break
    return {"items": out, "result_count": len(out)}


@mcp.tool(title='Get Contact', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_people_get(resource_name: str) -> dict:
    """Get one contact by resourceName (e.g. 'people/c123'). Returns the full person resource."""
    p = _svc("people", "v1")
    return p.people().get(resourceName=resource_name,
                          personFields="names,emailAddresses,phoneNumbers,organizations,addresses,"
                                       "birthdays,memberships,urls,userDefined,biographies,metadata").execute()


@mcp.tool(title='Get Task', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_tasks_get(tasklist_id: str, task_id: str) -> dict:
    """Get one task by ID. Returns the full task resource (title, notes, due, status, etag...)."""
    t = _svc("tasks", "v1")
    return t.tasks().get(tasklist=tasklist_id, task=task_id).execute()


def _drive_list_permissions(d, file_id: str) -> list:
    permissions = []
    token = ""
    while True:
        resp = _exec(d.permissions().list(
            fileId=file_id, supportsAllDrives=True, pageSize=100,
            pageToken=token or None,
            fields=f"nextPageToken,permissions({_DRIVE_PERMISSION_FIELDS})"),
            kind="read")
        permissions.extend(resp.get("permissions", []))
        if len(permissions) > 2000:
            raise RuntimeError("Permission list exceeds safety cap of 2000 items.")
        token = resp.get("nextPageToken") or ""
        if not token:
            return permissions


@mcp.tool(title='List Drive Permissions', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_permissions(file_id: str) -> dict:
    """Audit Drive permissions, including discovery, expiration and inherited roles."""
    return {"file_id": file_id,
            "permissions": _drive_list_permissions(_svc("drive", "v3"), file_id)}


@mcp.tool(title='List Chat Members', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_members(space_name: str, max_results: int = 50, page_token: str = "") -> dict:
    """List members of a Chat space (who is in the room before posting).
    Returns an envelope {items, next_page_token, has_more, result_count} of membership
    resources (member name/type, roles). Feed next_page_token back as page_token."""
    ch = _svc("chat", "v1")
    resp = _exec(ch.spaces().members().list(parent=space_name, pageSize=min(max_results, 1000),
                                            pageToken=_check_page_token(page_token) or None), kind="read")
    items = resp.get("memberships", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Query Free/Busy', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_freebusy(time_min: str, time_max: str, calendar_ids: list | None = None) -> dict:
    """Query free/busy windows (e.g. 'when is X free?'). time_min/max ISO 8601.
    calendar_ids default ['primary']. Returns the raw freebusy response
    (calendars + groups busy blocks)."""
    c = _svc("calendar", "v3")
    body = {"timeMin": time_min, "timeMax": time_max,
            "items": [{"id": cid} for cid in (calendar_ids or ["primary"])]}
    return c.freebusy().query(body=body).execute()


@mcp.tool(title='Get Conditional Formats', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_sheets_conditional_formats(spreadsheet_id: str) -> dict:
    """List conditional-format rules per tab of a spreadsheet (promotes the
    sidecar probe to a first-class tool). Returns sheets with sheetId, title, rules."""
    s = _svc("sheets", "v4")
    res = s.spreadsheets().get(
        spreadsheetId=spreadsheet_id,
        fields="sheets(properties(sheetId,title),conditionalFormats)").execute()
    return {"spreadsheet_id": spreadsheet_id,
            "sheets": [{"sheetId": sh["properties"]["sheetId"], "title": sh["properties"]["title"],
                        "rules": sh.get("conditionalFormats", [])}
                       for sh in res.get("sheets", [])]}


@mcp.tool(title='Send Gmail (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_gmail_send(to: str, subject: str, body: str, cc: str = "", bcc: str = "") -> dict:
    """STAGED write: send an email via Gmail (plain text). to/cc/bcc are
    comma-separated emails. Returns a preview + operation_id; apply with
    google_write_commit."""
    recipients = [a.strip() for a in to.split(",") if a.strip()]
    if not recipients:
        raise RuntimeError("At least one 'to' recipient is required.")
    if not subject.strip():
        raise RuntimeError("Subject must be non-empty.")
    if not body.strip():
        raise RuntimeError("Body must be non-empty.")

    def apply():
        from email.message import EmailMessage
        msg = EmailMessage()
        msg["To"] = ", ".join(recipients)
        msg["Subject"] = subject
        if cc.strip():
            msg["Cc"] = cc.strip()
        if bcc.strip():
            msg["Bcc"] = bcc.strip()
        msg.set_content(body)
        raw = base64.urlsafe_b64encode(msg.as_bytes()).decode()
        return _svc("gmail", "v1").users().messages().send(
            userId="me", body={"raw": raw}).execute()

    return _stage("google_gmail_send",
                  {"to": to, "subject": subject, "cc": cc, "bcc": bcc},
                  apply, ["recipients parse", "subject non-empty", "body non-empty"],
                  {"to": recipients, "cc": cc, "bcc": ("<set>" if bcc.strip() else ""),
                   "subject": subject, "body_preview": body[:500],
                   "body_chars": len(body)}, None)


@mcp.tool(title='Patch Calendar Event (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_calendar_patch(event_id: str, summary: str = "", start: str = "", end: str = "",
                          description: str = "", location: str = "", attendees: str = "__unchanged__",
                          visibility: str = "", calendar_id: str = "primary") -> dict:
    """STAGED write: reschedule or edit an event (only the given fields change).
    Empty string = no change. attendees = comma-separated emails REPLACING the whole
    attendee list (pass empty list via attendees="" is a no-op; use respond tool for RSVP).
    visibility = default/private/public/confidential. calendar_id defaults to 'primary'.
    Returns a preview + operation_id; apply with
    google_write_commit. Refuses to commit if the event changed since staging."""
    cid = calendar_id or "primary"
    try:
        ev = _svc("calendar", "v3").events().get(calendarId=cid, eventId=event_id).execute()
    except Exception as exc:
        raise RuntimeError(f"Event {event_id} not found: {exc}") from exc
    patch: dict = {}
    if summary:
        patch["summary"] = summary
    if start:
        patch["start"] = {"dateTime": start}
    if end:
        patch["end"] = {"dateTime": end}
    if description:
        patch["description"] = description
    if location:
        patch["location"] = location
    if attendees != "__unchanged__":
        patch["attendees"] = [{"email": a.strip()} for a in attendees.split(",") if a.strip()]
    if visibility:
        if visibility not in {"default", "public", "private", "confidential"}:
            raise RuntimeError(f"visibility must be default/public/private/confidential (got {visibility!r}).")
        patch["visibility"] = visibility
    if not patch:
        raise RuntimeError("Nothing to change: pass at least one of summary/start/end/description/location/attendees/visibility.")
    base_etag, base_updated = ev.get("etag"), ev.get("updated")

    def apply():
        c = _svc("calendar", "v3")
        return c.events().patch(calendarId=cid, eventId=event_id, body=patch).execute()

    def revalidate():
        cur = _svc("calendar", "v3").events().get(
            calendarId=cid, eventId=event_id, fields="etag,updated").execute()
        if cur.get("etag") != base_etag or cur.get("updated") != base_updated:
            raise RuntimeError("Event changed since staging; refusing to overwrite. Re-stage.")

    return _stage("google_calendar_patch", {"event_id": event_id, "calendar_id": cid, **patch},
                  apply, ["event exists", "at least one field"],
                  {"event_id": event_id, "calendar_id": cid, "current_summary": ev.get("summary"),
                   "current_start": (ev.get("start") or {}).get("dateTime"),
                   "requested": patch}, revalidate)


@mcp.tool(title='Copy Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_copy(file_id: str, name: str = "", parent_folder_id: str = "",
                      created_time: str = "", modified_time: str = "") -> dict:
    """STAGE a copy; validate source, optional destination and timestamp metadata."""
    src = _drive_file(file_id)
    _drive_live_file(src, "canCopy")
    if src.get("mimeType") == _DRIVE_FOLDER_MIME:
        raise ValueError("Google Drive files.copy does not copy folders.")
    _drive_parent(parent_folder_id)
    snap = _drive_snapshot(src)
    timestamps = _drive_timestamp_metadata(created_time, modified_time)

    def apply():
        body = dict(timestamps)
        if name:
            body["name"] = name
        if parent_folder_id:
            body["parents"] = [parent_folder_id]
        result = _drive_commit_once(_svc("drive", "v3").files().copy(
            fileId=file_id, body=body, fields=_DRIVE_FIELDS,
            supportsAllDrives=True))
        if timestamps:
            result["timestamp_verification"] = _drive_timestamp_verification(timestamps, result)
        return result

    def revalidate():
        current = _drive_file(file_id)
        _drive_live_file(current, "canCopy")
        if _drive_snapshot(current) != snap:
            raise RuntimeError("Source file changed since staging; stage the copy again.")
        _drive_parent(parent_folder_id)

    return _stage("google_drive_copy",
                  {"file_id": file_id, "name": name, "parent_folder_id": parent_folder_id,
                   "created_time": created_time, "modified_time": modified_time},
                  apply, ["source copy permission checked", "destination verified"],
                  {"source": {"id": file_id, "name": src.get("name")},
                   "new_name": name or "(same)",
                   "parent_folder_id": parent_folder_id,
                   "requested_timestamps": timestamps}, revalidate)


@mcp.tool(title='Update Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def google_drive_update(file_id: str, name: str = "", add_parents: str = "",
                        remove_parents: str = "", modified_time: str = "") -> dict:
    """STAGE rename, move, or modification timestamp update; revalidate version."""
    timestamps = _drive_timestamp_metadata(modified_time=modified_time)
    if not name and not add_parents and not remove_parents and not timestamps:
        raise ValueError("Nothing to update: supply name, parent change or modified_time.")
    to_add = [x.strip() for x in add_parents.split(",") if x.strip()]
    to_remove = [x.strip() for x in remove_parents.split(",") if x.strip()]
    if len(to_add) > 1:
        raise ValueError("A Drive file can have only one parent folder.")
    if len(to_remove) > 1:
        raise ValueError("A Drive file can be removed from only one parent at a time.")
    if to_add and to_add == to_remove:
        raise ValueError("Source and destination parent cannot be the same.")
    if to_add:
        _drive_parent(to_add[0])
    cur = _drive_file(file_id)
    _drive_live_file(cur, "canEdit")
    current_parents = cur.get("parents") or []
    if to_remove and to_remove[0] not in current_parents:
        raise ValueError("remove_parents is not a current parent of this file.")
    if to_add and to_add[0] in current_parents:
        raise ValueError("Destination already contains the file.")
    # Drive v3 enforces one parent. A move must remove the current parent.
    if to_add and not to_remove and current_parents:
        to_remove = [current_parents[0]]
    snap = _drive_snapshot(cur)

    def apply():
        body = dict(timestamps)
        if name:
            body["name"] = name
        params = {"fileId": file_id, "body": body, "fields": _DRIVE_FIELDS,
                  "supportsAllDrives": True}
        if to_add:
            params["addParents"] = to_add[0]
        if to_remove:
            params["removeParents"] = to_remove[0]
        result = _exec(_svc("drive", "v3").files().update(**params),
                       kind="commit", timeout=_WRITE_TIMEOUT)
        if timestamps:
            result["timestamp_verification"] = _drive_timestamp_verification(timestamps, result)
        return result

    def revalidate():
        latest = _drive_file(file_id)
        _drive_live_file(latest, "canEdit")
        if _drive_snapshot(latest) != snap:
            raise RuntimeError("File metadata changed since staging; stage again.")
        if to_add:
            _drive_parent(to_add[0])

    return _stage("google_drive_update",
                  {"file_id": file_id, "name": name, "add_parents": to_add[0] if to_add else "",
                   "remove_parents": to_remove[0] if to_remove else "",
                   "modified_time": modified_time},
                  apply, ["file editable", "version snapshot recorded", "destination verified"],
                  {"file_id": file_id, "current_name": cur.get("name"),
                   "requested_name": name or "(unchanged)", "add_parents": to_add,
                   "remove_parents": to_remove,
                   "requested_timestamps": timestamps}, revalidate)


# ---------------------------------------------------------------- v2.3 additions

_GMAIL_LABEL_OPS = frozenset({"add", "remove"})


@mcp.tool(title='List Gmail Labels', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_labels_list() -> dict:
    """List Gmail labels (id, name, type). Label IDs are the input to
    google_gmail_modify_labels. Read-only."""
    g = _svc("gmail", "v1")
    resp = _exec(g.users().labels().list(userId="me"), kind="read")
    items = resp.get("labels", [])
    return {"items": items, "result_count": len(items)}


@mcp.tool(title='Modify Gmail Labels (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_modify_labels(message_id: str, add_label_ids: str = "",
                               remove_label_ids: str = "") -> dict:
    """STAGED write: add/remove Gmail labels on one message (comma-separated label IDs,
    e.g. 'UNREAD,STARRED'; use google_gmail_labels_list to discover IDs).
    Returns a preview + operation_id; apply with google_write_commit.
    Refuses to commit if labels changed since staging."""
    add = [x.strip() for x in add_label_ids.split(",") if x.strip()]
    remove = [x.strip() for x in remove_label_ids.split(",") if x.strip()]
    if not add and not remove:
        raise RuntimeError("Nothing to change: pass add_label_ids and/or remove_label_ids.")
    try:
        cur = _svc("gmail", "v1").users().messages().get(
            userId="me", id=message_id, format="metadata",
            metadataHeaders=["Subject"], fields="id,labelIds,payload/headers").execute()
    except Exception as exc:
        raise RuntimeError(f"Message {message_id} not found: {exc}") from exc
    base_labels = sorted(cur.get("labelIds", []))
    hdrs = {h["name"]: h["value"] for h in cur.get("payload", {}).get("headers", [])}

    def apply():
        g = _svc("gmail", "v1")
        body: dict = {}
        if add:
            body["addLabelIds"] = add
        if remove:
            body["removeLabelIds"] = remove
        return g.users().messages().modify(userId="me", id=message_id, body=body).execute()

    def revalidate():
        now = _svc("gmail", "v1").users().messages().get(
            userId="me", id=message_id, format="minimal", fields="labelIds").execute()
        if sorted(now.get("labelIds", [])) != base_labels:
            raise RuntimeError("Message labels changed since staging. Re-stage.")

    return _stage("google_gmail_modify_labels",
                  {"message_id": message_id, "add_label_ids": add_label_ids,
                   "remove_label_ids": remove_label_ids},
                  apply, ["message exists", "at least one label change"],
                  {"message_id": message_id, "subject": hdrs.get("Subject", ""),
                   "labels_before": base_labels, "add": add, "remove": remove}, revalidate)


@mcp.tool(title='Search Gmail Threads', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_gmail_search_threads(query: str = "", label_ids: str = "", max_results: int = 10,
                                page_token: str = "") -> dict:
    """Search Gmail at thread level (read-only). query = Gmail search syntax;
    label_ids = comma-separated label IDs to restrict. Returns an envelope
    {items, next_page_token, has_more, result_count} of threads (id, historyId,
    snippet). Pair with google_gmail_thread_get for per-message detail."""
    g = _svc("gmail", "v1")
    params: dict = {"userId": "me", "q": query or None,
                    "maxResults": min(max_results, 500),
                    "pageToken": _check_page_token(page_token) or None}
    if label_ids.strip():
        params["labelIds"] = [x.strip() for x in label_ids.split(",") if x.strip()]
    resp = _exec(g.users().threads().list(**params), kind="read")
    items = resp.get("threads", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='List Recent Drive Files', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_recent(max_results: int = 10, order: str = "recency",
                        page_token: str = "", full: bool = False,
                        drive_id: str = "") -> dict:
    """Recent Drive files; optionally restrict results to one shared drive."""
    if order not in {"recency", "modifiedTime", "modifiedByMeTime"}:
        raise ValueError("order must be recency, modifiedTime or modifiedByMeTime.")
    order_by = {"recency": "recency desc", "modifiedTime": "modifiedTime desc",
                "modifiedByMeTime": "modifiedByMeTime desc"}[order]
    params = {"q": "trashed=false", "pageSize": _drive_page_size(max_results),
              "fields": "nextPageToken,incompleteSearch,files(*)" if full else _DRIVE_LIST_FIELDS,
              "orderBy": order_by, "pageToken": _check_page_token(page_token) or None,
              "supportsAllDrives": True, "includeItemsFromAllDrives": True}
    if drive_id:
        params.update(corpora="drive", driveId=drive_id)
    resp = _exec(_svc("drive", "v3").files().list(**params), kind="read")
    items = resp.get("files", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "incomplete_search": bool(resp.get("incompleteSearch")),
            "result_count": len(items)}


@mcp.tool(title='Read Drive File Content', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_drive_read_content(file_id: str, max_chars: int = 30000, start_char: int = 0) -> dict:
    """Read a Drive file as inline text (read-only, no local download). Google Docs
    and Slides export to text, Sheets to CSV, text/* files read directly. Drawings,
    images, and binaries are refused (use google_drive_download for those).
    Text is budgeted at max_chars with truncation flags; re-call with start_char
    advanced to page long files. Streaming UTF-8 decoding respects character
    boundaries and never buffers the full file. text_chars_exact indicates
    whether text_chars is a complete length or a lower bound."""
    d = _svc("drive", "v3")
    if not 1 <= max_chars <= 200000 or start_char < 0:
        raise ValueError("max_chars must be 1..200000 and start_char must be nonnegative.")
    meta = _drive_file(file_id, "id,name,mimeType,size,trashed")
    _drive_live_file(meta)
    mime = meta.get("mimeType", "")
    name = meta.get("name", file_id)
    if mime == "application/vnd.google-apps.document":
        req = d.files().export_media(fileId=file_id, mimeType="text/plain")
    elif mime == "application/vnd.google-apps.spreadsheet":
        req = d.files().export_media(fileId=file_id, mimeType="text/csv")
    elif mime == "application/vnd.google-apps.presentation":
        req = d.files().export_media(fileId=file_id, mimeType="text/plain")
    elif mime.startswith("text/") or mime in {"application/json", "application/xml"}:
        req = d.files().get_media(fileId=file_id, supportsAllDrives=True)
    else:
        raise RuntimeError(
            f"File {file_id} ({mime}) has no text representation; "
            "use google_drive_download to fetch the bytes.")
    from drive_safety import Utf8TextWindow
    window = Utf8TextWindow(start_char, max_chars)
    downloader = MediaIoBaseDownload(window, req, chunksize=8 * 1024 * 1024)
    done = False
    while not done and not window.enough_to_stop:
        _, done = downloader.next_chunk(num_retries=3)
    if done:
        window.finish()
    text = window.text
    cut = (window.chars_seen > start_char + len(text)) if done else True
    return {"id": file_id, "name": name, "mimeType": mime, "text": text,
            "text_start": start_char,
            "next_start_char": (start_char + len(text)) if cut else None,
            "text_truncated": cut,
            "text_chars": window.chars_seen,
            "text_chars_exact": bool(done)}


@mcp.tool(title='Create Drive File (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False, openWorldHint=True))
def google_drive_create_file(name: str, text_content: str = "", mime_type: str = "text/plain",
                             parent_folder_id: str = "", created_time: str = "",
                             modified_time: str = "") -> dict:
    """STAGE a UTF-8 file (5MB max), optionally preserving explicit timestamps."""
    if not name.strip():
        raise ValueError("Drive filename must be non-empty.")
    data = text_content.encode("utf-8")
    if len(data) > 5 * 1024 * 1024:
        raise ValueError("Inline file exceeds 5 MB; use google_drive_upload.")
    timestamps = _drive_timestamp_metadata(created_time, modified_time)
    _drive_parent(parent_folder_id)

    def apply():
        from googleapiclient.http import MediaInMemoryUpload
        body = {"name": name, "mimeType": mime_type, **timestamps}
        if parent_folder_id:
            body["parents"] = [parent_folder_id]
        media = MediaInMemoryUpload(data, mimetype=mime_type, resumable=True)
        request = _svc("drive", "v3").files().create(
            body=body, media_body=media, fields=_DRIVE_FIELDS, supportsAllDrives=True)
        result = _drive_commit_once(request)
        if timestamps:
            result["timestamp_verification"] = _drive_timestamp_verification(timestamps, result)
        return result

    def revalidate():
        _drive_parent(parent_folder_id)

    return _stage("google_drive_create_file",
                  {"name": name, "mime_type": mime_type,
                   "parent_folder_id": parent_folder_id,
                   "created_time": created_time, "modified_time": modified_time},
                  apply, ["nonempty name", "within 5MB cap", "destination verified"],
                  {"name": name, "mime_type": mime_type, "content_chars": len(text_content),
                   "content_preview": text_content[:500],
                   "parent_folder_id": parent_folder_id or "(root)",
                   "requested_timestamps": timestamps}, revalidate)


@mcp.tool(title='Insert Sheet Dimension (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_sheets_insert_dimension(spreadsheet_id: str, sheet_id: int, dimension: str,
                                   start_index: int, end_index: int,
                                   inherit_from_before: bool = True) -> dict:
    """STAGED write: insert empty rows or columns into one sheet tab (shifts existing
    cells). dimension = ROWS or COLUMNS; indexes are 0-based, end exclusive.
    Use google_sheets_metadata to find sheet_id. Returns a preview + operation_id;
    apply with google_write_commit. Refuses to commit if the grid changed since staging."""
    if dimension not in {"ROWS", "COLUMNS"}:
        raise RuntimeError(f"dimension must be ROWS or COLUMNS (got {dimension!r}).")
    if start_index < 0 or end_index <= start_index:
        raise RuntimeError(f"Need 0 <= start_index < end_index (got {start_index}/{end_index}).")
    s = _svc("sheets", "v4")
    try:
        meta = _exec(s.spreadsheets().get(
            spreadsheetId=spreadsheet_id,
            fields="properties.title,sheets(properties(sheetId,title,gridProperties))"),
            kind="read")
    except Exception as exc:
        raise RuntimeError(f"Spreadsheet {spreadsheet_id} not accessible: {exc}") from exc
    tab = next((t["properties"] for t in meta.get("sheets", [])
                if t["properties"].get("sheetId") == sheet_id), None)
    if tab is None:
        raise RuntimeError(f"sheet_id {sheet_id} not found in spreadsheet {spreadsheet_id}.")

    def apply():
        s2 = _svc("sheets", "v4")
        return s2.spreadsheets().batchUpdate(spreadsheetId=spreadsheet_id, body={
            "requests": [{"insertDimension": {
                "range": {"sheetId": sheet_id, "dimension": dimension,
                          "startIndex": start_index, "endIndex": end_index},
                "inheritFromBefore": inherit_from_before}}]}).execute()

    def revalidate():
        cur = _svc("sheets", "v4").spreadsheets().get(
            spreadsheetId=spreadsheet_id,
            fields="sheets(properties(sheetId))").execute()
        if not any(t["properties"].get("sheetId") == sheet_id
                   for t in cur.get("sheets", [])):
            raise RuntimeError("Sheet tab disappeared since staging. Re-stage.")

    return _stage("google_sheets_insert_dimension",
                  {"spreadsheet_id": spreadsheet_id, "sheet_id": sheet_id,
                   "dimension": dimension, "start_index": start_index, "end_index": end_index},
                  apply, ["spreadsheet + tab exist", "index range valid"],
                  {"spreadsheet": meta.get("properties", {}).get("title", spreadsheet_id),
                   "tab": tab.get("title"), "dimension": dimension,
                   "insert_count": end_index - start_index,
                   "at_index": start_index,
                   "inherit_from_before": inherit_from_before}, revalidate)


@mcp.tool(title='List Calendars', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_list_calendars(max_results: int = 50, page_token: str = "") -> dict:
    """List the calendars in the user's calendar list (id, summary, accessRole...).
    Feed an id back as calendar_id to the event tools. Read-only."""
    c = _svc("calendar", "v3")
    resp = _exec(c.calendarList().list(
        maxResults=min(max_results, 250), pageToken=_check_page_token(page_token) or None,
        fields="items(id,summary,description,primary,accessRole),nextPageToken"), kind="read")
    items = resp.get("items", [])
    token = resp.get("nextPageToken") or ""
    return {"items": items, "next_page_token": token, "has_more": bool(token),
            "result_count": len(items)}


@mcp.tool(title='Search Calendar Events', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_search_events(q: str, start: str = "", end: str = "",
                                  calendar_id: str = "primary",
                                  max_results: int = 25, page_token: str = "") -> dict:
    """Free-text search of calendar events (summary/description/location/attendees).
    q is required. Wide time window by default (past 30 days to +90 days); narrow
    with start/end ISO 8601. Read-only; same envelope as google_calendar_list."""
    if not q.strip():
        raise RuntimeError("q must be non-empty (use google_calendar_list for plain listing).")
    if not start:
        start = (datetime.now(timezone.utc) - timedelta(days=30)).isoformat()
    if not end:
        end = (datetime.now(timezone.utc) + timedelta(days=90)).isoformat()
    return google_calendar_list(start=start, end=end, max_results=max_results,
                                page_token=page_token, q=q,
                                calendar_id=calendar_id or "primary")


@mcp.tool(title='Respond to Event (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_respond(event_id: str, response: str, calendar_id: str = "primary") -> dict:
    """STAGED write: set your RSVP on an event (accepted, tentative, or declined).
    Only your own attendee entry changes; the event itself is untouched.
    Returns a preview + operation_id; apply with google_write_commit."""
    if response not in {"accepted", "tentative", "declined"}:
        raise RuntimeError(f"response must be accepted/tentative/declined (got {response!r}).")
    cid = calendar_id or "primary"
    try:
        ev = _svc("calendar", "v3").events().get(calendarId=cid, eventId=event_id).execute()
    except Exception as exc:
        raise RuntimeError(f"Event {event_id} not found: {exc}") from exc
    self_att = next((a for a in ev.get("attendees", []) if a.get("self")), None)
    if self_att is None:
        raise RuntimeError("You are not an attendee of this event (organizer or no attendees); nothing to RSVP.")
    base_etag, base_updated = ev.get("etag"), ev.get("updated")
    before = self_att.get("responseStatus")

    def apply():
        c = _svc("calendar", "v3")
        attendees = []
        for a in ev.get("attendees", []):
            entry = {"email": a.get("email")}
            entry["responseStatus"] = response if a.get("self") else a.get("responseStatus", "needsAction")
            attendees.append(entry)
        return c.events().patch(calendarId=cid, eventId=event_id,
                                body={"attendees": attendees}).execute()

    def revalidate():
        cur = _svc("calendar", "v3").events().get(
            calendarId=cid, eventId=event_id, fields="etag,updated").execute()
        if cur.get("etag") != base_etag or cur.get("updated") != base_updated:
            raise RuntimeError("Event changed since staging; refusing. Re-stage.")

    return _stage("google_calendar_respond", {"event_id": event_id, "response": response,
                                              "calendar_id": cid},
                  apply, ["event exists", "you are an attendee"],
                  {"event_id": event_id, "summary": ev.get("summary"),
                   "start": (ev.get("start") or {}).get("dateTime"),
                   "rsvp_before": before, "rsvp_after": response}, revalidate)


@mcp.tool(title='Suggest Meeting Time', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_calendar_suggest_time(time_min: str, time_max: str, duration_minutes: int,
                                 calendar_ids: list | None = None) -> dict:
    """Suggest free slots (read-only compute over freebusy). time_min/max ISO 8601,
    duration_minutes >= 15. calendar_ids default ['primary']. Returns up to 20 free
    windows that fit the duration, earliest first."""
    if duration_minutes < 15:
        raise RuntimeError("duration_minutes must be >= 15.")
    c = _svc("calendar", "v3")
    body = {"timeMin": time_min, "timeMax": time_max,
            "items": [{"id": cid} for cid in (calendar_ids or ["primary"])]}
    fb = _exec(c.freebusy().query(body=body), kind="read")
    busy: list = []
    for cal in (fb.get("calendars") or {}).values():
        for b in cal.get("busy", []):
            try:
                busy.append((datetime.fromisoformat(b["start"].replace("Z", "+00:00")),
                             datetime.fromisoformat(b["end"].replace("Z", "+00:00"))))
            except (KeyError, ValueError):
                continue
    busy.sort()
    window_start = datetime.fromisoformat(time_min.replace("Z", "+00:00"))
    window_end = datetime.fromisoformat(time_max.replace("Z", "+00:00"))
    if window_end <= window_start:
        raise RuntimeError("time_max must be after time_min.")
    need = timedelta(minutes=duration_minutes)
    slots: list = []
    cursor = window_start
    for b_start, b_end in busy:
        if b_start - cursor >= need:
            slots.append({"start": cursor.isoformat(), "end": (cursor + need).isoformat()})
            if len(slots) >= 20:
                break
        if b_end > cursor:
            cursor = b_end
    if len(slots) < 20 and window_end - cursor >= need:
        slots.append({"start": cursor.isoformat(), "end": (cursor + need).isoformat()})
    return {"slots": slots[:20], "slot_count": min(len(slots), 20),
            "window": {"start": time_min, "end": time_max},
            "duration_minutes": duration_minutes}


@mcp.tool(title='Search Chat Conversations', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_search_conversations(query: str, max_results: int = 20) -> dict:
    """Search the Chat spaces you belong to by name (read-only). query matches space
    display names case-insensitively (e.g. 'standup'). Returns an envelope {items,
    next_page_token, has_more, result_count}. Feed a space name back to
    google_chat_messages."""
    # NOTE: spaces.search 400s for consumer accounts even with qualified queries,
    # so this is list+client-side filter (same pattern as google_people_search).
    listed = google_chat_spaces(max_results=1000)
    q = query.lower()
    items = [s for s in listed.get("items", [])
             if q in (s.get("displayName") or "").lower()][:max_results]
    return {"items": items, "next_page_token": "", "has_more": False,
            "result_count": len(items)}


def _chat_space_read_state(space_name: str) -> dict:
    """Fetch the user's read state for a space (needs chat.users.readstate scope)."""
    if not space_name.startswith("spaces/"):
        raise RuntimeError(f"space_name must look like 'spaces/AAAA' (got {space_name!r}).")
    space_id = space_name.split("/", 1)[1]
    name = f"users/me/spaces/{space_id}/spaceReadState"
    try:
        return _exec(_svc("chat", "v1").users().spaces().getSpaceReadState(name=name),
                     kind="read")
    except Exception as exc:
        raise RuntimeError(
            f"Cannot read read-state for {space_name}: {exc}. "
            "This needs the 'chat.users.readstate' scope: re-run setup.py --auth-url.") from exc


@mcp.tool(title='Mark Chat Read (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_mark_read(space_name: str) -> dict:
    """STAGED write: mark a Chat space as read up to now (clears your unread badge).
    Space-level only; thread replies keep their own state. Needs a Chat app
    configured in the Cloud project or the commit 404s. Returns a preview +
    operation_id; apply with google_write_commit."""
    state = _chat_space_read_state(space_name)
    now = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
    space_id = space_name.split("/", 1)[1]
    name = f"users/me/spaces/{space_id}/spaceReadState"

    def apply():
        return _svc("chat", "v1").users().spaces().updateSpaceReadState(
            name=name, updateMask="lastReadTime",
            body={"name": name, "lastReadTime": now}).execute()

    return _stage("google_chat_mark_read", {"space_name": space_name},
                  apply, ["space exists", "read-state readable"],
                  {"space_name": space_name, "last_read_before": state.get("lastReadTime"),
                   "last_read_after": now}, None)


@mcp.tool(title='Mark Chat Unread (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_chat_mark_unread(space_name: str) -> dict:
    """STAGED write: mark a Chat space as unread (restores your unread badge from the
    latest message). Space-level only. Needs a Chat app configured in the Cloud
    project or the commit 404s. Returns a preview + operation_id; apply with
    google_write_commit."""
    state = _chat_space_read_state(space_name)
    try:
        latest = _exec(_svc("chat", "v1").spaces().messages().list(
            parent=space_name, pageSize=1, orderBy="createTime DESC",
            fields="messages(createTime)"), kind="read").get("messages", [])
    except Exception as exc:
        raise RuntimeError(f"Cannot list messages in {space_name}: {exc}") from exc
    if not latest or not latest[0].get("createTime"):
        raise RuntimeError(f"No messages in {space_name}; nothing to mark unread.")
    try:
        mark_at = (datetime.fromisoformat(latest[0]["createTime"].replace("Z", "+00:00"))
                   - timedelta(seconds=1)).isoformat().replace("+00:00", "Z")
    except ValueError as exc:
        raise RuntimeError(f"Unparseable message time: {exc}") from exc
    space_id = space_name.split("/", 1)[1]
    name = f"users/me/spaces/{space_id}/spaceReadState"

    def apply():
        return _svc("chat", "v1").users().spaces().updateSpaceReadState(
            name=name, updateMask="lastReadTime",
            body={"name": name, "lastReadTime": mark_at}).execute()

    return _stage("google_chat_mark_unread", {"space_name": space_name},
                  apply, ["space exists", "space has messages"],
                  {"space_name": space_name, "last_read_before": state.get("lastReadTime"),
                   "last_read_after": mark_at}, None)


@mcp.tool(title='Get My Profile', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_people_profile() -> dict:
    """Get your own Google profile (names, email addresses, photos). Read-only.
    Needs the 'userinfo.profile' scope: if this 403s, re-run setup.py --auth-url."""
    p = _svc("people", "v1")
    try:
        return _exec(p.people().get(
            resourceName="people/me",
            personFields="names,emailAddresses,photos"), kind="read")
    except Exception as exc:
        raise RuntimeError(
            f"Cannot read profile: {exc}. Re-run setup.py --auth-url to grant "
            "'userinfo.profile'.") from exc


@mcp.tool(title='Search Contacts (server-side)', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_people_search_contacts(query: str, max_results: int = 10) -> dict:
    """Server-side contact search (read-only, prefix match on names, emails, phones,
    organizations). Faster and more complete than the client-side google_people_search
    scan; returns an envelope {items, result_count} (API caps at 30)."""
    if not query.strip():
        raise RuntimeError("query must be non-empty.")
    p = _svc("people", "v1")
    resp = _exec(p.people().searchContacts(
        query=query.strip(), pageSize=min(max_results, 30),
        readMask="names,emailAddresses,organizations,phoneNumbers"), kind="read")
    items = resp.get("results", [])
    return {"items": items, "result_count": len(items)}


@mcp.tool(title='Universal Search', annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def google_universal_search(query: str, sources: list | None = None,
                            max_per_source: int = 5) -> dict:
    """Fan one query out across Gmail, Drive, Calendar, and Contacts in a single call
    (read-only). sources defaults to all four; pass a subset like ["drive","gmail"].
    Chat is opt-in via sources=["chat"] (lists spaces then fans out, capped).
    Returns {query, sources_queried, results: {source: envelope}, errors: {source: error},
    result_count}. One source failing never kills the rest."""
    if not query.strip():
        raise RuntimeError("query must be non-empty.")
    wanted = sources or ["drive", "gmail", "calendar", "people"]
    wanted = [s for s in wanted if s in {"drive", "gmail", "calendar", "people", "chat"}]
    if not wanted:
        raise RuntimeError("sources must include at least one of drive/gmail/calendar/people/chat.")
    cap = min(max(1, max_per_source), 20)
    now = datetime.now(timezone.utc)

    def _one_source(src: str) -> dict:
        if src == "drive":
            return google_drive_search(query=query, max_results=cap)
        if src == "gmail":
            return google_gmail_search(query=query, max_results=cap)
        if src == "calendar":
            return google_calendar_list(
                start=(now - timedelta(days=30)).isoformat(),
                end=(now + timedelta(days=90)).isoformat(),
                max_results=cap, q=query)
        if src == "people":
            return google_people_search_contacts(query=query, max_results=cap)
        # chat: list spaces, then per-space message list (N+1, capped)
        spaces = google_chat_spaces(max_results=min(10, cap * 2)).get("items", [])
        chat_items: list = []

        def _one_space(sp: dict) -> list:
            try:
                msgs = google_chat_messages(space_name=sp["name"], max_results=cap)
            except Exception:
                return []
            return [{"space": sp.get("displayName"), **m}
                    for m in msgs.get("items", [])
                    if query.lower() in (m.get("text") or "").lower()]

        # v2.5: spaces in parallel (bounded); order restored by slicing, not by time.
        with ThreadPoolExecutor(max_workers=min(max(len(spaces[:10]), 1), 5)) as pool:
            for found in pool.map(_one_space, spaces[:10]):
                chat_items.extend(found)
        return {"items": chat_items[:cap], "result_count": len(chat_items[:cap]),
                "has_more": len(chat_items) > cap}

    # v2.5: sources in parallel; failures isolated per source as before.
    def _guarded(src: str) -> tuple:
        try:
            return (src, True, _one_source(src))
        except Exception as exc:  # noqa: BLE001 - per-source isolation is the point
            return (src, False, exc)

    results: dict = {}
    errors: dict = {}
    if len(wanted) > 1:
        with ThreadPoolExecutor(max_workers=min(len(wanted), 5)) as pool:
            outcomes = list(pool.map(_guarded, wanted))
    else:
        outcomes = [_guarded(wanted[0])]
    total = 0
    for src, ok, outcome in outcomes:
        if not ok:
            results[src] = {"items": [], "result_count": 0}
            errors[src] = str(outcome)[:300]
        else:
            results[src] = outcome
            total += outcome.get("result_count", 0)
    return {"query": query, "sources_queried": wanted, "results": results,
            "errors": errors, "result_count": total}


# ---------------------------------------------------------------- v2.3 prompts

@mcp.prompt(title="Triage inbox")
def triage_inbox(time_window: str, max_items: int = 25) -> str:
    """Rank unread mail into act/waiting/fyi with draft next actions."""
    return (
        f"Rank the user's unread mail from the last {time_window} into three buckets: "
        "act (needs a reply or decision), waiting (blocked on someone else), fyi (no action). "
        f"Steps: 1) call google_gmail_search with query like 'is:unread newer_than:{time_window}' "
        f"and max_results={max_items}; 2) call google_gmail_thread_get per candidate for context; "
        "3) for act items propose the reply inline and stage follow-ups with google_tasks_create "
        "or google_calendar_create (stage only, never commit without the user reviewing). "
        "Output: one line per mail (sender, subject, bucket, one-line why) then proposed next actions."
    )


@mcp.prompt(title="Prep meeting brief")
def prep_meeting_brief(event_id: str = "", query: str = "") -> str:
    """Build a brief for one meeting: attendees, context threads, related files."""
    return (
        "Build a meeting brief. Steps: 1) get the event with google_calendar_get(event_id="
        f"{event_id!r}) or find it via google_calendar_list with q={query!r}; 2) resolve each "
        "attendee with google_people_search_contacts; 3) pull context with google_gmail_search "
        "'from:<attendee>' and google_drive_search on the meeting topic; 4) check conflicts with "
        "google_calendar_freebusy around the event. Output: attendees + roles, 3-5 context bullets "
        "with sources, open questions, suggested prep. Do not stage or commit anything."
    )


@mcp.prompt(title="Summarize thread")
def summarize_thread(thread_id: str, detail: str = "short") -> str:
    """Summarize one Gmail thread with decisions and open questions."""
    return (
        f"Summarize Gmail thread {thread_id} at detail level {detail} (short = 5 lines max, "
        "full = per-participant positions). Steps: 1) call google_gmail_thread_get for structure; "
        "2) call google_gmail_get only for messages whose snippet is insufficient; 3) report "
        "decisions made, open questions, and who owes what to whom. Read-only: change nothing."
    )


@mcp.prompt(title="Find anything")
def find_anything(query: str, surfaces: str = "all") -> str:
    """Fan one query out across Gmail, Drive, Calendar, and Contacts, then merge hits."""
    return (
        f"Find everything about {query!r} (surfaces: {surfaces}). Steps: call google_universal_search "
        "with the query (restrict sources if surfaces names any), or fan out manually with "
        "google_gmail_search, google_drive_search, google_calendar_list(q=...), and "
        "google_people_search_contacts in parallel when a source needs special args. Merge by ID, "
        "rank by recency, cite which surface each hit came from. Read-only."
    )


# ---------------------------------------------------------------- v2.4 additions

_DOCS_WRITES = ("insertText", "deleteContentRange", "replaceAllText", "updateTextStyle")
_SLIDES_WRITES = ("createSlide", "insertText", "deleteText", "deleteObject", "replaceAllText")


def _utf16_units(text: str) -> int:
    """Docs/Slides indices are UTF-16 code units; Python len() lies on emoji/CJK."""
    return len(text.encode("utf-16-le")) // 2


def _short(text: str, n: int = 40) -> str:
    text = text or ""
    return text if len(text) <= n else text[:n] + "…"


def _summarize_docs_request(req: dict, tab_ends: dict, default_tab) -> tuple:
    """One human line + (chars_added, chars_removed, destructive) per Docs request."""
    kind = next(iter(req), "?")
    p = req.get(kind, {}) if isinstance(req, dict) else {}
    tab = ((p.get("location") or p.get("range") or {}).get("tabId")
           if isinstance(p, dict) else None)
    end_index = tab_ends.get(tab, tab_ends.get(default_tab, 1))
    if kind == "insertText":
        loc = p.get("location", {})
        idx = loc.get("index", "end")
        if not isinstance(idx, int) or not 1 <= idx <= max(end_index - 1, 1):
            raise RuntimeError(f"insertText index {idx!r} out of body bounds 1..{end_index - 1}.")
        return (f"insert {_utf16_units(p.get('text', ''))} chars at index {idx} "
                f"'{_short(p.get('text', ''))}'",
                _utf16_units(p.get("text", "")), 0, False)
    if kind == "deleteContentRange":
        r = p.get("range", {})
        s, e = r.get("startIndex"), r.get("endIndex")
        if not isinstance(s, int) or not isinstance(e, int) or not 1 <= s < e <= end_index:
            raise RuntimeError(f"deleteContentRange [{s!r},{e!r}] out of bounds 1..{end_index}.")
        return (f"delete chars {s}-{e} ({e - s} units)", 0, e - s, True)
    if kind == "replaceAllText":
        find = ((p.get("containsText") or {}).get("text") or "")
        if not find.strip():
            raise RuntimeError("replaceAllText with empty find text would rewrite the whole doc; refused.")
        return (f"replace all '{_short(find)}' with '{_short(p.get('replaceText', ''))}' "
                f"(matchCase={(p.get('containsText') or {}).get('matchCase', False)})",
                _utf16_units(p.get("replaceText", "")), 0, True)
    if kind == "updateTextStyle":
        r = p.get("range", {})
        if not p.get("fields"):
            raise RuntimeError("updateTextStyle needs a fields mask (e.g. 'bold,italic').")
        return (f"restyle chars {r.get('startIndex')}-{r.get('endIndex')}: {p.get('fields')}",
                0, 0, False)
    raise RuntimeError(f"Unsupported Docs request '{kind}'; allowlist: {', '.join(_DOCS_WRITES)}.")


def _summarize_slides_request(req: dict, ctx: dict) -> tuple:
    """One human line + (chars_added, chars_removed, destructive) per Slides request."""
    kind = next(iter(req), "?")
    p = req.get(kind, {}) if isinstance(req, dict) else {}
    if kind == "createSlide":
        idx = p.get("insertionIndex", ctx["slide_count"])
        if not isinstance(idx, int) or not 0 <= idx <= ctx["slide_count"]:
            raise RuntimeError(f"createSlide insertionIndex {idx!r} out of 0..{ctx['slide_count']}.")
        layout = ((p.get("slideLayoutReference") or {}).get("predefinedLayout")
                  or p.get("slideLayoutReference", {}).get("layoutId", "BLANK"))
        return (f"new slide at index {idx}, layout {layout}", 0, 0, False)
    if kind in ("insertText", "deleteText"):
        oid = p.get("objectId", "")
        if oid not in ctx["objects"]:
            raise RuntimeError(f"{kind} target {oid!r} not found in this presentation.")
        if kind == "insertText":
            return (f"insert {_utf16_units(p.get('text', ''))} chars into {oid} "
                    f"({_short(ctx['objects'][oid]) or 'object'})", _utf16_units(p.get("text", "")), 0, False)
        return (f"delete text in {oid}", 0, 0, True)
    if kind == "deleteObject":
        oid = p.get("objectId", "")
        if oid not in ctx["objects"] and oid not in ctx["slides"]:
            raise RuntimeError(f"deleteObject target {oid!r} is neither a slide nor an element.")
        label = ctx["objects"].get(oid, f"slide {ctx['slides'].get(oid, '?')}")
        return (f"delete {oid} (was: {_short(label)})", 0, 0, True)
    if kind == "replaceAllText":
        find = ((p.get("containsText") or {}).get("text") or "")
        if not find.strip():
            raise RuntimeError("replaceAllText with empty find text would rewrite the deck; refused.")
        pages = p.get("pageObjectIds") or []
        if not pages and not ctx.get("deck_wide"):
            raise RuntimeError("replaceAllText without pageObjectIds hits the whole deck; "
                               "scope it or re-stage with deck_wide_acknowledged=True.")
        for pg in pages:
            if pg not in ctx["slides"]:
                raise RuntimeError(f"replaceAllText page {pg!r} is not a slide of this deck.")
        scope = f"{len(pages)} slide(s)" if pages else "whole deck (acknowledged)"
        return (f"replace all '{_short(find)}' with '{_short(p.get('replaceText', ''))}' "
                f"across {scope}", _utf16_units(p.get("replaceText", "")), 0, True)
    raise RuntimeError(f"Unsupported Slides request '{kind}'; allowlist: {', '.join(_SLIDES_WRITES)}.")


@mcp.tool(title='Update Doc (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_docs_update(document_id: str, requests: list, destructive_acknowledged: bool = False) -> dict:
    """STAGED write: apply up to 50 structural edits to a Google Doc in one batch
    (insertText, deleteContentRange, replaceAllText, updateTextStyle). requests use
    UTF-16 indices; read the doc first for offsets. Deletes/replaces need
    destructive_acknowledged=True. Returns a per-request preview + operation_id;
    apply with google_write_commit. Refuses to commit if the doc changed since staging.
    NOTE: the batch applies sequentially, not atomically: a late failure can leave
    early requests applied. Keep batches small and single-intent."""
    if not isinstance(requests, list) or not requests:
        raise RuntimeError("requests must be a non-empty list.")
    if len(requests) > _BATCH_MAX_REQUESTS:
        raise RuntimeError(f"{len(requests)} requests exceeds the {_BATCH_MAX_REQUESTS} cap; split the batch.")
    total_chars = sum(_utf16_units(json.dumps(r, ensure_ascii=False)) for r in requests)
    if total_chars > _BATCH_MAX_CHARS:
        raise RuntimeError(f"Batch text volume {total_chars} exceeds {_BATCH_MAX_CHARS}; split the batch.")
    for req in requests:
        if not isinstance(req, dict) or len(req) != 1:
            raise RuntimeError("Each request must be a single-key object like "
                               "{'insertText': {...}}.")
        if next(iter(req)) not in _DOCS_WRITES:
            raise RuntimeError(f"Unsupported Docs request '{next(iter(req))}'; allowlist: "
                               f"{', '.join(_DOCS_WRITES)}.")
    try:
        doc = _exec(_svc("docs", "v1").documents().get(
            documentId=document_id,
            fields="title,revisionId,tabs(tabProperties(tabId,title),"
                   "documentTab(body(content(startIndex,endIndex))))"), kind="read")
    except Exception as exc:
        raise RuntimeError(f"Document {document_id} not accessible: {exc}") from exc
    # Tabs and legacy body cannot mix in one mask: tabs first, body fallback.
    tab_ends: dict = {}
    for t in doc.get("tabs", []):
        tid = (t.get("tabProperties") or {}).get("tabId")
        segs = ((t.get("documentTab") or {}).get("body") or {}).get("content", [])
        if segs:
            tab_ends[tid] = segs[-1].get("endIndex", 1)
    if not tab_ends:
        legacy = _exec(_svc("docs", "v1").documents().get(
            documentId=document_id,
            fields="title,revisionId,body(content(startIndex,endIndex))"), kind="read")
        content = legacy.get("body", {}).get("content", [])
        tab_ends[None] = content[-1].get("endIndex", 1) if content else 1
        doc = legacy
    default_tab = next(iter(tab_ends))
    base_revision = doc.get("revisionId")
    for req in requests:
        for loc_key in ("location", "range"):
            tab = ((req.get(next(iter(req)), {}) or {}).get(loc_key, {}) or {}).get("tabId")
            if tab is not None and tab not in tab_ends:
                raise RuntimeError(f"tabId {tab!r} not in this document.")
    summaries: list = []
    added = removed = 0
    destructive = False
    for i, req in enumerate(requests):
        summary, a, r, d = _summarize_docs_request(req, tab_ends, default_tab)
        summaries.append({"i": i, "summary": summary,
                          "chars_added": a, "chars_removed": r})
        added += a
        removed += r
        destructive = destructive or d
    if destructive and not destructive_acknowledged:
        raise RuntimeError("Batch deletes or replaces text; re-stage with destructive_acknowledged=True.")

    def apply():
        d = _svc("docs", "v1")
        return _exec(d.documents().batchUpdate(
            documentId=document_id,
            body={"requests": requests,
                  "writeControl": {"requiredRevisionId": base_revision}}),
            kind="commit", timeout=_WRITE_TIMEOUT)

    def revalidate():
        cur = _exec(_svc("docs", "v1").documents().get(
            documentId=document_id, fields="revisionId"), kind="revalidate")
        if cur.get("revisionId") != base_revision:
            raise RuntimeError("Document changed since staging. Re-stage.")

    return _stage("google_docs_update", {"document_id": document_id, "requests": requests},
                  apply, ["document exists", f"{len(requests)} requests within caps",
                          "indices inside body bounds",
                          "sequential batch: keep small, single-intent (non-atomic)"],
                  {"document_id": document_id, "title": doc.get("title", ""),
                   "base_revision": (base_revision or "")[:8],
                   "request_count": len(requests), "summaries": summaries,
                   "totals": {"chars_added": added, "chars_removed": removed,
                              "destructive": destructive}}, revalidate)


@mcp.tool(title='Update Presentation (staged)', annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False, openWorldHint=True))
def google_slides_update(presentation_id: str, requests: list,
                         destructive_acknowledged: bool = False,
                         deck_wide_acknowledged: bool = False) -> dict:
    """STAGED write: apply up to 50 structural edits to Google Slides in one batch
    (createSlide, insertText, deleteText, deleteObject, replaceAllText). Target IDs
    come from google_slides_get elements. Deletes need destructive_acknowledged=True;
    deck-wide replace needs deck_wide_acknowledged=True (else scope pageObjectIds).
    Returns a per-request preview + operation_id; apply with google_write_commit.
    Refuses to commit if the deck changed since staging. NOTE: sequential, not
    atomic: a late failure can leave early requests applied. Keep batches small."""
    if not isinstance(requests, list) or not requests:
        raise RuntimeError("requests must be a non-empty list.")
    if len(requests) > _BATCH_MAX_REQUESTS:
        raise RuntimeError(f"{len(requests)} requests exceeds the {_BATCH_MAX_REQUESTS} cap; split the batch.")
    total_chars = sum(_utf16_units(json.dumps(r, ensure_ascii=False)) for r in requests)
    if total_chars > _BATCH_MAX_CHARS:
        raise RuntimeError(f"Batch text volume {total_chars} exceeds {_BATCH_MAX_CHARS}; split the batch.")
    for req in requests:
        if not isinstance(req, dict) or len(req) != 1:
            raise RuntimeError("Each request must be a single-key object like "
                               "{'createSlide': {...}}.")
        if next(iter(req)) not in _SLIDES_WRITES:
            raise RuntimeError(f"Unsupported Slides request '{next(iter(req))}'; allowlist: "
                               f"{', '.join(_SLIDES_WRITES)}.")
    try:
        pres = _exec(_svc("slides", "v1").presentations().get(
            presentationId=presentation_id,
            fields="title,revisionId,slides(objectId,pageElements(objectId))"), kind="read")
    except Exception as exc:
        raise RuntimeError(f"Presentation {presentation_id} not accessible: {exc}") from exc
    slides = pres.get("slides", [])
    ctx = {"slide_count": len(slides), "deck_wide": deck_wide_acknowledged,
           "slides": {sl.get("objectId"): n for n, sl in enumerate(slides)},
           "objects": {el.get("objectId"): (el.get("title") or el.get("description") or "")
                       for sl in slides for el in sl.get("pageElements", [])}}
    base_revision = pres.get("revisionId")
    summaries = []
    added = removed = 0
    destructive = False
    for i, req in enumerate(requests):
        summary, a, r, d = _summarize_slides_request(req, ctx)
        summaries.append({"i": i, "summary": summary,
                          "chars_added": a, "chars_removed": r})
        added += a
        removed += r
        destructive = destructive or d
    if destructive and not destructive_acknowledged:
        raise RuntimeError("Batch deletes text/objects; re-stage with destructive_acknowledged=True.")

    def apply():
        s = _svc("slides", "v1")
        return _exec(s.presentations().batchUpdate(
            presentationId=presentation_id,
            body={"requests": requests,
                  "writeControl": {"requiredRevisionId": base_revision}}),
            kind="commit", timeout=_WRITE_TIMEOUT)

    def revalidate():
        cur = _exec(_svc("slides", "v1").presentations().get(
            presentationId=presentation_id, fields="revisionId"), kind="revalidate")
        if cur.get("revisionId") != base_revision:
            raise RuntimeError("Presentation changed since staging. Re-stage.")

    return _stage("google_slides_update", {"presentation_id": presentation_id,
                                           "requests": requests},
                  apply, ["presentation exists", f"{len(requests)} requests within caps",
                          "all target IDs verified at stage",
                          "sequential batch: keep small, single-intent (non-atomic)"],
                  {"presentation_id": presentation_id, "title": pres.get("title", ""),
                   "base_revision": (base_revision or "")[:8],
                   "slide_count": len(slides), "request_count": len(requests),
                   "summaries": summaries,
                   "totals": {"chars_added": added, "chars_removed": removed,
                              "destructive": destructive}}, revalidate)


def main() -> None:
    mcp.run()


if __name__ == "__main__":
    main()
