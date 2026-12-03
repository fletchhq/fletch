package postgres

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeDB struct {
	sql  string
	args []any
	err  error
}

func (f *fakeDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.sql, f.args = sql, args
	return pgconn.NewCommandTag("INSERT 0 1"), f.err
}

func TestRecordArguments(t *testing.T) {
	db := &fakeDB{}
	ts := time.Date(2026, 12, 2, 10, 0, 0, 0, time.FixedZone("x", 3600))
	err := New(db).Record(context.Background(), audit.Event{Actor: "u1", Action: "a.b", Resource: "r/1", RequestID: "rid", IP: "1.2.3.4", Time: ts, Metadata: map[string]any{"n": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if !db.args[0].(time.Time).Equal(ts) || db.args[0].(time.Time).Location() != time.UTC || db.args[4] != "success" || db.args[7] != `{"n":1}` {
		t.Fatalf("%v", db.args)
	}
	if err := New(db).Record(context.Background(), audit.Event{}); !errors.Is(err, audit.ErrInvalidEvent) {
		t.Fatalf("%v", err)
	}
	if err := New(db).Record(context.Background(), audit.Event{Action: "x", Metadata: map[string]any{"f": func() {}}}); err == nil {
		t.Fatal("unencodable metadata should fail")
	}
	db.err = errors.New("down")
	if err := New(db).Record(context.Background(), audit.Event{Action: "x"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestSchemaSQLHasAppendOnlyTriggers(t *testing.T) {
	q := SchemaSQL()
	for _, want := range []string{"fletch_audit_log", "BEFORE UPDATE OR DELETE", "BEFORE TRUNCATE", "RAISE EXCEPTION", "restrict_violation"} {
		if !strings.Contains(q, want) {
			t.Errorf("schema lacks %q", want)
		}
	}
}

func TestLiveAppendOnly(t *testing.T) {
	dsn := os.Getenv("FLETCH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, SchemaSQL()); err != nil {
			t.Fatalf("schema run %d: %v", i+1, err)
		}
	}
	rec := New(pool)
	if err := rec.Record(ctx, audit.Event{Actor: "u1", Action: "invoice.void", Resource: "invoice/9", Outcome: audit.Denied, Metadata: map[string]any{"reason": "locked"}}); err != nil {
		t.Fatal(err)
	}
	var actor, outcome, reason string
	if err := pool.QueryRow(ctx, `SELECT actor, outcome, metadata->>'reason' FROM fletch_audit_log WHERE resource = 'invoice/9' ORDER BY id DESC LIMIT 1`).Scan(&actor, &outcome, &reason); err != nil {
		t.Fatal(err)
	}
	if actor != "u1" || outcome != "denied" || reason != "locked" {
		t.Fatalf("%s %s %s", actor, outcome, reason)
	}
	for _, stmt := range []string{
		`UPDATE fletch_audit_log SET actor = 'evil'`,
		`DELETE FROM fletch_audit_log`,
		`TRUNCATE fletch_audit_log`,
	} {
		_, err := pool.Exec(ctx, stmt)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "23001" || !strings.Contains(pe.Message, "append-only") {
			t.Errorf("%s: want an append-only violation, got %v", stmt, err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM fletch_audit_log WHERE resource = 'invoice/9'`).Scan(&n); err != nil || n < 1 {
		t.Fatalf("rows vanished: %d %v", n, err)
	}
}
