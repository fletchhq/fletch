// Package postgres is an audit.Recorder that writes to an append-only
// Postgres table. SchemaSQL installs triggers that make UPDATE, DELETE and
// TRUNCATE fail, so the application role cannot rewrite history.
package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/fletchhq/fletch/audit"
	"github.com/jackc/pgx/v5/pgconn"
)

// SchemaSQL returns the DDL for fletch_audit_log and its append-only
// triggers. It is safe to run again.
//
// The triggers stop the application's normal statements. A table owner or
// superuser can still drop them, so run the app as a role that owns nothing
// and has only INSERT and SELECT on the table.
func SchemaSQL() string {
	return `CREATE TABLE IF NOT EXISTS fletch_audit_log (
    id          bigserial   PRIMARY KEY,
    occurred_at timestamptz NOT NULL,
    actor       text        NOT NULL DEFAULT '',
    action      text        NOT NULL,
    resource    text        NOT NULL DEFAULT '',
    outcome     text        NOT NULL CHECK (outcome IN ('success', 'failure', 'denied')),
    request_id  text        NOT NULL DEFAULT '',
    ip          text        NOT NULL DEFAULT '',
    metadata    jsonb       NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX IF NOT EXISTS fletch_audit_log_occurred_at_idx ON fletch_audit_log (occurred_at);
CREATE INDEX IF NOT EXISTS fletch_audit_log_actor_idx ON fletch_audit_log (actor, occurred_at);
CREATE INDEX IF NOT EXISTS fletch_audit_log_resource_idx ON fletch_audit_log (resource, occurred_at);

CREATE OR REPLACE FUNCTION fletch_audit_log_append_only() RETURNS trigger AS $fn$
BEGIN
    RAISE EXCEPTION 'fletch_audit_log is append-only: % is not allowed', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$fn$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS fletch_audit_log_no_change ON fletch_audit_log;
CREATE TRIGGER fletch_audit_log_no_change
    BEFORE UPDATE OR DELETE ON fletch_audit_log
    FOR EACH ROW EXECUTE FUNCTION fletch_audit_log_append_only();

DROP TRIGGER IF EXISTS fletch_audit_log_no_truncate ON fletch_audit_log;
CREATE TRIGGER fletch_audit_log_no_truncate
    BEFORE TRUNCATE ON fletch_audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION fletch_audit_log_append_only();
`
}

// DB is the subset of *pgxpool.Pool (and pgx.Conn, pgx.Tx) the recorder uses.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Recorder writes audit events to fletch_audit_log.
type Recorder struct{ db DB }

var _ audit.Recorder = (*Recorder)(nil)

// New returns a Recorder over db, usually a *pgxpool.Pool. Create the table
// with SchemaSQL first. It does no I/O.
func New(db DB) *Recorder { return &Recorder{db: db} }

const insertSQL = `INSERT INTO fletch_audit_log (occurred_at, actor, action, resource, outcome, request_id, ip, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`

// Record implements audit.Recorder.
func (r *Recorder) Record(ctx context.Context, e audit.Event) error {
	e = e.WithDefaults()
	if err := e.Validate(); err != nil {
		return err
	}
	meta := []byte("{}")
	if len(e.Metadata) > 0 {
		b, err := json.Marshal(e.Metadata)
		if err != nil {
			return fmt.Errorf("audit/postgres: metadata: %w", err)
		}
		meta = b
	}
	if _, err := r.db.Exec(ctx, insertSQL, e.Time, e.Actor, e.Action, e.Resource, string(e.Outcome), e.RequestID, e.IP, string(meta)); err != nil {
		return fmt.Errorf("audit/postgres: %w", err)
	}
	return nil
}
