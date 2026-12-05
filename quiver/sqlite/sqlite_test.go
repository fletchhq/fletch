package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
	"github.com/fletchhq/fletch/quiver/sqlite"
	_ "modernc.org/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "q.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func beginSQL(db func() *sql.DB) quivertest.TxFunc {
	return func(t *testing.T, _ quiver.Driver) (any, func() error, func() error) {
		t.Helper()

		tx, err := db().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return tx, tx.Commit, tx.Rollback
	}
}

func TestDriverContract(t *testing.T) {
	var db *sql.DB
	quivertest.RunDriverSuite(t, func(t *testing.T, _ func() time.Time) quiver.Driver {
		t.Helper()

		db = openDB(t)
		d := sqlite.NewDriver(db)
		if err := d.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		return d
	}, quivertest.WithTx(beginSQL(func() *sql.DB { return db })))
}

// noTx is a memory driver without transactions, so the outbox supplies
// them.
type noTx struct{ *quiver.MemoryDriver }

func (noTx) Describe() quiver.Description {
	return quiver.Description{Provider: "memory-no-tx", Capabilities: []string{"unique", "schedule", "admin"}}
}

func TestOutboxGivesTxToDriversWithout(t *testing.T) {
	db := openDB(t)
	quivertest.RunDriverSuite(t, func(*testing.T, func() time.Time) quiver.Driver { return noTx{quiver.NewMemoryDriver()} },
		quivertest.WithQueueOptions(func(*testing.T) []quiver.Option { return []quiver.Option{quiver.WithOutbox(db)} }),
		quivertest.WithTx(beginSQL(func() *sql.DB { return db })))
}

func TestOutboxRelaysOnlyCommittedJobs(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	clk := quivertest.NewVirtualClock(quivertest.Start)
	q := quiver.New(noTx{quiver.NewMemoryDriver()}, quiver.WithOutbox(db), quiver.WithClock(clk.Now))
	if !slices.Contains(q.Describe().Capabilities, "tx") || q.Describe().Settings["outbox"] != "quiver_outbox" {
		t.Fatalf("describe = %+v", q.Describe())
	}
	var got []string
	q.HandleRaw("k", func(_ context.Context, j *quiver.RawJob) error { got = append(got, j.Meta["n"]); return nil })
	for i, commit := range []bool{true, false, true} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.EnqueueRawTx(ctx, tx, quiver.EnqueueItem{Kind: "k", Options: quiver.EnqueueOptions{Meta: map[string]string{"n": strconv.Itoa(i)}}}); err != nil {
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if n, err := q.RunDue(ctx); err != nil || n != 2 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	if !slices.Equal(got, []string{"0", "2"}) {
		t.Fatalf("relayed %v", got)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM quiver_outbox`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("outbox rows left = %d, %v", left, err)
	}
}

func TestUpgradesV1Table(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	for _, stmt := range []string{
		`CREATE TABLE quiver_jobs (id TEXT PRIMARY KEY, seq INTEGER NOT NULL, kind TEXT NOT NULL, payload BLOB NOT NULL,
			attempt INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL, visible_at INTEGER NOT NULL,
			dead INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX quiver_jobs_visible ON quiver_jobs (dead, visible_at, seq)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	at := quivertest.Start.UnixNano()
	if _, err := db.Exec(`INSERT INTO quiver_jobs VALUES ('a', 1, 'k', '{"n":1}', 0, 3, ?, 0, ''), ('b', 2, 'k', 'raw', 3, 3, ?, 1, 'boom')`, at, at); err != nil {
		t.Fatal(err)
	}
	q := sqlite.New(db, quiver.WithClock(func() time.Time { return quivertest.Start.Add(time.Minute) }))
	var payload string
	q.HandleRaw("k", func(_ context.Context, j *quiver.RawJob) error { payload = string(j.Payload); return nil })
	if n, err := q.RunDue(ctx); err != nil || n != 1 || payload != `{"n":1}` {
		t.Fatalf("RunDue = %d, %v, payload %q", n, err, payload)
	}
	b, err := q.(quiver.Manager).Job(ctx, "b")
	if err != nil || b.State != quiver.JobFailed || b.Error != "boom" || string(b.Payload) != `"raw"` {
		t.Fatalf("buried v1 job = %+v, %v", b, err)
	}
	var kept int
	if err := db.QueryRow(`SELECT COUNT(*) FROM quiver_jobs_v1`).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("v1 table kept %d rows, %v", kept, err)
	}
}

func TestLazySchemaAndCustomTables(t *testing.T) {
	db := openDB(t)
	q := sqlite.NewWithTables(db, "my_jobs", "my_sched")
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'my_%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("constructor created tables: n=%d err=%v", n, err)
	}
	if _, err := q.EnqueueRaw(t.Context(), quiver.EnqueueItem{Kind: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM my_jobs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	d := q.Describe()
	if d.Provider != "quiver.sqlite" || d.Settings["jobs_table"] != "my_jobs" || len(d.Capabilities) != 4 {
		t.Fatalf("%+v", d)
	}
}

func TestBadConfig(t *testing.T) {
	if _, err := sqlite.New(nil).EnqueueRaw(t.Context(), quiver.EnqueueItem{Kind: "k"}); err == nil {
		t.Fatal("nil db accepted")
	}
	if _, err := sqlite.NewWithTables(openDB(t), "a b", "c").EnqueueRaw(t.Context(), quiver.EnqueueItem{Kind: "k"}); err == nil {
		t.Fatal("unsafe table name accepted")
	}
}

func TestJobsSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	if _, err := sqlite.New(db).EnqueueRaw(t.Context(), quiver.EnqueueItem{Kind: "k", Payload: []byte(`"persist"`)}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	defer db.Close()
	q := sqlite.New(db)
	var got string
	q.HandleRaw("k", func(_ context.Context, j *quiver.RawJob) error { got = string(j.Payload); return nil })
	if n, err := q.RunDue(t.Context()); err != nil || n != 1 || got != `"persist"` {
		t.Fatalf("n=%d err=%v got=%q", n, err, got)
	}
}

func TestSchemaSQL(t *testing.T) {
	ddl := sqlite.SchemaSQL()
	for _, want := range []string{"CREATE TABLE IF NOT EXISTS quiver_jobs", "quiver_jobs_queues", "quiver_schedules", "quiver_jobs_due"} {
		if !strings.Contains(ddl, want) {
			t.Errorf("SchemaSQL lacks %q", want)
		}
	}
	db := openDB(t)
	if _, err := db.ExecContext(t.Context(), ddl); err != nil {
		t.Fatalf("exec SchemaSQL: %v", err)
	}
	if err := sqlite.NewDriver(db).Migrate(t.Context()); err != nil {
		t.Fatalf("Migrate over SchemaSQL tables: %v", err)
	}
}

func TestEnqueueTxBeforeMigrateSaysHowToFix(t *testing.T) {
	db := openDB(t)
	q := sqlite.New(db)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = q.EnqueueRawTx(t.Context(), tx, quiver.EnqueueItem{Kind: "welcome", Payload: []byte(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "quiver_jobs table not found: call Driver.Migrate(ctx) or start the app before calling EnqueueTx") {
		t.Fatalf("EnqueueTx before Migrate = %v", err)
	}
	if !strings.Contains(err.Error(), "no such table") {
		t.Errorf("the driver error is lost: %v", err)
	}
}
