package staging

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultTTL      = 24 * time.Hour
	DefaultCapacity = 20

	operationIDBytes = 6
	maxAuditBytes    = 10 << 20
)

var (
	ErrNotFound       = errors.New("staged operation not found")
	ErrDuplicate      = errors.New("staged operation ID already exists")
	ErrInProgress     = errors.New("staged operation is already being committed")
	ErrOwner          = errors.New("staged operation belongs to a different owner")
	ErrUnknownOutcome = errors.New("remote mutation outcome is unknown")
)

// ApprovalMode controls how staged mutations are authorized. Autonomous mode
// keeps the existing agent-friendly commit flow while retaining validation and
// audit logging. Risk-based mode requires approval for high-risk operations.
// Strict mode requires approval for every operation.
type ApprovalMode string

const (
	ApprovalAutonomous ApprovalMode = "autonomous"
	ApprovalRiskBased  ApprovalMode = "risk_based"
	ApprovalStrict     ApprovalMode = "strict"
)

type ApprovalState string

const (
	ApprovalNotRequired ApprovalState = "not_required"
	ApprovalPending     ApprovalState = "pending"
	ApprovalGranted     ApprovalState = "approved"
)

type ApprovalPolicy struct {
	Mode              ApprovalMode
	HighRiskTools     map[string]bool
	RequireForUnknown bool
}

func DefaultApprovalPolicy() ApprovalPolicy {
	return ApprovalPolicy{Mode: ApprovalAutonomous, HighRiskTools: defaultHighRiskTools()}
}

func ApprovalPolicyFromEnv() ApprovalPolicy {
	policy := DefaultApprovalPolicy()
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_APPROVAL_MODE")))
	switch ApprovalMode(mode) {
	case ApprovalRiskBased:
		policy.Mode = ApprovalRiskBased
	case ApprovalStrict:
		policy.Mode = ApprovalStrict
	case ApprovalAutonomous, "":
		policy.Mode = ApprovalAutonomous
	}
	return policy
}

func defaultHighRiskTools() map[string]bool {
	return map[string]bool{
		"google_gmail_send":          true,
		"google_drive_delete":        true,
		"google_drive_trash":         true,
		"google_drive_empty_trash":   true,
		"google_calendar_delete":     true,
		"google_tasks_delete":        true,
		"google_chat_delete_message": true,
	}
}

// Operation is a mutation envelope. Stage never invokes Apply.
// Apply is called only by Commit and is deliberately optional so an operation
// can report an explicit unsupported result while the runtime is being ported.
type Operation struct {
	ID             string
	Tool           string
	Args           map[string]any
	Preview        any
	Checks         []string
	StagedAt       time.Time
	Owner          string
	Risk           string
	Approval       ApprovalState
	IdempotencyKey string
	Failed         bool
	Unknown        bool
	// Committing is persisted before a remote mutation starts. If the process
	// restarts with this flag set, the outcome is unknown and the operation is
	// retained for inspection instead of being retried automatically.
	Committing bool
	LastError  string
	Apply      func(context.Context) (any, error)
	Revalidate func(context.Context) error
}

// StageEnvelope is returned after an operation has been accepted and persisted
// when the manager has a durable state path.
type StageEnvelope struct {
	Staged           bool          `json:"staged"`
	OperationID      string        `json:"operation_id"`
	Tool             string        `json:"tool"`
	IdempotencyKey   string        `json:"idempotency_key,omitempty"`
	State            string        `json:"state"`
	Checks           []string      `json:"checks,omitempty"`
	Preview          any           `json:"preview,omitempty"`
	Approval         ApprovalState `json:"approval,omitempty"`
	ApprovalRequired bool          `json:"approval_required,omitempty"`
	NextStep         string        `json:"next_step,omitempty"`
}

// ListedOperation is the review-safe subset of an operation. Arguments and
// apply callbacks are intentionally omitted from list results.
type ListedOperation struct {
	OperationID    string        `json:"operation_id"`
	Tool           string        `json:"tool"`
	IdempotencyKey string        `json:"idempotency_key,omitempty"`
	State          string        `json:"state"`
	Preview        any           `json:"preview,omitempty"`
	Checks         []string      `json:"checks,omitempty"`
	StagedAt       time.Time     `json:"staged_at"`
	Failed         bool          `json:"failed,omitempty"`
	Unknown        bool          `json:"unknown,omitempty"`
	LastError      string        `json:"last_error,omitempty"`
	Approval       ApprovalState `json:"approval,omitempty"`
}

type ListEnvelope struct {
	Operations []ListedOperation `json:"operations"`
}

