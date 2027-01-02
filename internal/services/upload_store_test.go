package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/googleapi"
)

func TestUploadStoreLifecycleAndIsolation(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	store := NewUploadStore(dir)
	store.now = func() time.Time { return now }
	store.maxFile = 1024
	store.maxSpool = 2048

	payload := []byte("hello remote upload bytes")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	meta, err := store.Ingest(context.Background(), "daemon:alice", `C:\Users\Carl\report.pdf`, shaHex, int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Ingest failed: %v", err)
	}
	if meta.Name != "report.pdf" {
		t.Fatalf("expected sanitized basename report.pdf, got %q", meta.Name)
	}
	if meta.Size != int64(len(payload)) || meta.SHA256 != shaHex {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Wrong owner cannot inspect, bind, or open.
	if _, err := store.Inspect(meta.ID, "daemon:bob"); err == nil {
		t.Fatal("expected different owner inspect to fail")
	}
	if err := store.Bind(meta.ID, "daemon:bob", "op-1"); err == nil {
		t.Fatal("expected different owner bind to fail")
	}

	// Bind to op-1, then verify duplicate bind to op-2 fails and DeleteForOperation(op-2) preserves op-1's blob.
	if err := store.Bind(meta.ID, "daemon:alice", "op-1"); err != nil {
		t.Fatalf("Bind op-1 failed: %v", err)
	}
	if err := store.Bind(meta.ID, "daemon:alice", "op-2"); err == nil {
		t.Fatal("expected duplicate bind to op-2 to fail")
	}
	store.DeleteForOperation(meta.ID, "op-2")
	src, _, err := store.Open(meta.ID, "daemon:alice", shaHex, int64(len(payload)))
	if err != nil {
		t.Fatalf("expected op-1 blob to survive rejected op-2 cleanup: %v", err)
	}
	_ = src.file.Close()

	// SHA-256 mismatch at open fails closed.
	if _, _, err := store.Open(meta.ID, "daemon:alice", strings.Repeat("0", 64), int64(len(payload))); err == nil {
		t.Fatal("expected Open with wrong expected SHA-256 to fail")
	}

	// Reconcile keeps bound active ops, removes orphaned bound ops and expired unbound ops.
	unbound, err := store.Ingest(context.Background(), "daemon:alice", "temp.txt", "", 4, bytes.NewReader([]byte("test")))
	if err != nil {
		t.Fatalf("Ingest unbound failed: %v", err)
	}
	now = now.Add(20 * time.Minute)
	store.Reconcile(map[string]struct{}{"op-1": {}})
	if _, err := store.Inspect(unbound.ID, "daemon:alice"); err == nil {
		t.Fatal("expected expired unbound blob to be purged")
	}
	if _, err := store.Inspect(meta.ID, "daemon:alice"); err != nil {
		t.Fatalf("expected active bound blob to survive reconcile: %v", err)
	}

	// DeleteForOperation with owning op removes it.
	store.DeleteForOperation(meta.ID, "op-1")
	if _, err := store.Inspect(meta.ID, "daemon:alice"); err == nil {
		t.Fatal("expected blob deleted after owning op removal")
	}
}

func TestUploadStoreLimitsAndChecksumRejection(t *testing.T) {
	store := NewUploadStore(t.TempDir())
	store.maxFile = 10
	store.maxSpool = 12

	if _, err := store.Ingest(context.Background(), "daemon:alice", "big.bin", "", 11, bytes.NewReader(make([]byte, 11))); err == nil {
		t.Fatal("expected file exceeding maxFile to fail")
	}
	if _, err := store.Ingest(context.Background(), "daemon:alice", "bad.bin", strings.Repeat("a", 64), 4, bytes.NewReader([]byte("abcd"))); err == nil {
		t.Fatal("expected SHA-256 mismatch to fail")
	}
	if _, err := store.Ingest(context.Background(), "daemon:alice", "ok1.bin", "", 8, bytes.NewReader(make([]byte, 8))); err != nil {
		t.Fatalf("first ingest failed: %v", err)
	}
	if _, err := store.Ingest(context.Background(), "daemon:alice", "ok2.bin", "", 8, bytes.NewReader(make([]byte, 8))); err == nil {
		t.Fatal("expected spool quota overflow to fail")
	}
}

func TestUploadValidationRejectsMixedSlashUNC(t *testing.T) {
	d := New(nil)
	for _, root := range []string{"", t.TempDir()} {
		t.Setenv("GOOGLE_UPLOAD_ROOT", root)
		for _, candidate := range []string{`\\127.0.0.1\C$\Windows\win.ini`, `//127.0.0.1/C$/Windows/win.ini`, `\/127.0.0.1/C$/Windows/win.ini`, `/\127.0.0.1\C$\Windows\win.ini`} {
			if _, _, _, _, err := d.openValidatedUploadFile(candidate); err == nil || !strings.Contains(err.Error(), "UNC") {
				t.Fatalf("root=%q path=%q: expected UNC rejection, got %v", root, candidate, err)
			}
		}
	}
}

func TestHostedMutationArgsIgnoresInternalStagedKeys(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"google_calendar_delete", map[string]any{"calendar_id": "primary", "event_id": "e1", "__staged_snapshot_hash": "abc"}},
		{"google_calendar_patch", map[string]any{"calendar_id": "primary", "event_id": "e1", "summary": "New", "__staged_snapshot_hash": "abc"}},
		{"google_calendar_respond", map[string]any{"calendar_id": "primary", "event_id": "e1", "response": "accepted", "__staged_snapshot_hash": "abc"}},
		{"google_tasks_delete", map[string]any{"tasklist_id": "tl1", "task_id": "t1", "__staged_snapshot_hash": "abc"}},
		{"google_drive_comment_reply", map[string]any{"file_id": "f1", "comment_id": "c1", "content": "ok", "__staged_file_snapshot_hash": "abc"}},
		{"google_sheets_insert_dimension", map[string]any{"spreadsheet_id": "s1", "sheet_id": 0, "dimension": "ROWS", "start_index": 1, "end_index": 2, "__staged_snapshot_hash": "abc"}},
	}
	for _, tc := range cases {
		if _, ok := hostedMutationArgs(tc.tool, tc.args); !ok {
			t.Fatalf("hostedMutationArgs(%s) rejected internal __staged_* key", tc.tool)
		}
	}
}

func TestBuildRehydratedRevalidatorFailsClosedWithoutBaseline(t *testing.T) {
	d := New(googleapi.New(nil))
	if _, _, err := d.BuildRehydratedRevalidator(context.Background(), "google_calendar_delete", map[string]any{"calendar_id": "primary", "event_id": "e1"}); err == nil {
		t.Fatal("expected missing baseline to fail closed on rehydration")
	}
	if _, _, err := d.BuildRehydratedRevalidator(context.Background(), "google_drive_trash", map[string]any{"file_id": "f1"}); err == nil {
		t.Fatal("expected missing Drive baseline to fail closed on rehydration")
	}
}
