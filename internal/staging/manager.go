package staging

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultTTL      = 24 * time.Hour
	DefaultCapacity = 20

	operationIDBytes = 6
)

var (
	ErrNotFound  = errors.New("staged operation not found")
	ErrDuplicate = errors.New("staged operation ID already exists")
)

// Operation is an in-memory mutation envelope. Stage never invokes Apply.
// Apply is called only by Commit and is deliberately optional so an operation
// can report an explicit unsupported result while the runtime is being ported.
type Operation struct {
	ID       string
	Tool     string
	Args     map[string]any
	Preview  any
	Checks   []string
	StagedAt time.Time
	Apply    func(context.Context) (any, error)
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
	ttl        time.Duration
	capacity   int
	now        func() time.Time
	nextID     func() string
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
		ttl:        ttl,
		capacity:   capacity,
		now:        time.Now,
		nextID:     newID,
	}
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
	m.removeLocked(id)
	return CancelEnvelope{Cancelled: true, OperationID: id, Tool: op.Tool}, nil
}

// Commit applies an operation once. Operations without an Apply callback are
// retained and produce an explicit unsupported envelope.
func (m *Manager) Commit(ctx context.Context, id string) (CommitEnvelope, error) {
	m.mu.Lock()
	m.normalizeLocked()
	m.purgeLocked(m.nowTime())
	op, ok := m.operations[id]
	if !ok {
		m.mu.Unlock()
		return CommitEnvelope{}, ErrNotFound
	}
	if op.Apply == nil {
		m.mu.Unlock()
		return CommitEnvelope{
			OperationID: id,
			Tool:        op.Tool,
			Unsupported: true,
			Error:       "commit is unsupported for this operation because no apply handler is registered",
		}, nil
	}
	m.removeLocked(id)
	m.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	result, err := op.Apply(ctx)
	if err != nil {
		return CommitEnvelope{}, err
	}
	return CommitEnvelope{Applied: true, OperationID: id, Tool: op.Tool, Result: result}, nil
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