type CancelEnvelope struct {
	Cancelled      bool   `json:"cancelled"`
	OperationID    string `json:"operation_id"`
	Tool           string `json:"tool,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	State          string `json:"state"`
}

type CommitEnvelope struct {
	Applied          bool   `json:"applied"`
	Unsupported      bool   `json:"unsupported,omitempty"`
	OperationID      string `json:"operation_id"`
	Tool             string `json:"tool,omitempty"`
	IdempotencyKey   string `json:"idempotency_key,omitempty"`
	State            string `json:"state"`
	Result           any    `json:"result,omitempty"`
	Error            string `json:"error,omitempty"`
	ApprovalRequired bool   `json:"approval_required,omitempty"`
	NextStep         string `json:"next_step,omitempty"`
	UnknownOutcome   bool   `json:"unknown_outcome,omitempty"`
}

// Manager owns staged operations for one server instance. It is safe for
// concurrent tool calls and preserves insertion order for review output.
type Manager struct {
	mu             sync.Mutex
	operations     map[string]Operation
	order          []string
	idempotency    map[string]idempotencyRecord
	committing     map[string]bool
	ttl            time.Duration
	capacity       int
	now            func() time.Time
	nextID         func() string
	auditPath      string
	storePath      string
	loadedFromDisk bool
	stateErr       error
	policy         ApprovalPolicy
	rehydrate      func(context.Context, Operation) (func(context.Context) (any, error), func(context.Context) error, error)
	onRemove       func(Operation)
	auditMu        sync.Mutex
}

func New(ttl time.Duration, capacity int) *Manager {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Manager{
		operations:  make(map[string]Operation),
		idempotency: make(map[string]idempotencyRecord),
		committing:  make(map[string]bool),
		ttl:         ttl,
		capacity:    capacity,
		now:         time.Now,
		nextID:      newID,
		policy:      DefaultApprovalPolicy(),
	}
}

// NewWithAudit is equivalent to New and records commit outcomes in the
// supplied JSONL audit file. An empty path disables audit persistence.
func NewWithAudit(ttl time.Duration, capacity int, auditPath string) *Manager {
	manager := New(ttl, capacity)
	manager.auditPath = auditPath
	if strings.TrimSpace(auditPath) != "" {
		parent := filepath.Dir(auditPath)
		if info, err := os.Stat(parent); errors.Is(err, os.ErrNotExist) || (err == nil && info.IsDir()) {
			manager.storePath = auditPath + ".state.json"
			manager.loadState()
		}
	}
	return manager
}

// NewWithAuditAndStore configures explicit durable operation storage. The
// state file is private JSON with atomic replacement and deliberately excludes
// executable callbacks. A rehydrator can restore callbacks after restart.
func NewWithAuditAndStore(ttl time.Duration, capacity int, auditPath, storePath string) *Manager {
	manager := New(ttl, capacity)
	manager.auditPath = auditPath
	manager.storePath = storePath
	manager.loadState()
	return manager
}

func (m *Manager) SetApprovalPolicy(policy ApprovalPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if policy.Mode != ApprovalRiskBased && policy.Mode != ApprovalStrict {
		policy.Mode = ApprovalAutonomous
	}
	if policy.HighRiskTools == nil {
		policy.HighRiskTools = defaultHighRiskTools()
	}
	m.policy = policy
}

func (m *Manager) ApprovalPolicy() ApprovalPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	policy := m.policy
	policy.HighRiskTools = make(map[string]bool, len(m.policy.HighRiskTools))
	for key, value := range m.policy.HighRiskTools {
		policy.HighRiskTools[key] = value
	}
	return policy
}

// AuditToolCall records a redacted execution event for both direct and
// composite tool paths. Arguments and response bodies are intentionally
// omitted so the audit log remains useful without becoming a data store.
func (m *Manager) AuditToolCall(tool, backend, code string, success bool) {
	_ = m.auditEvent("tool_call", map[string]any{
		"tool":    tool,
		"backend": backend,
		"code":    code,
		"success": success,
	})
}

func (m *Manager) SetRehydrator(rehydrate func(context.Context, Operation) (func(context.Context) (any, error), func(context.Context) error, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rehydrate = rehydrate
}

// SetOnRemove registers a cleanup callback invoked after an operation is
// permanently removed via cancel, successful commit, or TTL expiry. Operations
// retained after a failed or unknown commit do not trigger this callback.
func (m *Manager) SetOnRemove(fn func(Operation)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onRemove = fn
}

// HasDurableStore reports whether the manager loaded an authoritative durable
// state file from disk cleanly. In-memory, missing-file, or unreadable managers
// return false so they never trigger destructive reconciliation against bound
// upload blobs.
func (m *Manager) HasDurableStore() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.TrimSpace(m.storePath) != "" && m.loadedFromDisk && m.stateErr == nil
}

// ActiveOperationIDs returns the set of operation IDs currently stored in the
// manager, including failed and unknown operations retained for inspection.
// If durable state failed to load, it returns that error so callers never treat
// an unreadable state file as an empty set and delete pending upload blobs.
func (m *Manager) ActiveOperationIDs() (map[string]struct{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.normalizeLocked()
	if m.stateErr != nil {
		return nil, m.stateErr
	}
	ids := make(map[string]struct{}, len(m.operations))
	for id := range m.operations {
		ids[id] = struct{}{}
	}
	return ids, nil
}

func notifyRemoved(fn func(Operation), ops []Operation) {
	if fn == nil || len(ops) == 0 {
		return
	}
	for _, op := range ops {
		fn(op)
	}
}

// Stage records an operation without invoking its Apply callback or touching a
// remote service.
func (m *Manager) Stage(op Operation) (StageEnvelope, error) {
	if op.Tool == "" {
		return StageEnvelope{}, errors.New("tool is required")
	}

	var purged []Operation
	var onRemove func(Operation)
	m.mu.Lock()
	defer func() {
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
	}()

	m.normalizeLocked()
	if m.stateErr != nil {
		return StageEnvelope{}, fmt.Errorf("staging state unavailable: %w", m.stateErr)
	}
	now := m.nowTime()
	purged = m.purgeLocked(now)
	onRemove = m.onRemove
	op.Owner = strings.TrimSpace(op.Owner)
	op.IdempotencyKey = strings.TrimSpace(op.IdempotencyKey)
	if key := strings.TrimSpace(op.IdempotencyKey); key != "" {
		if completed, exists := m.completedIdempotencyLocked(key, op.Owner); exists {
			return StageEnvelope{Tool: completed.Tool, NextStep: "This idempotency key was already completed and cannot be reused until its retention window expires."}, fmt.Errorf("%w: idempotency key %q already completed", ErrDuplicate, key)
		}
		for _, existing := range m.operations {
			if existing.IdempotencyKey == key && sameOwner(existing.Owner, op.Owner) {
				return stageEnvelope(existing), fmt.Errorf("%w: idempotency key %q already staged", ErrDuplicate, key)
			}
		}
	}
	if len(m.operations) >= m.capacity {
		return StageEnvelope{}, fmt.Errorf("too many staged operations (%d max). Commit or cancel existing ones first", m.capacity)
	}

	if op.StagedAt.IsZero() {
		op.StagedAt = now.UTC()
	}
	op.ID = m.uniqueIDLocked(op.ID)
	if _, exists := m.operations[op.ID]; exists {
		return StageEnvelope{}, fmt.Errorf("%w: %s", ErrDuplicate, op.ID)
	}
	op.Args = cloneStringMap(op.Args)
	op.Preview = cloneValue(op.Preview)
	op.Checks = append([]string(nil), op.Checks...)
	// Approval is derived from the active policy at stage time. Callers cannot
	// bypass strict or risk-based review by supplying a pre-approved envelope.
	op.Approval = m.approvalStateLocked(op)
	m.operations[op.ID] = op
	m.order = append(m.order, op.ID)
	if err := m.persistLocked(); err != nil {
		delete(m.operations, op.ID)
		m.order = m.order[:len(m.order)-1]
		return StageEnvelope{}, fmt.Errorf("persist staged operation: %w", err)
	}
	_ = m.auditEvent("write_staged", map[string]any{
		"operation_id": op.ID,
		"tool":         op.Tool,
		"approval":     op.Approval,
		"risk":         op.Risk,
	})

	return stageEnvelope(op), nil
}

// List returns review-safe operations. Supplying an owner filters the result
// to operations bound to that owner. An omitted owner retains the legacy
// single-user behavior and returns only ownerless operations.
func (m *Manager) List(owners ...string) ListEnvelope {
	m.mu.Lock()
	m.normalizeLocked()
	if m.stateErr != nil {
		m.mu.Unlock()
		return ListEnvelope{Operations: []ListedOperation{}}
	}
	purged := m.purgeLocked(m.nowTime())
	onRemove := m.onRemove
	owner := optionalOwner(owners)
	if len(purged) > 0 {
		_ = m.persistLocked()
	}

	result := make([]ListedOperation, 0, len(m.operations))
	for _, id := range m.order {
		op, ok := m.operations[id]
		if !ok {
			continue
		}
		if owner != "" && !sameOwner(op.Owner, owner) {
			continue
		}
		result = append(result, ListedOperation{
			OperationID:    op.ID,
			Tool:           op.Tool,
			IdempotencyKey: op.IdempotencyKey,
			State:          operationState(op),
			Preview:        cloneValue(op.Preview),
			Checks:         append([]string(nil), op.Checks...),
			StagedAt:       op.StagedAt,
			Failed:         op.Failed,
			Unknown:        op.Unknown,
			LastError:      op.LastError,
			Approval:       op.Approval,
		})
	}
	m.mu.Unlock()
	notifyRemoved(onRemove, purged)
	return ListEnvelope{Operations: result}
}

func (m *Manager) Cancel(id string, owners ...string) (CancelEnvelope, error) {
	return m.CancelAs(id, optionalOwner(owners))
}

func (m *Manager) CancelAs(id, owner string) (CancelEnvelope, error) {
	m.mu.Lock()
	m.normalizeLocked()
	purged := m.purgeLocked(m.nowTime())
	onRemove := m.onRemove
	op, ok := m.operations[id]
	if !ok {
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return CancelEnvelope{}, ErrNotFound
	}
	if !sameOwner(op.Owner, owner) {
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return CancelEnvelope{}, ErrOwner
	}
	if m.committing[id] {
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return CancelEnvelope{}, ErrInProgress
	}
	m.removeLocked(id)
	if err := m.persistLocked(); err != nil {
		m.operations[id] = op
		m.order = append(m.order, id)
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return CancelEnvelope{}, fmt.Errorf("persist cancellation: %w", err)
	}
	m.mu.Unlock()
	notifyRemoved(onRemove, append(purged, op))
	_ = m.auditEvent("write_cancelled", map[string]any{"operation_id": op.ID, "tool": op.Tool})
	return CancelEnvelope{Cancelled: true, OperationID: id, Tool: op.Tool, IdempotencyKey: op.IdempotencyKey, State: "cancelled"}, nil
}

func (m *Manager) Approve(id, owner string) (StageEnvelope, error) {
	m.mu.Lock()
	m.normalizeLocked()
	if m.stateErr != nil {
		m.mu.Unlock()
		return StageEnvelope{}, fmt.Errorf("staging state unavailable: %w", m.stateErr)
	}
	purged := m.purgeLocked(m.nowTime())
	onRemove := m.onRemove
	op, ok := m.operations[id]
	if !ok {
		if len(purged) > 0 {
			_ = m.persistLocked()
		}
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return StageEnvelope{}, ErrNotFound
	}
	if !sameOwner(op.Owner, owner) {
		if len(purged) > 0 {
			_ = m.persistLocked()
		}
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return StageEnvelope{}, ErrOwner
	}
	op.Approval = ApprovalGranted
	m.operations[id] = op
	if err := m.persistLocked(); err != nil {
		m.mu.Unlock()
		notifyRemoved(onRemove, purged)
		return StageEnvelope{}, fmt.Errorf("persist approval: %w", err)
	}
	m.mu.Unlock()
	notifyRemoved(onRemove, purged)
	_ = m.auditEvent("write_approved", map[string]any{"operation_id": op.ID, "tool": op.Tool})
	return stageEnvelope(op), nil
}

// Commit applies an operation once. Operations without an Apply callback are
// retained and produce an explicit unsupported envelope.
func (m *Manager) Commit(ctx context.Context, id string) (CommitEnvelope, error) {
	return m.CommitAs(ctx, id, "")
}

// CommitAs applies an operation for a caller identity. An empty owner can only
// control an ownerless operation. Approval policy is evaluated before any
// remote mutation.
func (m *Manager) CommitAs(ctx context.Context, id, owner string) (CommitEnvelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var removedOps []Operation
	var onRemove func(Operation)
	defer func() {
		notifyRemoved(onRemove, removedOps)
	}()

	m.mu.Lock()
	m.normalizeLocked()
	if m.stateErr != nil {
		m.mu.Unlock()
		return CommitEnvelope{OperationID: id, Error: "staging state unavailable: " + m.stateErr.Error()}, nil
	}
	purged := m.purgeLocked(m.nowTime())
	onRemove = m.onRemove
	removedOps = append(removedOps, purged...)
	op, ok := m.operations[id]
	if !ok {
		if len(purged) > 0 {
			_ = m.persistLocked()
		}
		m.mu.Unlock()
		return CommitEnvelope{}, ErrNotFound
	}
	commitBase := func(state string) CommitEnvelope {
		return CommitEnvelope{OperationID: id, Tool: op.Tool, IdempotencyKey: op.IdempotencyKey, State: state}
	}
	if m.committing == nil {
		m.committing = make(map[string]bool)
	}
	if m.committing[id] {
		m.mu.Unlock()
		result := commitBase("committing")
		result.Error = ErrInProgress.Error()
		return result, ErrInProgress
	}
	if !sameOwner(op.Owner, owner) {
		m.mu.Unlock()
		result := commitBase(operationState(op))
		result.Error = ErrOwner.Error()
		return result, nil
	}
	if op.Approval == ApprovalPending {
		m.mu.Unlock()
		result := commitBase("pending")
		result.Error = "approval required before commit"
		result.ApprovalRequired = true
		result.NextStep = approvalNextStep(op)
		return result, nil
	}
	if op.Failed {
		message := "previous commit failed; inspect the recorded error and cancel or re-stage before trying again"
		if op.Unknown {
			message = "remote mutation outcome is unknown; inspect the recorded error before canceling or re-staging"
		}
		result := commitBase(operationState(op))
		result.Error = message
		result.UnknownOutcome = op.Unknown
		m.audit(result)
		m.mu.Unlock()
		return result, nil
	}
	if cronWritesBlocked() {
		result := commitBase(operationState(op))
		result.Error = "writes are disabled for cron sessions"
		m.audit(result)
		m.mu.Unlock()
		return result, nil
	}
	auditStarted := false
	rehydrated := false
	if op.Revalidate != nil {
		m.committing[id] = true
		m.mu.Unlock()
		if err := m.auditStart(op); err != nil {
			m.mu.Lock()
			delete(m.committing, id)
			m.mu.Unlock()
			result := commitBase(operationState(op))
			result.Error = "commit audit unavailable: " + err.Error()
			return result, nil
		}
		auditStarted = true
		err := op.Revalidate(ctx)
		m.mu.Lock()
		delete(m.committing, id)
		if err != nil {
			result := commitBase("failed")
			result.Error = "revalidation failed: " + err.Error()
			m.audit(result)
			m.mu.Unlock()
			return result, nil
		}
		op, ok = m.operations[id]
		if !ok {
			m.mu.Unlock()
			return CommitEnvelope{}, ErrNotFound
		}
	}
	if op.Apply == nil && m.rehydrate != nil {
		rehydrate := m.rehydrate
		m.committing[id] = true
		m.mu.Unlock()
		apply, revalidate, rehydrateErr := rehydrate(ctx, op)
		m.mu.Lock()
		delete(m.committing, id)
		if rehydrateErr != nil {
			m.mu.Unlock()
			result := commitBase(operationState(op))
			result.Error = "operation could not be restored: " + rehydrateErr.Error()
			return result, nil
		}
		currentOp, stillExists := m.operations[id]
		if !stillExists {
			m.mu.Unlock()
			return CommitEnvelope{}, ErrNotFound
		}
		op = currentOp
		op.Apply = apply
		op.Revalidate = revalidate
		rehydrated = true
	}
	if rehydrated && op.Revalidate != nil {
		m.committing[id] = true
		m.mu.Unlock()
		err := op.Revalidate(ctx)
		m.mu.Lock()
		delete(m.committing, id)
		if err != nil {
			result := commitBase("failed")
			result.Error = "revalidation failed: " + err.Error()
			m.audit(result)
			m.mu.Unlock()
			return result, nil
		}
	}
	if op.Apply == nil {
		m.mu.Unlock()
		result := commitBase("failed")
		result.Unsupported = true
		result.Error = "commit is unsupported for this operation because no apply handler is registered"
		m.audit(result)
		return result, nil
	}
	if !auditStarted {
		if err := m.auditStart(op); err != nil {
			m.mu.Unlock()
			result := commitBase(operationState(op))
			result.Error = "commit audit unavailable: " + err.Error()
			return result, nil
		}
	}
	// Keep the operation in the review queue while the remote call is in flight.
	// This prevents a failed or ambiguous request from silently losing the only
	// cancellation/review handle. The committing marker prevents duplicate
	// concurrent applies. Persist the marker before invoking the remote API so a
	// process restart can classify the operation as unknown instead of retrying
	// it and potentially duplicating the mutation.
	m.committing[id] = true
	if current, exists := m.operations[id]; exists {
		current.Committing = true
		m.operations[id] = current
		if err := m.persistLocked(); err != nil {
			current.Committing = false
			m.operations[id] = current
			delete(m.committing, id)
			m.mu.Unlock()
			result := commitBase("failed")
			result.Error = "persist commit state: " + err.Error()
			return result, nil
		}
	}
	m.mu.Unlock()

	result, err := op.Apply(ctx)
	m.mu.Lock()
	delete(m.committing, id)
	if current, exists := m.operations[id]; exists {
		current.Committing = false
		m.operations[id] = current
	}
	var persistErr error
	if err == nil {
		m.removeLocked(id)
		if key := strings.TrimSpace(op.IdempotencyKey); key != "" {
			opOwner := strings.TrimSpace(op.Owner)
			m.idempotency[idempotencyMapKey(key, opOwner)] = idempotencyRecord{Tool: op.Tool, Owner: opOwner, CompletedAt: m.nowTime().UTC()}
		}
	} else if current, exists := m.operations[id]; exists {
		current.Failed = true
		current.Unknown = errors.Is(err, ErrUnknownOutcome) || ctx.Err() != nil
		current.LastError = err.Error()
		m.operations[id] = current
	}
	persistErr = m.persistLocked()
	if persistErr != nil && err == nil {
		// The remote mutation succeeded, but the durable state could not be
		// updated. Keep a failed unknown marker in memory so a caller cannot
		// immediately retry and duplicate the already-applied mutation.
		current, exists := m.operations[id]
		if !exists {
			current = op
			m.order = append(m.order, id)
		}
		current.Committing = false
		current.Failed = true
		current.Unknown = true
		current.LastError = "remote mutation applied but staging state could not persist: " + persistErr.Error()
		m.operations[id] = current
	}
	m.mu.Unlock()
	if err == nil && persistErr == nil {
		removedOps = append(removedOps, op)
	}
	if err != nil {
		envelope := commitBase("failed")
		envelope.Error = err.Error()
		envelope.UnknownOutcome = errors.Is(err, ErrUnknownOutcome) || ctx.Err() != nil
		if envelope.UnknownOutcome {
			envelope.State = "unknown"
		}
		m.audit(envelope)
		return envelope, err
	}
	if persistErr != nil {
		envelope := commitBase("unknown")
		envelope.Error = "persist completed operation: " + persistErr.Error()
		envelope.UnknownOutcome = err == nil
		m.audit(envelope)
		return envelope, persistErr
	}
	envelope := commitBase("applied")
	envelope.Applied = true
	envelope.Result = result
	m.audit(envelope)
	return envelope, nil
}

func cronWritesBlocked() bool {
	cronSession := os.Getenv("HERMES_CRON_SESSION")
	if cronSession == "" || cronSession == "0" || cronSession == "false" {
		return false
	}
	allowed := os.Getenv("HERMES_ALLOW_CRON_WRITES")
	return allowed != "1" && allowed != "true"
}

func (m *Manager) approvalStateLocked(op Operation) ApprovalState {
	switch m.policy.Mode {
	case ApprovalStrict:
		return ApprovalPending
	case ApprovalRiskBased:
		if op.Risk == "high" || m.policy.HighRiskTools[op.Tool] || (op.Risk == "" && m.policy.RequireForUnknown) {
			return ApprovalPending
		}
	}
	return ApprovalNotRequired
}

func stageEnvelope(op Operation) StageEnvelope {
	return StageEnvelope{
		Staged:           true,
		OperationID:      op.ID,
		Tool:             op.Tool,
		IdempotencyKey:   op.IdempotencyKey,
		State:            operationState(op),
		Checks:           append([]string(nil), op.Checks...),
		Preview:          cloneValue(op.Preview),
		Approval:         op.Approval,
		ApprovalRequired: op.Approval == ApprovalPending,
		NextStep:         nextStep(op),
	}
}

func operationState(op Operation) string {
	if op.Unknown {
		return "unknown"
	}
	if op.Failed {
		return "failed"
	}
	if op.Committing {
		return "committing"
	}
	if op.Approval == ApprovalPending {
		return "pending"
	}
	if op.Approval == ApprovalGranted {
		return "approved"
	}
	return "staged"
}

func nextStep(op Operation) string {
	if op.Approval == ApprovalPending {
		return "Nothing has been applied. Review the preview and checks, then call google_write_approve(operation_id), followed by google_write_commit(operation_id) to apply, or google_write_cancel(operation_id) to discard."
	}
	if op.Approval == ApprovalGranted {
		return "Approval granted. Call google_write_commit(operation_id) to apply, or google_write_cancel(operation_id) to discard."
	}
	return "Nothing has been applied. Review the preview and checks, then call google_write_commit(operation_id) to apply, or google_write_cancel(operation_id) to discard."
}

func optionalOwner(owners []string) string {
	if len(owners) == 0 {
		return ""
	}
	return strings.TrimSpace(owners[0])
}

// sameOwner prevents an identity-aware caller from taking over an operation
// bound to a different caller. Ownerless operations remain available only to
// callers that also have no owner identity.
func sameOwner(operationOwner, callerOwner string) bool {
	operationOwner = strings.TrimSpace(operationOwner)
	callerOwner = strings.TrimSpace(callerOwner)
	return operationOwner == callerOwner
}

func (m *Manager) completedIdempotencyLocked(key, owner string) (idempotencyRecord, bool) {
	key = strings.TrimSpace(key)
	owner = strings.TrimSpace(owner)
	for completedKey, record := range m.idempotency {
		if strings.TrimSpace(completedKey) == idempotencyMapKey(key, record.Owner) && sameOwner(record.Owner, owner) {
			return record, true
		}
	}
	return idempotencyRecord{}, false
}

func idempotencyMapKey(key, owner string) string {
	key = strings.TrimSpace(key)
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return key
	}
	return key + "\x00" + owner
}

func approvalNextStep(op Operation) string {
	if op.Approval == ApprovalPending {
		return "Review the staged preview, then call google_write_approve(operation_id) before google_write_commit(operation_id), or call google_write_cancel(operation_id) to discard."
	}
	return nextStep(op)
}

type persistedState struct {
	Version       int                          `json:"version"`
	Operations    []persistedRecord            `json:"operations"`
	Order         []string                     `json:"order"`
	CompletedKeys map[string]idempotencyRecord `json:"completed_keys,omitempty"`
}

type idempotencyRecord struct {
	Tool        string    `json:"tool"`
	Owner       string    `json:"owner,omitempty"`
	CompletedAt time.Time `json:"completed_at"`
}

type persistedRecord struct {
	ID             string         `json:"id"`
	Tool           string         `json:"tool"`
	Args           map[string]any `json:"args,omitempty"`
	Preview        any            `json:"preview,omitempty"`
	Checks         []string       `json:"checks,omitempty"`
	StagedAt       time.Time      `json:"staged_at"`
	Owner          string         `json:"owner,omitempty"`
	Risk           string         `json:"risk,omitempty"`
	Approval       ApprovalState  `json:"approval,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
	Failed         bool           `json:"failed,omitempty"`
	Unknown        bool           `json:"unknown,omitempty"`
	Committing     bool           `json:"committing,omitempty"`
	LastError      string         `json:"last_error,omitempty"`
}

