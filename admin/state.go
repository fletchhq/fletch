package admin

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// StateStore keeps what a panel remembers between requests: saved views,
// column choices, action runs, and the upload ledger. MemoryState is the
// default without WithDB; NockState keeps it in the tables of Tables.
type StateStore interface {
	// SavedViews lists subject's views of resource plus the views others
	// shared with the panel, sorted by name.
	SavedViews(ctx context.Context, panel, resource, subject string) ([]SavedView, error)
	// SaveView creates or replaces the view with v.ID.
	SaveView(ctx context.Context, v SavedView) error
	// DeleteView deletes a view; ErrNotFound when there is none.
	DeleteView(ctx context.Context, id string) error
	// Columns returns subject's visible columns of resource, or nil when
	// they never chose.
	Columns(ctx context.Context, panel, resource, subject string) ([]string, error)
	SetColumns(ctx context.Context, panel, resource, subject string, cols []string) error
	// BeginRun records r and returns it with true, or returns the run
	// already recorded under r.ID with false, so a double submit gets the
	// first run.
	BeginRun(ctx context.Context, r RunRecord) (RunRecord, bool, error)
	// UpdateRun applies u and moves UpdatedAt, even when u is empty, which
	// makes it the heartbeat. ErrNotFound when there is no such run.
	UpdateRun(ctx context.Context, id string, u RunUpdate) error
	// Run returns a run; ErrNotFound when there is none.
	Run(ctx context.Context, id string) (RunRecord, error)
	Uploads() UploadLedger
}

// SavedView is an index query a user saved under a name.
type SavedView struct {
	ID       string
	Panel    string
	Resource string
	// Subject is the owner.
	Subject string
	Name    string
	// Query is the index URL query, such as "q=bolt&sort=-price_cents".
	Query   string
	Columns []string
	// Shared shows the view to everyone in the panel.
	Shared    bool
	CreatedAt time.Time
}

// RunState is where an action run is.
type RunState string

const (
	RunQueued    RunState = "queued"
	RunRunning   RunState = "running"
	RunRetrying  RunState = "retrying"
	RunSucceeded RunState = "succeeded"
	RunFailed    RunState = "failed"
)

// RunProgress is how far a run is. It is set, never added to, so a
// redelivered job reports the same numbers.
type RunProgress struct {
	Done, Total int
	Note        string
}

