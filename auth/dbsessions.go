package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// WithTable sets the session table name. The default is fletch_sessions.
func WithTable(name string) SessionOption {
	return func(c *sessionConfig) { c.table = name }
}

// WithPostgres makes DBSessions use $1 placeholders instead of ?.
func WithPostgres() SessionOption {
	return func(c *sessionConfig) { c.postgres = true }
}

type dbSessions struct {
	db  *sql.DB
	cfg sessionConfig
	err error

	mu    sync.Mutex
	ready bool
}

// DBSessions returns a session store backed by the fletch_sessions table of
// db, which the app owns. It works with SQLite and, with WithPostgres,
// Postgres. The table is created on first use.
func DBSessions(db *sql.DB, opts ...SessionOption) SessionStore {
	s := &dbSessions{db: db, cfg: newSessionConfig(opts)}
	if db == nil {
		s.err = errors.New("auth: nil *sql.DB")
	} else if !identRe.MatchString(s.cfg.table) {
		s.err = fmt.Errorf("auth: invalid table name %q", s.cfg.table)
	}
	return s
}

func (s *dbSessions) q(query string) string {
	query = strings.ReplaceAll(query, "{t}", s.cfg.table)
	if !s.cfg.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *dbSessions) init(ctx context.Context) error {
	if s.err != nil {
		return s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return nil
	}
	blob := "BLOB"
	if s.cfg.postgres {
		blob = "TEXT"
	}
	_, err := s.db.ExecContext(ctx, s.q(`CREATE TABLE IF NOT EXISTS {t} (
		id TEXT PRIMARY KEY,
		subject TEXT NOT NULL,
		data `+blob+`,
		expires_at BIGINT
	)`))
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, s.q(`CREATE INDEX IF NOT EXISTS {t}_subject_idx ON {t} (subject)`)); err != nil {
		return err
	}
	s.ready = true
	return nil
}

func (s *dbSessions) Load(ctx context.Context, id string) (Session, error) {
	if err := s.init(ctx); err != nil {
		return Session{}, err
	}
	var (
		sess Session
		data sql.NullString
		exp  sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, s.q(`SELECT id, subject, data, expires_at FROM {t} WHERE id = ?`), id).
		Scan(&sess.ID, &sess.Subject, &data, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	if err := decodeSessionData(data, &sess); err != nil {
		return Session{}, err
	}
	if exp.Valid {
		sess.ExpiresAt = time.Unix(0, exp.Int64).UTC()
		if sess.expired(s.cfg.now()) {
			_, err := s.db.ExecContext(ctx, s.q(`DELETE FROM {t} WHERE id = ?`), id)
			if err != nil {
				return Session{}, err
			}
			return Session{}, ErrNotFound
		}
	}
	return sess, nil
}

func (s *dbSessions) Save(ctx context.Context, sess Session) error {
	if err := s.init(ctx); err != nil {
		return err
	}
	data, err := encodeSessionData(sess)
	if err != nil {
		return err
	}
	var exp sql.NullInt64
	if !sess.ExpiresAt.IsZero() {
		exp = sql.NullInt64{Int64: sess.ExpiresAt.UnixNano(), Valid: true}
	}
	_, err = s.db.ExecContext(ctx, s.q(`INSERT INTO {t} (id, subject, data, expires_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET subject = excluded.subject, data = excluded.data, expires_at = excluded.expires_at`),
		sess.ID, sess.Subject, data, exp)
	return err
}

func (s *dbSessions) Touch(ctx context.Context, id string, exp time.Time) error {
	if err := s.init(ctx); err != nil {
		return err
	}
	var e sql.NullInt64
	if !exp.IsZero() {
		e = sql.NullInt64{Int64: exp.UnixNano(), Valid: true}
	}
	res, err := s.db.ExecContext(ctx,
		s.q(`UPDATE {t} SET expires_at = ? WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`),
		e, id, s.cfg.now().UnixNano())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *dbSessions) Prune(ctx context.Context, before time.Time) (int64, error) {
	if err := s.init(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, s.q(`DELETE FROM {t} WHERE expires_at IS NOT NULL AND expires_at <= ?`), before.UnixNano())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *dbSessions) Delete(ctx context.Context, id string) error {
	if err := s.init(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.q(`DELETE FROM {t} WHERE id = ?`), id)
	return err
}

func (s *dbSessions) DeleteByUser(ctx context.Context, userID string) error {
	if err := s.init(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.q(`DELETE FROM {t} WHERE subject = ?`), userID)
	return err
}

func (s *dbSessions) ListByUser(ctx context.Context, userID string) ([]Session, error) {
	if err := s.init(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		s.q(`SELECT id, subject, data, expires_at FROM {t} WHERE subject = ? AND (expires_at IS NULL OR expires_at > ?)`),
		userID, s.cfg.now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var (
			sess Session
			data sql.NullString
			exp  sql.NullInt64
		)
		if err := rows.Scan(&sess.ID, &sess.Subject, &data, &exp); err != nil {
			return nil, err
		}
		if err := decodeSessionData(data, &sess); err != nil {
			return nil, err
		}
		if exp.Valid {
			sess.ExpiresAt = time.Unix(0, exp.Int64).UTC()
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	SortSessions(out)
	return out, nil
}

func (s *dbSessions) Describe() Description {
	return Description{Provider: "auth.dbsessions", Settings: map[string]string{"table": s.cfg.table}}
}

// The data column holds Session.Data as a JSON object. AuthTime and AMR ride
// in it under reserved keys, so tables made before they existed keep working.
const (
	authTimeDataKey = "fletch:auth_time"
	amrDataKey      = "fletch:amr"
)

func encodeSessionData(sess Session) (sql.NullString, error) {
	m := sess.Data
	if !sess.AuthTime.IsZero() || len(sess.AMR) > 0 {
		m = maps.Clone(sess.Data)
		if m == nil {
			m = map[string]string{}
		}
		if !sess.AuthTime.IsZero() {
			m[authTimeDataKey] = strconv.FormatInt(sess.AuthTime.UnixNano(), 10)
		}
		if len(sess.AMR) > 0 {
			m[amrDataKey] = strings.Join(sess.AMR, " ")
		}
	}
	if len(m) == 0 {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func decodeSessionData(data sql.NullString, sess *Session) error {
	if !data.Valid || data.String == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(data.String), &sess.Data); err != nil {
		return fmt.Errorf("auth: decode session data: %w", err)
	}
	if v, ok := sess.Data[authTimeDataKey]; ok {
		if ns, err := strconv.ParseInt(v, 10, 64); err == nil {
			sess.AuthTime = time.Unix(0, ns).UTC()
		}
		delete(sess.Data, authTimeDataKey)
	}
	if v, ok := sess.Data[amrDataKey]; ok {
		sess.AMR = strings.Fields(v)
		delete(sess.Data, amrDataKey)
	}
	if len(sess.Data) == 0 {
		sess.Data = nil
	}
	return nil
}