func (m *Manager) loadState() {
	if strings.TrimSpace(m.storePath) == "" {
		return
	}
	data, err := os.ReadFile(m.storePath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		m.stateErr = err
		return
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		m.stateErr = err
		return
	}
	m.loadedFromDisk = true
	if state.Version == 0 {
		state.Version = 1
	}
	for _, record := range state.Operations {
		if record.ID == "" || record.Tool == "" {
			continue
		}
		approval := record.Approval
		if approval == "" {
			approval = ApprovalNotRequired
		}
		unknown := record.Unknown
		failed := record.Failed
		lastError := record.LastError
		if record.Committing {
			// A process restart while the remote call was in flight cannot prove
			// whether the provider applied the mutation. Fail closed and require
			// operator inspection instead of attempting a duplicate commit.
			unknown = true
			failed = true
			if strings.TrimSpace(lastError) == "" {
				lastError = ErrUnknownOutcome.Error() + ": process restarted while commit was in flight"
			}
		}
		m.operations[record.ID] = Operation{
			ID: record.ID, Tool: record.Tool, Args: cloneStringMap(record.Args), Preview: cloneValue(record.Preview),
			Checks: append([]string(nil), record.Checks...), StagedAt: record.StagedAt, Owner: strings.TrimSpace(record.Owner),
			Risk: record.Risk, Approval: approval, IdempotencyKey: strings.TrimSpace(record.IdempotencyKey),
			Failed: failed, Unknown: unknown, Committing: false, LastError: lastError,
		}
	}
	for key, record := range state.CompletedKeys {
		if strings.TrimSpace(key) != "" && !record.CompletedAt.IsZero() {
			m.idempotency[key] = record
		}
	}
	for _, id := range state.Order {
		if _, ok := m.operations[id]; ok {
			m.order = append(m.order, id)
		}
	}
	for id := range m.operations {
		found := false
		for _, ordered := range m.order {
			if ordered == id {
				found = true
				break
			}
		}
		if !found {
			m.order = append(m.order, id)
		}
	}
}

