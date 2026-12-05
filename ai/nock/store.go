// Package ainock stores agent threads, turns, approvals, and run events in
// SQL through nock, on SQLite or Postgres.
//
//	store := ainock.Store(db)
//	assistant, err := agent.New("assistant", model, agent.WithStore(store))
//
// The tables are declared in Tables for `fletch db generate`; SQL returns
// their DDL for apps that manage migrations another way.
package ainock

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
)

// SchemaSource is schema.go, for scaffolds that copy the table
// declarations into an app module.
//
//go:embed schema.go
var SchemaSource []byte

// SQL returns the DDL that creates Tables in an empty database of dialect
// d, and the DDL that drops them.
func SQL(d nock.Dialect) (up, down string, err error) {
	next := &diff.Schema{}
	for _, t := range Tables {
		next.Tables = append(next.Tables, t.Spec())
	}
	res, err := diff.Generate(&diff.Schema{}, next, diff.Options{Dialect: diff.Dialect(d)})
	if err != nil {
		return "", "", err
	}
	return res.Up, res.Down, nil
}

// CreateTables creates Tables in db, for tests and apps without
// migrations.
func CreateTables(ctx context.Context, db nock.Executor) error {
	up, _, err := SQL(db.Dialect())
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, up)
	return err
}

// ThreadStore is an agent.ThreadStore and agent.EventLog on SQL tables.
// It is safe for concurrent use.
type ThreadStore struct {
	db nock.DB
}

var (
	_ agent.ThreadStore = (*ThreadStore)(nil)
	_ agent.EventLog    = (*ThreadStore)(nil)
)

// Store returns a ThreadStore on db, whose tables must exist.
func Store(db nock.DB) *ThreadStore { return &ThreadStore{db: db} }

func exec(ctx context.Context, ex nock.Executor, query string, args ...any) (sql.Result, error) {
	return nock.Exec(ctx, ex, nock.Raw(query, args...))
}

func queryRows(ctx context.Context, ex nock.Executor, query string, args ...any) (*sql.Rows, error) {
	q, a, err := nock.Raw(query, args...).ToSQL(ex.Dialect())
	if err != nil {
		return nil, err
	}
	return ex.QueryContext(ctx, q, a...)
}

func now() time.Time { return time.Now().UTC() }

func scanTime(v any) (time.Time, error) {
	t, err := nock.ScanTime(v)
	return t.UTC(), err
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// CreateThread implements agent.ThreadStore.
func (s *ThreadStore) CreateThread(ctx context.Context, t *agent.Thread) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now()
	}
	var meta any
	if t.Meta != nil {
		b, err := json.Marshal(t.Meta)
		if err != nil {
			return err
		}
		meta = string(b)
	}
	_, err := exec(ctx, s.db, `INSERT INTO ai_threads (id, agent, meta, created_at) VALUES (?, ?, ?, ?)`, t.ID, t.Agent, meta, t.CreatedAt)
	return err
}

