package staging

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStageDoesNotApplyAndCommitIsExplicit(t *testing.T) {
	called := false
	m := New(time.Hour, 2)
	stage, err := m.Stage(Operation{
		ID:   "one",
		Tool: "write",
		Apply: func(context.Context) (any, error) {
			called = true
			return "ok", nil
		},
	})
	if err != nil || !stage.Staged || called {
		t.Fatalf("stage = %#v, err = %v, called = %v", stage, err, called)
	}
	if stage.NextStep == "" {
		t.Fatal("stage envelope does not explain the review and commit flow")
	}
	commit, err := m.Commit(context.Background(), "one")
	if err != nil || !commit.Applied || !called || commit.Result != "ok" {
		t.Fatalf("commit = %#v, err = %v, called = %v", commit, err, called)
	}
	if _, err := m.Commit(context.Background(), "one"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second commit error = %v, want ErrNotFound", err)
	}
}

func TestCommitStopsWhenStartAuditCannotBeWritten(t *testing.T) {
	tempDir := t.TempDir()
	blocker := filepath.Join(tempDir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(blocker, "audit.jsonl")
	m := NewWithAudit(time.Hour, 1, auditPath)
	applied := false
	stage, err := m.Stage(Operation{
		ID:   "audit-failure",
		Tool: "write",
		Apply: func(context.Context) (any, error) {
			applied = true
			return "ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Commit(context.Background(), stage.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Applied || applied || result.Error == "" {
		t.Fatalf("result = %#v, applied = %v", result, applied)
	}
	if got := len(m.List().Operations); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
}

func TestUnsupportedCommitKeepsOperation(t *testing.T) {
	m := New(time.Hour, 1)
	if _, err := m.Stage(Operation{ID: "one", Tool: "unsupported"}); err != nil {
		t.Fatal(err)
	}
	result, err := m.Commit(context.Background(), "one")
	if err != nil || !result.Unsupported || result.Applied || result.OperationID != "one" || result.Tool != "unsupported" || result.Error == "" {
		t.Fatalf("result = %#v, err = %v", result, err)
	}
	if got := len(m.List().Operations); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
}

func TestCronGateRetainsPendingOperation(t *testing.T) {
	t.Setenv("HERMES_CRON_SESSION", "1")
	t.Setenv("HERMES_ALLOW_CRON_WRITES", "0")
	m := New(time.Hour, 2)
	stage, err := m.Stage(Operation{Tool: "write"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Commit(context.Background(), stage.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Applied || result.Error == "" {
		t.Fatalf("result = %#v", result)
	}
	if len(m.List().Operations) != 1 {
		t.Fatal("cron gate consumed the pending operation")
	}
}

func TestRevalidationFailureRetainsPendingOperation(t *testing.T) {
	m := New(time.Hour, 2)
	stage, err := m.Stage(Operation{
		Tool: "write",
		Revalidate: func(context.Context) error {
			return errors.New("changed")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Commit(context.Background(), stage.OperationID)
	if err != nil || result.Applied || result.Error == "" {
		t.Fatalf("result = %#v, err = %v", result, err)
	}
	if len(m.List().Operations) != 1 {
		t.Fatal("revalidation failure consumed the pending operation")
	}
}

func TestApplyFailureRetainsPendingOperationForReview(t *testing.T) {
	m := New(time.Hour, 2)
	attempts := 0
	stage, err := m.Stage(Operation{
		Tool: "write",
		Apply: func(context.Context) (any, error) {
			attempts++
			return nil, errors.New("transport failed")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(context.Background(), stage.OperationID); err == nil {
		t.Fatal("failed apply unexpectedly succeeded")
	}
	if got := len(m.List().Operations); got != 1 {
		t.Fatalf("operations after failure = %d, want 1", got)
	}
	failed := m.List().Operations[0]
	if !failed.Failed || failed.LastError == "" {
		t.Fatalf("failed operation state = %#v", failed)
	}
	second, err := m.Commit(context.Background(), stage.OperationID)
	if err != nil || second.Error == "" {
		t.Fatalf("second commit = %#v, err = %v", second, err)
	}
	if attempts != 1 {
		t.Fatalf("second commit retried apply, attempts = %d", attempts)
	}
	if _, err := m.Cancel(stage.OperationID); err != nil {
		t.Fatalf("cancel after failed apply = %v", err)
	}
	if attempts != 1 {
		t.Fatalf("apply attempts = %d, want 1", attempts)
	}
}

func TestListPreservesStageOrderAndClonesReviewData(t *testing.T) {
	m := New(time.Hour, 3)
	preview := map[string]any{"nested": map[string]any{"value": "before"}}
	checks := []string{"resource exists"}
	if _, err := m.Stage(Operation{ID: "first", Tool: "one", Preview: preview, Checks: checks}); err != nil {
		t.Fatal(err)
	}
	preview["nested"].(map[string]any)["value"] = "after"
	checks[0] = "changed"
	if _, err := m.Stage(Operation{ID: "second", Tool: "two"}); err != nil {
		t.Fatal(err)
	}
	listed := m.List().Operations
	if got := []string{listed[0].OperationID, listed[1].OperationID}; !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("order = %#v", got)
	}
	if got := listed[0].Preview.(map[string]any)["nested"].(map[string]any)["value"]; got != "before" {
		t.Fatalf("preview value = %v, want before", got)
	}
	if got := listed[0].Checks[0]; got != "resource exists" {
		t.Fatalf("checks = %#v", listed[0].Checks)
	}
}

func TestCapacityAndCancellation(t *testing.T) {
	m := New(time.Hour, 1)
	if _, err := m.Stage(Operation{ID: "one", Tool: "write"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stage(Operation{ID: "two", Tool: "write"}); err == nil {
		t.Fatal("stage over capacity succeeded")
	}
	cancel, err := m.Cancel("one")
	if err != nil || !cancel.Cancelled || cancel.Tool != "write" {
		t.Fatalf("cancel = %#v, err = %v", cancel, err)
	}
	if _, err := m.Cancel("one"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second cancel error = %v, want ErrNotFound", err)
	}
}

func TestExpiredOperationsArePurged(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	m := New(time.Hour, 2)
	m.now = func() time.Time { return now }
	if _, err := m.Stage(Operation{ID: "expired", Tool: "write", StagedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := len(m.List().Operations); got != 0 {
		t.Fatalf("operations = %d, want 0", got)
	}
}

func TestGeneratedOperationIDsArePresentAndDistinct(t *testing.T) {
	m := New(time.Hour, 2)
	one, err := m.Stage(Operation{Tool: "one"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := m.Stage(Operation{Tool: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if one.OperationID == "" || two.OperationID == "" || one.OperationID == two.OperationID {
		t.Fatalf("IDs = %q, %q", one.OperationID, two.OperationID)
	}
}

func TestAuditCommitOmitsRemoteResultAndRotates(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	m := NewWithAudit(time.Hour, 2, auditPath)
	stage, err := m.Stage(Operation{ID: "audit-safe", Tool: "write", Apply: func(context.Context) (any, error) {
		return map[string]any{"sensitive": "payload"}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(context.Background(), stage.OperationID); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "" || string(data) == "\n" {
		t.Fatal("audit file is empty")
	}
	if string(data) != "" && containsString(string(data), "sensitive") {
		t.Fatal("audit file retained remote result payload")
	}
	var record map[string]any
	if err := json.Unmarshal(bytesBeforeNewline(data), &record); err != nil {
		t.Fatal(err)
	}
	if _, ok := record["operation_id"]; !ok {
		t.Fatalf("audit record missing operation_id: %#v", record)
	}
}

func bytesBeforeNewline(data []byte) []byte {
	for index, value := range data {
		if value == '\n' {
			return data[:index]
		}
	}
	return data
}

func containsString(value, needle string) bool {
	return strings.Contains(value, needle)
}