func (m *Manager) persistLocked() error {
	if strings.TrimSpace(m.storePath) == "" {
		return nil
	}
	state := persistedState{Version: 1, Order: append([]string(nil), m.order...), CompletedKeys: make(map[string]idempotencyRecord, len(m.idempotency))}
	for key, record := range m.idempotency {
		state.CompletedKeys[key] = record
	}
	state.Operations = make([]persistedRecord, 0, len(m.operations))
	for _, id := range m.order {
		op, ok := m.operations[id]
		if !ok {
			continue
		}
		state.Operations = append(state.Operations, persistedRecord{
			ID: op.ID, Tool: op.Tool, Args: cloneStringMap(op.Args), Preview: cloneValue(op.Preview), Checks: append([]string(nil), op.Checks...),
			StagedAt: op.StagedAt, Owner: op.Owner, Risk: op.Risk, Approval: op.Approval, IdempotencyKey: op.IdempotencyKey,
			Failed: op.Failed, Unknown: op.Unknown, Committing: op.Committing, LastError: op.LastError,
		})
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.storePath), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.storePath), ".staging-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, m.storePath)
}

func (m *Manager) audit(result CommitEnvelope) {
	// Keep audit records useful for accountability without persisting the
	// remote result payload, which may contain document content or other user
	// data. The operation ID and status are enough to correlate with the
	// review-safe response returned to the caller.
	_ = m.auditEvent("commit_finished", map[string]any{
		"operation_id":      result.OperationID,
		"tool":              result.Tool,
		"applied":           result.Applied,
		"unsupported":       result.Unsupported,
		"approval_required": result.ApprovalRequired,
		"unknown_outcome":   result.UnknownOutcome,
		"error":             result.Error,
	})
}

