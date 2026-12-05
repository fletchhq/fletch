package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ai"
)

// Errors of stores and turns. Match them with errors.Is.
var (
	// ErrNotFound is a thread, turn, or approval the store does not have.
	ErrNotFound = errors.New("agent: not found")
	// ErrConflict is a SaveTurn whose Version is not the stored one: another
	// writer changed the turn first.
	ErrConflict = errors.New("agent: turn changed concurrently")
	// ErrAlreadyResolved is a decision on an approval that has one.
	ErrAlreadyResolved = errors.New("agent: approval already resolved")
	// ErrPendingApprovals is a resume of a turn with undecided approvals.
	ErrPendingApprovals = errors.New("agent: turn has pending approvals")
	// ErrNotResumable is a resume of a turn that has finished.
	ErrNotResumable = errors.New("agent: turn cannot be resumed")
	// ErrNoStore is an operation that needs the agent's ThreadStore when it
	// has none.
	ErrNoStore = errors.New("agent: no ThreadStore")
)

// TurnID names one turn: a user message and the steps that answer it.
type TurnID string

// Status is the state of a turn.
type Status string

// The turn states. Completed, Stopped, and Failed are final.
const (
	StatusQueued           Status = "queued"
	StatusRunning          Status = "running"
	StatusAwaitingApproval Status = "awaiting_approval"
	StatusCompleted        Status = "completed"
	StatusStopped          Status = "stopped"
	StatusFailed           Status = "failed"
)

// Final reports whether no more work happens on a turn in state s.
func (s Status) Final() bool {
	return s == StatusCompleted || s == StatusStopped || s == StatusFailed
}

// Thread is one conversation.
type Thread struct {
	ID string
	// Agent is the name of the agent that created it.
	Agent     string
	Meta      map[string]string
	CreatedAt time.Time
}

// StoredMessage is a message of a thread. Seq orders a thread's messages
// from 1; the store assigns it.
type StoredMessage struct {
	Seq       int64
	Turn      TurnID
	Message   ai.Message
	CreatedAt time.Time
}

// Page selects messages: those with Seq above After, at most Limit of them
// (0 means all), oldest first.
type Page struct {
	After int64
	Limit int
}

// Turn is the persisted state of one turn.
type Turn struct {
	ID       TurnID
	ThreadID string
	Agent    string
	Status   Status
	// Step counts the model calls the turn has made.
	Step int
	// Seq is the sequence number of the turn's last event.
	Seq   int64
	Usage ai.Usage
	// Approvals are the decisions the waiting step needs. SaveTurn adds
	// new ones as pending; only ResolveApproval changes them.
	Approvals []Approval
	Error     string
	// Version is 0 for a turn never saved. SaveTurn stores the turn only
	// when Version is the stored one, then increments it.
	Version   int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ApprovalStatus is the state of an approval.
type ApprovalStatus string

// The approval states.
const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalRejected ApprovalStatus = "rejected"
)

// Approval is a tool call that waits for, or got, a person's decision. Its
// ID is ApprovalID(Turn, CallID).
type Approval struct {
	ID       string
	Turn     TurnID
	ThreadID string
	CallID   string
	Tool     string
	Args     json.RawMessage
	Status   ApprovalStatus
	Reason   string
	// EditedArgs replace Args when the call runs.
	EditedArgs json.RawMessage
	Actor      string
	CreatedAt  time.Time
	ResolvedAt time.Time
}

// ApprovalID is the ID of the approval of tool call callID in turn.
func ApprovalID(turn TurnID, callID string) string { return string(turn) + ":" + callID }

// Decision is the answer to an approval: build it with Approve, Reject, or
// Edit.
type Decision struct {
	Approved bool
	Reason   string
	// Args, when set, replace the call's arguments.
	Args json.RawMessage
	// Actor is who decided. Empty: the audit actor of the context.
	Actor string
}

// Approve lets the call run as asked.
func Approve() Decision { return Decision{Approved: true} }

// Reject refuses the call; the model reads reason.
func Reject(reason string) Decision { return Decision{Reason: reason} }

// Edit lets the call run with args instead of the model's arguments.
func Edit(args json.RawMessage) Decision { return Decision{Approved: true, Args: args} }

// By returns d decided by actor.
func (d Decision) By(actor string) Decision { d.Actor = actor; return d }

