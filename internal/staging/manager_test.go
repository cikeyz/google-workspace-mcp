package staging

import (
	"bytes"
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
	if strings.Contains(string(data), "sensitive") {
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

func TestDurableStateRestoresPendingOperation(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	m := NewWithAuditAndStore(time.Hour, 2, audit, store)
	stage, err := m.Stage(Operation{ID: "persisted", Tool: "write", Args: map[string]any{"file_id": "f1"}, Preview: map[string]any{"name": "draft"}})
	if err != nil {
		t.Fatal(err)
	}
	if stage.OperationID != "persisted" {
		t.Fatalf("stage id = %q", stage.OperationID)
	}
	restored := NewWithAuditAndStore(time.Hour, 2, audit, store)
	listed := restored.List().Operations
	if len(listed) != 1 || listed[0].OperationID != "persisted" || listed[0].Tool != "write" {
		t.Fatalf("restored operations = %#v", listed)
	}
	if got := listed[0].Preview.(map[string]any)["name"]; got != "draft" {
		t.Fatalf("restored preview = %v", got)
	}
}

func TestRehydratorRestoresApplyAfterRestart(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	first := NewWithAuditAndStore(time.Hour, 2, audit, store)
	stage, err := first.Stage(Operation{ID: "rehydrate", Tool: "write", Args: map[string]any{"value": "ok"}})
	if err != nil {
		t.Fatal(err)
	}
	second := NewWithAuditAndStore(time.Hour, 2, audit, store)
	called := false
	second.SetRehydrator(func(_ context.Context, op Operation) (func(context.Context) (any, error), func(context.Context) error, error) {
		if op.Tool != "write" || op.Args["value"] != "ok" {
			t.Fatalf("rehydrated operation = %#v", op)
		}
		return func(context.Context) (any, error) { called = true; return "restored", nil }, nil, nil
	})
	result, err := second.Commit(context.Background(), stage.OperationID)
	if err != nil || !result.Applied || result.Result != "restored" || !called {
		t.Fatalf("rehydrated commit = %#v, err = %v, called = %v", result, err, called)
	}
}

func TestRestartMarksInFlightCommitAsUnknown(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	state := persistedState{
		Version: 1,
		Operations: []persistedRecord{{
			ID:         "in-flight",
			Tool:       "google_drive_update",
			StagedAt:   time.Now().UTC(),
			Committing: true,
		}},
		Order: []string{"in-flight"},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewWithAuditAndStore(time.Hour, 2, audit, store)
	listed := m.List().Operations
	if len(listed) != 1 || !listed[0].Unknown || !listed[0].Failed {
		t.Fatalf("restored in-flight operation = %#v", listed)
	}
	if !strings.Contains(listed[0].LastError, "process restarted") {
		t.Fatalf("unknown outcome reason = %q", listed[0].LastError)
	}
	result, commitErr := m.Commit(context.Background(), "in-flight")
	if commitErr != nil || result.Applied || !result.UnknownOutcome || !strings.Contains(result.Error, "outcome is unknown") {
		t.Fatalf("unknown commit = %#v, err = %v", result, commitErr)
	}
}

func TestCommitPersistsInFlightMarkerBeforeApply(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	m := NewWithAuditAndStore(time.Hour, 2, audit, store)
	var restored ListEnvelope
	stage, err := m.Stage(Operation{Tool: "write", Apply: func(context.Context) (any, error) {
		restarted := NewWithAuditAndStore(time.Hour, 2, audit, store)
		restored = restarted.List()
		return "ok", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Commit(context.Background(), stage.OperationID)
	if err != nil || !result.Applied {
		t.Fatalf("commit = %#v, err = %v", result, err)
	}
	if len(restored.Operations) != 1 || !restored.Operations[0].Unknown {
		t.Fatalf("in-flight state observed during apply = %#v", restored)
	}
}

func TestApprovalModesGateExpectedOperations(t *testing.T) {
	strict := New(time.Hour, 2)
	strict.SetApprovalPolicy(ApprovalPolicy{Mode: ApprovalStrict})
	stage, err := strict.Stage(Operation{Tool: "write", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	result, err := strict.Commit(context.Background(), stage.OperationID)
	if err != nil || !result.ApprovalRequired || result.Applied {
		t.Fatalf("strict commit = %#v, err = %v", result, err)
	}
	if _, err := strict.Approve(stage.OperationID, ""); err != nil {
		t.Fatal(err)
	}
	result, err = strict.Commit(context.Background(), stage.OperationID)
	if err != nil || !result.Applied {
		t.Fatalf("approved commit = %#v, err = %v", result, err)
	}

	risk := New(time.Hour, 2)
	risk.SetApprovalPolicy(ApprovalPolicy{Mode: ApprovalRiskBased, HighRiskTools: map[string]bool{"danger": true}})
	high, err := risk.Stage(Operation{Tool: "danger", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	result, err = risk.Commit(context.Background(), high.OperationID)
	if err != nil || !result.ApprovalRequired {
		t.Fatalf("risk commit = %#v, err = %v", result, err)
	}
}

func TestCommitAuditPreservesApprovalAndUnknownOutcomeMetadata(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	m := NewWithAudit(time.Hour, 2, audit)
	stage, err := m.Stage(Operation{Tool: "write", Apply: func(context.Context) (any, error) {
		return nil, ErrUnknownOutcome
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Commit(context.Background(), stage.OperationID)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("commit error = %v", err)
	}
	data, readErr := os.ReadFile(audit)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Contains(data, []byte(`"unknown_outcome":true`)) {
		t.Fatalf("audit did not preserve unknown outcome: %s", data)
	}
}

func TestIdempotencyKeyReusesExistingOperation(t *testing.T) {
	m := New(time.Hour, 2)
	first, err := m.Stage(Operation{Tool: "write", IdempotencyKey: "same-key"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Stage(Operation{Tool: "write", IdempotencyKey: "same-key"})
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate error = %v", err)
	}
	if second.OperationID != first.OperationID {
		t.Fatalf("duplicate id = %q, want %q", second.OperationID, first.OperationID)
	}
}

func TestCompletedIdempotencyKeyPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	first := NewWithAuditAndStore(time.Hour, 2, audit, store)
	stage, err := first.Stage(Operation{ID: "completed-key", Tool: "write", IdempotencyKey: "once", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Commit(context.Background(), stage.OperationID); err != nil {
		t.Fatal(err)
	}
	second := NewWithAuditAndStore(time.Hour, 2, audit, store)
	if _, err := second.Stage(Operation{Tool: "write", IdempotencyKey: "once"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("reused completed key error = %v", err)
	}
}

func TestCancelledIdempotencyKeyCanBeReused(t *testing.T) {
	m := New(time.Hour, 2)
	first, err := m.Stage(Operation{ID: "cancelled-key", Tool: "write", IdempotencyKey: "reusable"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Cancel(first.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stage(Operation{ID: "reused-key", Tool: "write", IdempotencyKey: "reusable"}); err != nil {
		t.Fatalf("reusing cancelled key = %v", err)
	}
}

func TestCompletedIdempotencyKeysExpireWithTTL(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	m := New(time.Hour, 2)
	now := base
	m.now = func() time.Time { return now }
	stage, err := m.Stage(Operation{ID: "ttl-key", Tool: "write", IdempotencyKey: "expires", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(context.Background(), stage.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stage(Operation{Tool: "write", IdempotencyKey: "expires"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("immediate reuse error = %v", err)
	}
	now = base.Add(time.Hour)
	if _, err := m.Stage(Operation{Tool: "write", IdempotencyKey: "expires"}); err != nil {
		t.Fatalf("reuse after TTL = %v", err)
	}
}

func TestSuccessfulApplyWithPersistenceFailureIsRetainedAsUnknown(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	m := NewWithAuditAndStore(time.Hour, 2, audit, store)
	failedStore := filepath.Join(dir, "state-directory")
	if err := os.Mkdir(failedStore, 0o700); err != nil {
		t.Fatal(err)
	}
	applyCalls := 0
	stage, err := m.Stage(Operation{Tool: "write", Apply: func(context.Context) (any, error) {
		applyCalls++
		m.storePath = failedStore
		return "applied", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, commitErr := m.Commit(context.Background(), stage.OperationID)
	if commitErr == nil || !result.UnknownOutcome || result.Applied {
		t.Fatalf("persistence failure commit = %#v, err = %v", result, commitErr)
	}
	listed := m.List().Operations
	if len(listed) != 1 || !listed[0].Failed || !listed[0].Unknown {
		t.Fatalf("retained unknown operation = %#v", listed)
	}
	if _, err := m.Commit(context.Background(), stage.OperationID); err != nil || applyCalls != 1 {
		t.Fatalf("unknown retry = calls %d err %v", applyCalls, err)
	}
}

func TestOwnerIsolationFiltersAndControls(t *testing.T) {
	m := New(time.Hour, 4)
	aliceApplied := false
	alice, err := m.Stage(Operation{
		ID:    "alice-op",
		Tool:  "write",
		Owner: "alice",
		Apply: func(context.Context) (any, error) { aliceApplied = true; return "ok", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stage(Operation{ID: "bob-op", Tool: "write", Owner: "bob"}); err != nil {
		t.Fatal(err)
	}
	if got := m.List("alice").Operations; len(got) != 1 || got[0].OperationID != alice.OperationID {
		t.Fatalf("alice list = %#v", got)
	}
	if got := m.List("bob").Operations; len(got) != 1 || got[0].OperationID != "bob-op" {
		t.Fatalf("bob list = %#v", got)
	}
	if _, err := m.CancelAs(alice.OperationID, "bob"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cross-owner cancel = %v, want ErrOwner", err)
	}
	if _, err := m.Approve(alice.OperationID, "bob"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cross-owner approve = %v, want ErrOwner", err)
	}
	commit, err := m.CommitAs(context.Background(), alice.OperationID, "bob")
	if err != nil || !strings.Contains(commit.Error, ErrOwner.Error()) {
		t.Fatalf("cross-owner commit = %#v, err = %v", commit, err)
	}
	if aliceApplied {
		t.Fatal("cross-owner commit applied the operation")
	}
	if _, err := m.CommitAs(context.Background(), alice.OperationID, "alice"); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerlessOperationCannotBeControlledByBoundCaller(t *testing.T) {
	m := New(time.Hour, 4)
	applied := false
	if _, err := m.Stage(Operation{ID: "ownerless-op", Tool: "write", Apply: func(context.Context) (any, error) {
		applied = true
		return "ok", nil
	}}); err != nil {
		t.Fatal(err)
	}
	if got := m.List("alice").Operations; len(got) != 0 {
		t.Fatalf("bound caller listed ownerless operation = %#v", got)
	}
	if _, err := m.CancelAs("ownerless-op", "alice"); !errors.Is(err, ErrOwner) {
		t.Fatalf("bound caller cancelled ownerless operation = %v", err)
	}
	if _, err := m.Approve("ownerless-op", "alice"); !errors.Is(err, ErrOwner) {
		t.Fatalf("bound caller approved ownerless operation = %v", err)
	}
	if result, err := m.CommitAs(context.Background(), "ownerless-op", "alice"); err != nil || !strings.Contains(result.Error, ErrOwner.Error()) {
		t.Fatalf("bound caller committed ownerless operation = %#v, err = %v", result, err)
	}
	if applied {
		t.Fatal("bound caller applied ownerless operation")
	}
	if _, err := m.CommitAs(context.Background(), "ownerless-op", ""); err != nil {
		t.Fatalf("legacy ownerless commit = %v", err)
	}
}

func TestOwnerScopedIdempotencySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	first := NewWithAuditAndStore(time.Hour, 4, audit, store)
	alice, err := first.Stage(Operation{ID: "alice-key", Tool: "write", Owner: "alice", IdempotencyKey: "same", Apply: func(context.Context) (any, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Stage(Operation{ID: "bob-key", Tool: "write", Owner: "bob", IdempotencyKey: "same"}); err != nil {
		t.Fatalf("same key for another owner = %v", err)
	}
	if _, err := first.CommitAs(context.Background(), alice.OperationID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.CancelAs("bob-key", "bob"); err != nil {
		t.Fatal(err)
	}
	second := NewWithAuditAndStore(time.Hour, 4, audit, store)
	if _, err := second.Stage(Operation{Tool: "write", Owner: "alice", IdempotencyKey: "same"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("completed key reuse after restart = %v", err)
	}
	if _, err := second.Stage(Operation{Tool: "write", Owner: "bob", IdempotencyKey: "same"}); err != nil {
		t.Fatalf("other owner key reuse after restart = %v", err)
	}
}

func TestRestartPreservesOwnerAndApprovalNextAction(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	store := filepath.Join(dir, "staging.json")
	first := NewWithAuditAndStore(time.Hour, 2, audit, store)
	first.SetApprovalPolicy(ApprovalPolicy{Mode: ApprovalStrict})
	stage, err := first.Stage(Operation{ID: "approval-restart", Tool: "write", Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if !stage.ApprovalRequired || !strings.Contains(stage.NextStep, "google_write_approve") {
		t.Fatalf("stage approval response = %#v", stage)
	}
	second := NewWithAuditAndStore(time.Hour, 2, audit, store)
	if got := second.List("bob").Operations; len(got) != 0 {
		t.Fatalf("cross-owner restart list = %#v", got)
	}
	if got := second.List("alice").Operations; len(got) != 1 || got[0].Approval != ApprovalPending {
		t.Fatalf("owner restart list = %#v", got)
	}
	blocked, err := second.CommitAs(context.Background(), "approval-restart", "alice")
	if err != nil || !blocked.ApprovalRequired || !strings.Contains(blocked.NextStep, "google_write_approve") {
		t.Fatalf("restart approval response = %#v, err = %v", blocked, err)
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