func (m *Manager) auditStart(op Operation) error {
	digest := ""
	if data, err := json.Marshal(op.Args); err == nil {
		digestBytes := sha256.Sum256(data)
		digest = hex.EncodeToString(digestBytes[:])
	}
	return m.auditEvent("commit_started", map[string]any{
		"operation_id": op.ID,
		"tool":         op.Tool,
		"staged_at":    op.StagedAt.UTC().Format(time.RFC3339Nano),
		"args_sha256":  digest,
		"targets":      auditTargets(op.Args),
	})
}

func auditTargets(args map[string]any) map[string]string {
	targets := make(map[string]string)
	for key, value := range args {
		if !strings.HasSuffix(key, "_id") && key != "resource_name" {
			continue
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			targets[key] = text
		}
	}
	return targets
}

func (m *Manager) auditEvent(event string, payload map[string]any) error {
	if m == nil || m.auditPath == "" {
		return nil
	}
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	record := map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"event":     event,
	}
	for key, value := range payload {
		record[key] = value
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.auditPath), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(m.auditPath); err == nil && info.Size() >= maxAuditBytes {
		rotated := m.auditPath + ".1"
		_ = os.Remove(rotated)
		if err := os.Rename(m.auditPath, rotated); err != nil {
			return err
		}
	}
	file, err := os.OpenFile(m.auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return err
	}
	return nil
}