// ThreadStore persists threads, their messages, and turns. Implementations
// must be safe for concurrent use.
type ThreadStore interface {
	CreateThread(ctx context.Context, t *Thread) error
	// Thread returns ErrNotFound for an unknown id.
	Thread(ctx context.Context, id string) (*Thread, error)
	// AppendMessages adds msgs to the thread in order, assigning their Seq
	// and Turn.
	AppendMessages(ctx context.Context, threadID string, turn TurnID, msgs ...StoredMessage) error
	Messages(ctx context.Context, threadID string, page Page) ([]StoredMessage, error)
	// SaveTurn stores t when t.Version is the stored version (0 for a new
	// turn) and increments t.Version; otherwise it returns ErrConflict. It
	// inserts approvals it has not seen as pending.
	SaveTurn(ctx context.Context, t *Turn) error
	// Turn returns the turn with its approvals, or ErrNotFound.
	Turn(ctx context.Context, id TurnID) (*Turn, error)
	// Approval returns one approval, or ErrNotFound.
	Approval(ctx context.Context, id string) (*Approval, error)
	// PendingApprovals lists a thread's undecided approvals, oldest first.
	PendingApprovals(ctx context.Context, threadID string) ([]Approval, error)
	// ResolveApproval records d on a pending approval and returns it. Of
	// concurrent calls on one approval exactly one succeeds; the others get
	// ErrAlreadyResolved.
	ResolveApproval(ctx context.Context, id string, d Decision) (*Approval, error)
}

// EventLog is a ThreadStore that also keeps every event of a turn, so a
// stream can be replayed after a reload or a reconnect.
type EventLog interface {
	// AppendEvent stores event seq of turn. A seq that is stored already
	// returns ErrConflict.
	AppendEvent(ctx context.Context, turn TurnID, seq int64, e ai.Event) error
	// Events yields the turn's events with Seq above after, in order.
	Events(ctx context.Context, turn TurnID, after int64) iter.Seq2[TurnEvent, error]
}

// TurnEvent is one event of a turn as event logs and pubsub carry it. The
// last one published for a run has a nil Event and the turn's Status (and
// Error, for a failed turn) instead.
type TurnEvent struct {
	Turn   TurnID
	Seq    int64
	Event  ai.Event
	Status Status
	Error  string
}