// Thread implements agent.ThreadStore.
func (s *ThreadStore) Thread(ctx context.Context, id string) (*agent.Thread, error) {
	rows, err := queryRows(ctx, s.db, `SELECT id, agent, meta, created_at FROM ai_threads WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, agent.ErrNotFound
	}
	var t agent.Thread
	var meta []byte
	var created any
	if err := rows.Scan(&t.ID, &t.Agent, &meta, &created); err != nil {
		return nil, err
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &t.Meta); err != nil {
			return nil, err
		}
	}
	if t.CreatedAt, err = scanTime(created); err != nil {
		return nil, err
	}
	return &t, rows.Err()
}

// AppendMessages implements agent.ThreadStore.
func (s *ThreadStore) AppendMessages(ctx context.Context, threadID string, turn agent.TurnID, msgs ...agent.StoredMessage) error {
	bodies := make([]string, len(msgs))
	for i, m := range msgs {
		b, err := agent.MarshalMessage(m.Message)
		if err != nil {
			return err
		}
		bodies[i] = string(b)
	}
	return nock.Tx(ctx, s.db, func(tx nock.Executor) error {
		n, err := nock.Scalar[int64](ctx, tx, nock.Raw(`SELECT COUNT(*) FROM ai_threads WHERE id = ?`, threadID))
		if err != nil {
			return err
		}
		if n == 0 {
			return agent.ErrNotFound
		}
		last, err := nock.Scalar[int64](ctx, tx, nock.Raw(`SELECT COALESCE(MAX(seq), 0) FROM ai_messages WHERE thread_id = ?`, threadID))
		if err != nil {
			return err
		}
		for i, m := range msgs {
			created := m.CreatedAt
			if created.IsZero() {
				created = now()
			}
			if _, err := exec(ctx, tx, `INSERT INTO ai_messages (thread_id, seq, turn_id, message, created_at) VALUES (?, ?, ?, ?, ?)`, threadID, last+int64(i)+1, string(turn), bodies[i], created); err != nil {
				return err
			}
		}
		return nil
	})
}

// Messages implements agent.ThreadStore.
func (s *ThreadStore) Messages(ctx context.Context, threadID string, page agent.Page) ([]agent.StoredMessage, error) {
	query := `SELECT seq, turn_id, message, created_at FROM ai_messages WHERE thread_id = ? AND seq > ? ORDER BY seq`
	args := []any{threadID, page.After}
	if page.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, page.Limit)
	}
	rows, err := queryRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agent.StoredMessage
	for rows.Next() {
		var sm agent.StoredMessage
		var turn string
		var body []byte
		var created any
		if err := rows.Scan(&sm.Seq, &turn, &body, &created); err != nil {
			return nil, err
		}
		sm.Turn = agent.TurnID(turn)
		if sm.Message, err = agent.UnmarshalMessage(body); err != nil {
			return nil, err
		}
		if sm.CreatedAt, err = scanTime(created); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

type usage struct {
	Input      int `json:"input,omitempty"`
	Output     int `json:"output,omitempty"`
	CacheRead  int `json:"cache_read,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`
	Reasoning  int `json:"reasoning,omitempty"`
}

// SaveTurn implements agent.ThreadStore. The version check and the new
// approvals commit together.
func (s *ThreadStore) SaveTurn(ctx context.Context, t *agent.Turn) error {
	u, err := json.Marshal(usage(t.Usage))
	if err != nil {
		return err
	}
	ts := now()
	created := t.CreatedAt
	if created.IsZero() {
		created = ts
	}
	err = nock.Tx(ctx, s.db, func(tx nock.Executor) error {
		if t.Version == 0 {
			res, err := exec(ctx, tx, `INSERT INTO ai_turns (id, thread_id, agent, status, step, seq, usage, error, version, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?) ON CONFLICT (id) DO NOTHING`,
				string(t.ID), t.ThreadID, t.Agent, string(t.Status), t.Step, t.Seq, string(u), t.Error, created, ts)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return errors.Join(agent.ErrConflict, err)
			}
		} else {
			res, err := exec(ctx, tx, `UPDATE ai_turns SET status = ?, step = ?, seq = ?, usage = ?, error = ?, version = version + 1, updated_at = ?
				WHERE id = ? AND version = ?`,
				string(t.Status), t.Step, t.Seq, string(u), t.Error, ts, string(t.ID), t.Version)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return errors.Join(agent.ErrConflict, err)
			}
		}
		for i, a := range t.Approvals {
			if _, err := exec(ctx, tx, `INSERT INTO ai_approvals (id, turn_id, thread_id, position, call_id, tool, args, status, reason, edited_args, actor, created_at, resolved_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', NULL, '', ?, NULL) ON CONFLICT (id) DO NOTHING`,
				a.ID, string(t.ID), t.ThreadID, i, a.CallID, a.Tool, string(rawOrNull(a.Args)), string(agent.ApprovalPending), ts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	t.CreatedAt, t.UpdatedAt = created, ts
	t.Version++
	return nil
}

func rawOrNull(b json.RawMessage) json.RawMessage {
	if len(b) == 0 || !json.Valid(b) {
		return json.RawMessage("null")
	}
	return b
}

// Turn implements agent.ThreadStore.
func (s *ThreadStore) Turn(ctx context.Context, id agent.TurnID) (*agent.Turn, error) {
	rows, err := queryRows(ctx, s.db, `SELECT id, thread_id, agent, status, step, seq, usage, error, version, created_at, updated_at FROM ai_turns WHERE id = ?`, string(id))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, agent.ErrNotFound
	}
	var t agent.Turn
	var tid, status string
	var u []byte
	var created, updated any
	if err := rows.Scan(&tid, &t.ThreadID, &t.Agent, &status, &t.Step, &t.Seq, &u, &t.Error, &t.Version, &created, &updated); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	t.ID, t.Status = agent.TurnID(tid), agent.Status(status)
	var wu usage
	if err := json.Unmarshal(u, &wu); err != nil {
		return nil, err
	}
	t.Usage = ai.Usage(wu)
	if t.CreatedAt, err = scanTime(created); err != nil {
		return nil, err
	}
	if t.UpdatedAt, err = scanTime(updated); err != nil {
		return nil, err
	}
	if t.Approvals, err = s.approvals(ctx, `turn_id = ?`, string(id)); err != nil {
		return nil, err
	}
	return &t, nil
}

const approvalColumns = `id, turn_id, thread_id, call_id, tool, args, status, reason, edited_args, actor, created_at, resolved_at`

func (s *ThreadStore) approvals(ctx context.Context, where string, args ...any) ([]agent.Approval, error) {
	rows, err := queryRows(ctx, s.db, `SELECT `+approvalColumns+` FROM ai_approvals WHERE `+where+` ORDER BY created_at, position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agent.Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func scanApproval(rows *sql.Rows) (*agent.Approval, error) {
	var a agent.Approval
	var turn, status string
	var args, edited []byte
	var created, resolved any
	if err := rows.Scan(&a.ID, &turn, &a.ThreadID, &a.CallID, &a.Tool, &args, &status, &a.Reason, &edited, &a.Actor, &created, &resolved); err != nil {
		return nil, err
	}
	a.Turn, a.Status = agent.TurnID(turn), agent.ApprovalStatus(status)
	if string(args) != "null" {
		a.Args = json.RawMessage(args)
	}
	if len(edited) > 0 {
		a.EditedArgs = json.RawMessage(edited)
	}
	var err error
	if a.CreatedAt, err = scanTime(created); err != nil {
		return nil, err
	}
	if resolved != nil {
		if a.ResolvedAt, err = scanTime(resolved); err != nil {
			return nil, err
		}
	}
	return &a, nil
}

// Approval implements agent.ThreadStore.
func (s *ThreadStore) Approval(ctx context.Context, id string) (*agent.Approval, error) {
	out, err := s.approvals(ctx, `id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, agent.ErrNotFound
	}
	return &out[0], nil
}

// PendingApprovals implements agent.ThreadStore.
func (s *ThreadStore) PendingApprovals(ctx context.Context, threadID string) ([]agent.Approval, error) {
	return s.approvals(ctx, `thread_id = ? AND status = ?`, threadID, string(agent.ApprovalPending))
}

// ResolveApproval implements agent.ThreadStore. The update matches only a
// pending approval, so of concurrent decisions one changes the row and the
// others change nothing.
func (s *ThreadStore) ResolveApproval(ctx context.Context, id string, d agent.Decision) (*agent.Approval, error) {
	status := agent.ApprovalRejected
	if d.Approved {
		status = agent.ApprovalApproved
	}
	res, err := exec(ctx, s.db, `UPDATE ai_approvals SET status = ?, reason = ?, edited_args = ?, actor = ?, resolved_at = ? WHERE id = ? AND status = ?`,
		string(status), d.Reason, nullJSON(d.Args), d.Actor, now(), id, string(agent.ApprovalPending))
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	a, err := s.Approval(ctx, id)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, agent.ErrAlreadyResolved
	}
	return a, nil
}

// AppendEvent implements agent.EventLog.
func (s *ThreadStore) AppendEvent(ctx context.Context, turn agent.TurnID, seq int64, e ai.Event) error {
	b, err := agent.MarshalEvent(e)
	if err != nil {
		return err
	}
	res, err := exec(ctx, s.db, `INSERT INTO ai_turn_events (turn_id, seq, event, created_at) VALUES (?, ?, ?, ?) ON CONFLICT (turn_id, seq) DO NOTHING`, string(turn), seq, string(b), now())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(fmt.Errorf("%w: event %d of turn %s exists", agent.ErrConflict, seq, turn), err)
	}
	return nil
}

// Events implements agent.EventLog.
func (s *ThreadStore) Events(ctx context.Context, turn agent.TurnID, after int64) iter.Seq2[agent.TurnEvent, error] {
	return func(yield func(agent.TurnEvent, error) bool) {
		rows, err := queryRows(ctx, s.db, `SELECT seq, event FROM ai_turn_events WHERE turn_id = ? AND seq > ? ORDER BY seq`, string(turn), after)
		if err != nil {
			yield(agent.TurnEvent{}, err)
			return
		}
		var evs []agent.TurnEvent
		for rows.Next() {
			var seq int64
			var body []byte
			if err := rows.Scan(&seq, &body); err != nil {
				_ = rows.Close()
				yield(agent.TurnEvent{}, err)
				return
			}
			e, err := agent.UnmarshalEvent(body)
			if err != nil {
				_ = rows.Close()
				yield(agent.TurnEvent{}, err)
				return
			}
			evs = append(evs, agent.TurnEvent{Turn: turn, Seq: seq, Event: e})
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			yield(agent.TurnEvent{}, err)
			return
		}
		for _, e := range evs {
			if !yield(e, nil) {
				return
			}
		}
	}
}