func (m *Manager) nowTime() time.Time {
	if m.now == nil {
		return time.Now()
	}
	return m.now()
}

func (m *Manager) normalizeLocked() {
	if m.operations == nil {
		m.operations = make(map[string]Operation)
	}
	if m.idempotency == nil {
		m.idempotency = make(map[string]idempotencyRecord)
	}
	if m.ttl <= 0 {
		m.ttl = DefaultTTL
	}
	if m.capacity <= 0 {
		m.capacity = DefaultCapacity
	}
}

func (m *Manager) uniqueIDLocked(candidate string) string {
	if candidate != "" {
		return candidate
	}
	nextID := m.nextID
	if nextID == nil {
		nextID = newID
	}
	for attempts := 0; attempts < 32; attempts++ {
		id := nextID()
		if id != "" {
			if _, exists := m.operations[id]; !exists {
				return id
			}
		}
	}
	for {
		id := newID()
		if _, exists := m.operations[id]; !exists {
			return id
		}
	}
}

func (m *Manager) purgeLocked(now time.Time) []Operation {
	if m.ttl <= 0 {
		return nil
	}
	var purged []Operation
	for id, op := range m.operations {
		if m.committing[id] {
			continue
		}
		if !now.Before(op.StagedAt.Add(m.ttl)) {
			purged = append(purged, op)
			delete(m.operations, id)
		}
	}
	for key, record := range m.idempotency {
		if !now.Before(record.CompletedAt.Add(m.ttl)) {
			delete(m.idempotency, key)
		}
	}
	if len(m.order) == 0 {
		return purged
	}
	kept := m.order[:0]
	for _, id := range m.order {
		if _, ok := m.operations[id]; ok {
			kept = append(kept, id)
		}
	}
	m.order = kept
	return purged
}

func (m *Manager) removeLocked(id string) {
	delete(m.operations, id)
	for i, current := range m.order {
		if current == id {
			copy(m.order[i:], m.order[i+1:])
			m.order = m.order[:len(m.order)-1]
			break
		}
	}
}

func cloneStringMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneValue(value)
	}
	return out
}

func cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneStringMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneValue(item)
		}
		return out
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}

var fallbackID uint64

func newID() string {
	var raw [operationIDBytes]byte
	if _, err := cryptorand.Read(raw[:]); err == nil {
		return "op-" + hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("op-%012x", atomic.AddUint64(&fallbackID, 1))
}
