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
	ErrNotFound   = errors.New("staged operation not found")
	ErrDuplicate  = errors.New("staged operation ID already exists")
	ErrInProgress = errors.New("staged operation is already being committed")
)

// Operation is an in-memory mutation envelope. Stage never invokes Apply.
// Apply is called only by Commit and is deliberately optional so an operation
// can report an explicit unsupported result while the runtime is being ported.
type Operation struct {
	ID         string
	Tool       string
	Args       map[string]any
	Preview    any
	Checks     []string
	StagedAt   time.Time
	Failed     bool
	LastError  string
	Apply      func(context.Context) (any, error)
	Revalidate func(context.Context) error
}

// StageEnvelope is returned after an operation has been accepted in memory.
type StageEnvelope struct {
	Staged      bool     `json:"staged"`
	OperationID string   `json:"operation_id"`
	Tool        string   `json:"tool"`
	Checks      []string `json:"checks,omitempty"`
	Preview     any      `json:"preview,omitempty"`
	NextStep    string   `json:"next_step,omitempty"`
}

// ListedOperation is the review-safe subset of an operation. Arguments and
// apply callbacks are intentionally omitted from list results.
type ListedOperation struct {
	OperationID string    `json:"operation_id"`
	Tool        string    `json:"tool"`
	Preview     any       `json:"preview,omitempty"`
	Checks      []string  `json:"checks,omitempty"`
	StagedAt    time.Time `json:"staged_at"`
	Failed      bool      `json:"failed,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
}

type ListEnvelope struct {
	Operations []ListedOperation `json:"operations"`
}

type CancelEnvelope struct {
	Cancelled   bool   `json:"cancelled"`
	OperationID string `json:"operation_id"`
	Tool        string `json:"tool,omitempty"`
}

type CommitEnvelope struct {
	Applied     bool   `json:"applied"`
	Unsupported bool   `json:"unsupported,omitempty"`
	OperationID string `json:"operation_id"`
	Tool        string `json:"tool,omitempty"`
	Result      any    `json:"result,omitempty"`
	Error       string `json:"error,omitempty"`
}

// Manager owns staged operations for one server session. It is safe for
// concurrent tool calls and preserves insertion order for review output.
type Manager struct {
	mu         sync.Mutex
	operations map[string]Operation
	order      []string
	committing map[string]bool
	ttl        time.Duration
	capacity   int
	now        func() time.Time
	nextID     func() string
	auditPath  string
	auditMu    sync.Mutex
}

func New(ttl time.Duration, capacity int) *Manager {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Manager{
		operations: make(map[string]Operation),
		committing: make(map[string]bool),
		ttl:        ttl,
		capacity:   capacity,
		now:        time.Now,
		nextID:     newID,
	}
}

// NewWithAudit is equivalent to New and records commit outcomes in the
// supplied JSONL audit file. An empty path disables audit persistence.
func NewWithAudit(ttl time.Duration, capacity int, auditPath string) *Manager {
	manager := New(ttl, capacity)
	manager.auditPath = auditPath
	return manager
}

// Stage records an operation without invoking its Apply callback or touching a
// remote service.
func (m *Manager) Stage(op Operation) (StageEnvelope, error) {
	if op.Tool == "" {
		return StageEnvelope{}, errors.New("tool is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.normalizeLocked()
	now := m.nowTime()
	m.purgeLocked(now)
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
	m.operations[op.ID] = op
	m.order = append(m.order, op.ID)

	return StageEnvelope{
		Staged:      true,
		OperationID: op.ID,
		Tool:        op.Tool,
		Checks:      append([]string(nil), op.Checks...),
		Preview:     cloneValue(op.Preview),
		NextStep:    "Nothing has been applied. Review the preview and checks, then call google_write_commit(operation_id) to apply, or google_write_cancel(operation_id) to discard.",
	}, nil
}

func (m *Manager) List() ListEnvelope {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.normalizeLocked()
	m.purgeLocked(m.nowTime())

	result := make([]ListedOperation, 0, len(m.operations))
	for _, id := range m.order {
		op, ok := m.operations[id]
		if !ok {
			continue
		}
		result = append(result, ListedOperation{
			OperationID: op.ID,
			Tool:        op.Tool,
			Preview:     cloneValue(op.Preview),
			Checks:      append([]string(nil), op.Checks...),
			StagedAt:    op.StagedAt,
			Failed:      op.Failed,
			LastError:   op.LastError,
		})
	}
	return ListEnvelope{Operations: result}
}

func (m *Manager) Cancel(id string) (CancelEnvelope, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.normalizeLocked()
	m.purgeLocked(m.nowTime())

	op, ok := m.operations[id]
	if !ok {
		return CancelEnvelope{}, ErrNotFound
	}
	if m.committing[id] {
		return CancelEnvelope{}, ErrInProgress
	}
	m.removeLocked(id)
	return CancelEnvelope{Cancelled: true, OperationID: id, Tool: op.Tool}, nil
}

// Commit applies an operation once. Operations without an Apply callback are
// retained and produce an explicit unsupported envelope.
func (m *Manager) Commit(ctx context.Context, id string) (CommitEnvelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.normalizeLocked()
	m.purgeLocked(m.nowTime())
	op, ok := m.operations[id]
	if !ok {
		m.mu.Unlock()
		return CommitEnvelope{}, ErrNotFound
	}
	if m.committing == nil {
		m.committing = make(map[string]bool)
	}
	if m.committing[id] {
		m.mu.Unlock()
		return CommitEnvelope{}, ErrInProgress
	}
	if op.Failed {
		result := CommitEnvelope{OperationID: id, Tool: op.Tool, Error: "previous commit failed; inspect the recorded error and cancel or re-stage before trying again"}
		m.audit(result)
		m.mu.Unlock()
		return result, nil
	}
	if cronWritesBlocked() {
		result := CommitEnvelope{OperationID: id, Tool: op.Tool, Error: "writes are disabled for cron sessions"}
		m.audit(result)
		m.mu.Unlock()
		return result, nil
	}
	auditStarted := false
	if op.Revalidate != nil {
		m.committing[id] = true
		m.mu.Unlock()
		if err := m.auditStart(op); err != nil {
			m.mu.Lock()
			delete(m.committing, id)
			m.mu.Unlock()
			return CommitEnvelope{OperationID: id, Tool: op.Tool, Error: "commit audit unavailable: " + err.Error()}, nil
		}
		auditStarted = true
		err := op.Revalidate(ctx)
		m.mu.Lock()
		delete(m.committing, id)
		if err != nil {
			result := CommitEnvelope{OperationID: id, Tool: op.Tool, Error: "revalidation failed: " + err.Error()}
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
	if op.Apply == nil {
		m.mu.Unlock()
		result := CommitEnvelope{
			OperationID: id,
			Tool:        op.Tool,
			Unsupported: true,
			Error:       "commit is unsupported for this operation because no apply handler is registered",
		}
		m.audit(result)
		return result, nil
	}
	// Keep the operation in the review queue while the remote call is in flight.
	// This prevents a failed or ambiguous request from silently losing the only
	// cancellation/review handle. The committing marker prevents duplicate
	// concurrent applies.
	m.committing[id] = true
	m.mu.Unlock()
	if !auditStarted {
		if err := m.auditStart(op); err != nil {
			m.mu.Lock()
			delete(m.committing, id)
			m.mu.Unlock()
			return CommitEnvelope{OperationID: id, Tool: op.Tool, Error: "commit audit unavailable: " + err.Error()}, nil
		}
	}

	result, err := op.Apply(ctx)
	m.mu.Lock()
	delete(m.committing, id)
	if err == nil {
		m.removeLocked(id)
	} else if current, exists := m.operations[id]; exists {
		current.Failed = true
		current.LastError = err.Error()
		m.operations[id] = current
	}
	m.mu.Unlock()
	if err != nil {
		m.audit(CommitEnvelope{OperationID: id, Tool: op.Tool, Error: err.Error()})
		return CommitEnvelope{}, err
	}
	envelope := CommitEnvelope{Applied: true, OperationID: id, Tool: op.Tool, Result: result}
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

func (m *Manager) audit(result CommitEnvelope) {
	// Keep audit records useful for accountability without persisting the
	// remote result payload, which may contain document content or other user
	// data. The operation ID and status are enough to correlate with the
	// review-safe response returned to the caller.
	_ = m.auditEvent("commit_finished", map[string]any{
		"operation_id": result.OperationID,
		"tool":         result.Tool,
		"applied":      result.Applied,
		"unsupported":  result.Unsupported,
		"error":        result.Error,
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

func (m *Manager) purgeLocked(now time.Time) {
	if m.ttl <= 0 {
		return
	}
	for id, op := range m.operations {
		if !now.Before(op.StagedAt.Add(m.ttl)) {
			delete(m.operations, id)
		}
	}
	if len(m.order) == 0 {
		return
	}
	kept := m.order[:0]
	for _, id := range m.order {
		if _, ok := m.operations[id]; ok {
			kept = append(kept, id)
		}
	}
	m.order = kept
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