// RunRecord is one action run.
type RunRecord struct {
	ID       string
	Panel    string
	Resource string
	Action   string
	Subject  string
	State    RunState
	RunProgress
	// Result is the outcome shown to the user, such as a toast.
	Result    string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// RunUpdate changes a run. Zero fields leave the run as it is.
type RunUpdate struct {
	State    RunState
	Progress *RunProgress
	Result   string
	Error    string
}

// UploadLedger tracks uploads from the moment a key is minted until a save
// commits it, so abandoned objects can be swept.
type UploadLedger interface {
	// Begin records an uncommitted upload. A key already recorded is an
	// error.
	Begin(ctx context.Context, u UploadRecord) error
	// Get returns an upload; ErrNotFound when there is none.
	Get(ctx context.Context, key string) (UploadRecord, error)
	// Commit marks an upload as saved; ErrNotFound when there is none.
	Commit(ctx context.Context, key string) error
	// Sweep removes and returns the uncommitted uploads begun before t, for
	// the caller to delete from storage.
	Sweep(ctx context.Context, before time.Time) ([]UploadRecord, error)
}

// UploadRecord is one upload in the ledger.
type UploadRecord struct {
	Key         string
	Panel       string
	Resource    string
	Field       string
	Subject     string
	ContentType string
	Size        int64
	Committed   bool
	CreatedAt   time.Time
}

var (
	errNoID          = errors.New("admin: state record needs an ID")
	errUploadExists  = errors.New("admin: upload key is already recorded")
	errNoUploadKey   = errors.New("admin: upload needs a key")
	errRunIncomplete = errors.New("admin: run needs an ID, panel, and action")
)

func checkRun(r RunRecord) error {
	if r.ID == "" || r.Panel == "" || r.Action == "" {
		return errRunIncomplete
	}
	return nil
}

func applyRun(r *RunRecord, u RunUpdate, now time.Time) {
	if u.State != "" {
		r.State = u.State
	}
	if u.Progress != nil {
		r.RunProgress = *u.Progress
	}
	if u.Result != "" {
		r.Result = u.Result
	}
	if u.Error != "" {
		r.Error = u.Error
	}
	r.UpdatedAt = now
}

func sortViews(vs []SavedView) {
	sort.SliceStable(vs, func(i, j int) bool {
		if a, b := strings.ToLower(vs[i].Name), strings.ToLower(vs[j].Name); a != b {
			return a < b
		}
		return vs[i].ID < vs[j].ID
	})
}

// MemoryState returns a StateStore in process memory: one process only,
// lost on restart.
func MemoryState() StateStore {
	return &memState{
		views: map[string]SavedView{}, cols: map[[3]string][]string{},
		runs: map[string]RunRecord{}, uploads: &memUploads{m: map[string]UploadRecord{}},
	}
}

type memState struct {
	mu      sync.Mutex
	views   map[string]SavedView
	cols    map[[3]string][]string
	runs    map[string]RunRecord
	uploads *memUploads
}

func (s *memState) SavedViews(_ context.Context, panel, resource, subject string) ([]SavedView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SavedView
	for _, v := range s.views {
		if v.Panel == panel && v.Resource == resource && (v.Subject == subject || v.Shared) {
			v.Columns = slices.Clone(v.Columns)
			out = append(out, v)
		}
	}
	sortViews(out)
	return out, nil
}

func (s *memState) SaveView(_ context.Context, v SavedView) error {
	if v.ID == "" {
		return errNoID
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now()
	}
	v.Columns = slices.Clone(v.Columns)
	s.mu.Lock()
	s.views[v.ID] = v
	s.mu.Unlock()
	return nil
}

func (s *memState) DeleteView(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.views[id]; !ok {
		return ErrNotFound
	}
	delete(s.views, id)
	return nil
}

func (s *memState) Columns(_ context.Context, panel, resource, subject string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cols[[3]string{panel, resource, subject}]), nil
}

func (s *memState) SetColumns(_ context.Context, panel, resource, subject string, cols []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cols[[3]string{panel, resource, subject}] = append([]string{}, cols...)
	return nil
}

func (s *memState) BeginRun(_ context.Context, r RunRecord) (RunRecord, bool, error) {
	if err := checkRun(r); err != nil {
		return RunRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if got, ok := s.runs[r.ID]; ok {
		return got, false, nil
	}
	if r.State == "" {
		r.State = RunQueued
	}
	t := now()
	r.CreatedAt, r.UpdatedAt = t, t
	s.runs[r.ID] = r
	return r, true, nil
}

func (s *memState) UpdateRun(_ context.Context, id string, u RunUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return ErrNotFound
	}
	applyRun(&r, u, now())
	s.runs[id] = r
	return nil
}

func (s *memState) Run(_ context.Context, id string) (RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return RunRecord{}, ErrNotFound
	}
	return r, nil
}

func (s *memState) Uploads() UploadLedger { return s.uploads }

type memUploads struct {
	mu sync.Mutex
	m  map[string]UploadRecord
}

func (l *memUploads) Begin(_ context.Context, u UploadRecord) error {
	if u.Key == "" {
		return errNoUploadKey
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.m[u.Key]; ok {
		return errUploadExists
	}
	u.Committed = false
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now()
	}
	l.m[u.Key] = u
	return nil
}

func (l *memUploads) Get(_ context.Context, key string) (UploadRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u, ok := l.m[key]
	if !ok {
		return UploadRecord{}, ErrNotFound
	}
	return u, nil
}

func (l *memUploads) Commit(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	u, ok := l.m[key]
	if !ok {
		return ErrNotFound
	}
	u.Committed = true
	l.m[key] = u
	return nil
}

func (l *memUploads) Sweep(_ context.Context, before time.Time) ([]UploadRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []UploadRecord
	for k, u := range l.m {
		if !u.Committed && u.CreatedAt.Before(before) {
			out = append(out, u)
			delete(l.m, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