type wireTurnEvent struct {
	Turn   TurnID          `json:"turn"`
	Seq    int64           `json:"seq,omitempty"`
	Event  json.RawMessage `json:"event,omitempty"`
	Status Status          `json:"status,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// MarshalJSON encodes the event with MarshalEvent.
func (e TurnEvent) MarshalJSON() ([]byte, error) {
	w := wireTurnEvent{Turn: e.Turn, Seq: e.Seq, Status: e.Status, Error: e.Error}
	if e.Event != nil {
		b, err := MarshalEvent(e.Event)
		if err != nil {
			return nil, err
		}
		w.Event = b
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes an event encoded by MarshalJSON.
func (e *TurnEvent) UnmarshalJSON(b []byte) error {
	var w wireTurnEvent
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*e = TurnEvent{Turn: w.Turn, Seq: w.Seq, Status: w.Status, Error: w.Error}
	if len(w.Event) > 0 {
		ev, err := UnmarshalEvent(w.Event)
		if err != nil {
			return err
		}
		e.Event = ev
	}
	return nil
}

// MemoryStore returns a ThreadStore and EventLog kept in process memory,
// for tests and development.
func MemoryStore() *Memory {
	return &Memory{
		threads:   map[string]*Thread{},
		messages:  map[string][]StoredMessage{},
		turns:     map[TurnID]*Turn{},
		approvals: map[string]*Approval{},
		events:    map[TurnID][]TurnEvent{},
	}
}

// Memory is the store MemoryStore returns.
type Memory struct {
	mu        sync.Mutex
	threads   map[string]*Thread
	messages  map[string][]StoredMessage
	turns     map[TurnID]*Turn
	approvals map[string]*Approval
	order     []string
	events    map[TurnID][]TurnEvent
}

var (
	_ ThreadStore = (*Memory)(nil)
	_ EventLog    = (*Memory)(nil)
)

// CreateThread implements ThreadStore.
func (m *Memory) CreateThread(_ context.Context, t *Thread) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.threads[t.ID]; ok {
		return errors.New("agent: thread " + t.ID + " exists")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	c := *t
	c.Meta = cloneMap(t.Meta)
	m.threads[t.ID] = &c
	return nil
}

// Thread implements ThreadStore.
func (m *Memory) Thread(_ context.Context, id string) (*Thread, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.threads[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := *t
	c.Meta = cloneMap(t.Meta)
	return &c, nil
}

// AppendMessages implements ThreadStore.
func (m *Memory) AppendMessages(_ context.Context, threadID string, turn TurnID, msgs ...StoredMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.threads[threadID]; !ok {
		return ErrNotFound
	}
	cur := m.messages[threadID]
	for _, sm := range msgs {
		sm.Seq = int64(len(cur)) + 1
		sm.Turn = turn
		if sm.CreatedAt.IsZero() {
			sm.CreatedAt = time.Now().UTC()
		}
		cur = append(cur, sm)
	}
	m.messages[threadID] = cur
	return nil
}

// Messages implements ThreadStore.
func (m *Memory) Messages(_ context.Context, threadID string, page Page) ([]StoredMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []StoredMessage
	for _, sm := range m.messages[threadID] {
		if sm.Seq <= page.After {
			continue
		}
		out = append(out, sm)
		if page.Limit > 0 && len(out) == page.Limit {
			break
		}
	}
	return out, nil
}

// SaveTurn implements ThreadStore.
func (m *Memory) SaveTurn(_ context.Context, t *Turn) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.turns[t.ID]
	switch {
	case !ok && t.Version != 0, ok && cur.Version != t.Version:
		return ErrConflict
	}
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	t.Version++
	for _, a := range t.Approvals {
		if _, seen := m.approvals[a.ID]; seen {
			continue
		}
		a.Status = ApprovalPending
		if a.CreatedAt.IsZero() {
			a.CreatedAt = now
		}
		m.approvals[a.ID] = &a
		m.order = append(m.order, a.ID)
	}
	c := cloneTurn(t)
	c.Approvals = nil
	m.turns[t.ID] = c
	return nil
}

// Turn implements ThreadStore.
func (m *Memory) Turn(_ context.Context, id TurnID) (*Turn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.turns[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := cloneTurn(t)
	for _, aid := range m.order {
		if a := m.approvals[aid]; a.Turn == id {
			c.Approvals = append(c.Approvals, *a)
		}
	}
	return c, nil
}

// Approval implements ThreadStore.
func (m *Memory) Approval(_ context.Context, id string) (*Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := *a
	return &c, nil
}

// PendingApprovals implements ThreadStore.
func (m *Memory) PendingApprovals(_ context.Context, threadID string) ([]Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Approval
	for _, id := range m.order {
		if a := m.approvals[id]; a.ThreadID == threadID && a.Status == ApprovalPending {
			out = append(out, *a)
		}
	}
	return out, nil
}

// ResolveApproval implements ThreadStore.
func (m *Memory) ResolveApproval(_ context.Context, id string, d Decision) (*Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[id]
	if !ok {
		return nil, ErrNotFound
	}
	if a.Status != ApprovalPending {
		return nil, ErrAlreadyResolved
	}
	resolve(a, d, time.Now().UTC())
	c := *a
	return &c, nil
}

// resolve records d on a.
func resolve(a *Approval, d Decision, now time.Time) {
	a.Status = ApprovalRejected
	if d.Approved {
		a.Status = ApprovalApproved
	}
	a.Reason, a.EditedArgs, a.Actor, a.ResolvedAt = d.Reason, d.Args, d.Actor, now
}

// AppendEvent implements EventLog.
func (m *Memory) AppendEvent(_ context.Context, turn TurnID, seq int64, e ai.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	evs := m.events[turn]
	if n := len(evs); n > 0 && evs[n-1].Seq >= seq {
		return ErrConflict
	}
	m.events[turn] = append(evs, TurnEvent{Turn: turn, Seq: seq, Event: e})
	return nil
}

// Events implements EventLog.
func (m *Memory) Events(_ context.Context, turn TurnID, after int64) iter.Seq2[TurnEvent, error] {
	return func(yield func(TurnEvent, error) bool) {
		m.mu.Lock()
		evs := slices.Clone(m.events[turn])
		m.mu.Unlock()
		for _, e := range evs {
			if e.Seq <= after {
				continue
			}
			if !yield(e, nil) {
				return
			}
		}
	}
}

func cloneTurn(t *Turn) *Turn {
	c := *t
	c.Approvals = slices.Clone(t.Approvals)
	return &c
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	c := make(map[string]string, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}
