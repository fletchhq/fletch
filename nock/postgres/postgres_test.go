package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/postgres"
	"github.com/fletchhq/fletch/nock/schema"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNormalizeError(t *testing.T) {
	uniq := postgres.NormalizeError(fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"}))
	if !errors.Is(uniq, nock.ErrUniqueViolation) {
		t.Fatalf("23505 -> %v", uniq)
	}
	var pe *pgconn.PgError
	if !errors.As(uniq, &pe) {
		t.Fatal("the driver error left the chain")
	}
	if fk := postgres.NormalizeError(&pgconn.PgError{Code: "23503"}); !errors.Is(fk, nock.ErrForeignKey) {
		t.Fatalf("23503 -> %v", fk)
	}
	other := &pgconn.PgError{Code: "42P01"}
	if got := postgres.NormalizeError(other); got != error(other) {
		t.Fatalf("42P01 -> %v", got)
	}
}

func TestOpenDoesNoIOAndHidesDSN(t *testing.T) {
	start := time.Now()
	db, err := postgres.Open(context.Background(), "postgres://app:s3cret@192.0.2.1:5432/app?sslmode=disable",
		postgres.WithMaxConns(7), postgres.WithMaxConnLifetime(time.Minute), postgres.WithStatementTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if time.Since(start) > time.Second {
		t.Fatal("Open dialed")
	}
	c := db.Pool().Config()
	if c.MaxConns != 7 || c.MaxConnLifetime != time.Minute || c.ConnConfig.RuntimeParams["statement_timeout"] != "2000" {
		t.Fatalf("pool config = max %d lifetime %v params %v", c.MaxConns, c.MaxConnLifetime, c.ConnConfig.RuntimeParams)
	}
	if db.Dialect() != nock.Postgres || db.StdDB() == nil {
		t.Fatal("no database/sql view")
	}
	if _, err := postgres.Open(context.Background(), "postgres://app:leak-me@host:notaport/db"); err == nil || strings.Contains(err.Error(), "leak-me") {
		t.Fatalf("bad DSN error = %v", err)
	}
}

// testDB creates a database of its own on FLETCH_TEST_POSTGRES_URL and drops
// it when the test ends.
func testDB(t *testing.T) string {
	t.Helper()
	base := os.Getenv("FLETCH_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_URL to run against a real Postgres")
	}
	ctx := context.Background()
	admin, err := postgres.Open(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	rand.Read(b)
	name := "nock_it_" + hex.EncodeToString(b)
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

type events struct {
	mu  sync.Mutex
	all []nock.QueryEvent
}

func (e *events) ObserveQuery(ev nock.QueryEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.all = append(e.all, ev)
}

func (e *events) find(substr string) (nock.QueryEvent, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.all {
		if strings.Contains(ev.SQL, substr) {
			return ev, true
		}
	}
	return nock.QueryEvent{}, false
}

var (
	agentsT    = nock.T("agents")
	agentEmail = nock.NewCol[string]("agents", "email")
	agentName  = nock.NewCol[string]("agents", "name")
	listingsT  = nock.T("listings")
	listingID  = nock.NewCol[string]("listings", "id")
	listingAg  = nock.NewCol[int64]("listings", "agent_id")
	listingTi  = nock.NewCol[string]("listings", "title")
	listingPr  = nock.NewCol[int64]("listings", "price")
)

type agentRow struct {
	ID        int64
	Email     string
	Name      string
	Active    bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

type listingRow struct {
	ID      string
	AgentID int64
	Title   string
	Price   int64
	Agent   *agentRow `db:"-"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestPostgresEndToEnd(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	s := must(diff.ParseProject("../sqlite/internal/e2e"))
	dir := t.TempDir()
	res := must(diff.Generate(nil, s, diff.Options{Dialect: diff.Postgres}))
	must(diff.WriteMigration(dir, "init", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), res, s))

	// Three app replicas migrate at once; the advisory lock lets one apply.
	var wg sync.WaitGroup
	applied := make([]int, 3)
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := postgres.Open(ctx, dsn)
			if err != nil {
				errs[i] = err
				return
			}
			defer db.Close()
			ms, err := db.Migrator(os.DirFS(dir)).Up(ctx)
			applied[i], errs[i] = len(ms), err
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if applied[0]+applied[1]+applied[2] != 1 {
		t.Fatalf("applied per replica = %v, want 1 in total", applied)
	}

	ev := &events{}
	var hookCalls int
	var mu sync.Mutex
	db := must(postgres.Open(ctx, dsn, postgres.WithObserver(ev), postgres.WithReplica(dsn), postgres.WithAcquireTimeout(5*time.Second),
		postgres.WithTxHook(func(ctx context.Context, tx *nock.Transaction) error {
			mu.Lock()
			hookCalls++
			mu.Unlock()
			return postgres.SetLocal(ctx, tx, "app.tenant", "acme")
		})))
	defer db.Close()

	alice := must(nock.One[agentRow](ctx, db, nock.Insert(agentsT).Values(agentEmail.Set("alice@example.com"), agentName.Set("Alice")).Returning(nock.Raw("*"))))
	if alice.ID == 0 || !alice.Active || alice.CreatedAt.IsZero() {
		t.Fatalf("alice = %+v", alice)
	}
	if e, ok := ev.find(`INSERT INTO "agents"`); !ok || !strings.Contains(e.Caller, "postgres_test.go:") || e.Duration <= 0 {
		t.Fatalf("insert event = %+v (found %v)", e, ok)
	}
	if _, err := nock.Exec(ctx, db, nock.Insert(agentsT).Values(agentEmail.Set("alice@example.com"), agentName.Set("A2"))); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := nock.Exec(ctx, db, nock.Insert(listingsT).Values(listingID.Set("00000000-0000-0000-0000-0000000000ff"), listingAg.Set(999), listingTi.Set("x"))); !errors.Is(err, nock.ErrForeignKey) {
		t.Fatalf("orphan: %v", err)
	}
	for i, id := range []string{"00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"} {
		must(nock.Exec(ctx, db, nock.Insert(listingsT).Values(listingID.Set(id), listingAg.Set(alice.ID), listingTi.Set(fmt.Sprintf("Loft %d", i)), listingPr.Set(int64(100*(i+1))))))
	}
	must(nock.Exec(ctx, db, nock.Insert(listingsT).
		Values(listingID.Set("00000000-0000-0000-0000-000000000001"), listingAg.Set(alice.ID), listingTi.Set("Penthouse")).
		OnConflict(listingID).DoUpdate(listingTi.SetExpr(nock.Excluded(listingTi)))))
	rows := must(nock.All[listingRow](ctx, db, nock.Select(listingID, listingAg, listingTi, listingPr).From(listingsT).
		Where(listingTi.ILike("%PENT%")).OrderBy(listingPr.Asc())))
	if len(rows) != 1 || rows[0].Title != "Penthouse" {
		t.Fatalf("ilike rows = %+v", rows)
	}
	rel := nock.Relation{Name: "agent", FromTable: "listings", FromColumn: "agent_id", ToTable: "agents", ToColumn: "id"}
	if err := nock.Preload(ctx, db, rows, nock.BelongsTo(rel, func(r *listingRow) any { return r.AgentID }, func(r *listingRow, a *agentRow) { r.Agent = a })); err != nil {
		t.Fatal(err)
	}
	if rows[0].Agent == nil || rows[0].Agent.Email != "alice@example.com" {
		t.Fatalf("preloaded agent = %+v", rows[0].Agent)
	}
	if _, err := nock.Exec(ctx, db, nock.Delete(listingsT)); !errors.Is(err, nock.ErrUnscopedMutation) {
		t.Fatalf("unscoped delete: %v", err)
	}

	// Per-transaction hooks and SET LOCAL, row locks, and rollback.
	err := nock.Tx(ctx, db, func(tx nock.Executor) error {
		tenant := must(nock.Scalar[string](ctx, tx, nock.Raw("SELECT current_setting('app.tenant', true)")))
		if tenant != "acme" {
			t.Errorf("tenant in tx = %q", tenant)
		}
		locked := must(nock.All[string](ctx, tx, nock.Select(listingID).From(listingsT).OrderBy(listingID.Asc()).Limit(1).SkipLocked()))
		if len(locked) != 1 {
			t.Errorf("locked %v", locked)
		}
		_, err := nock.Exec(ctx, tx, nock.Update(listingsT).Set(listingPr.Set(1)).Where(listingID.Eq(locked[0])))
		if err != nil {
			return err
		}
		return errors.New("roll back")
	})
	if err == nil || hookCalls == 0 {
		t.Fatalf("tx err = %v, hook calls = %d", err, hookCalls)
	}
	if n := must(nock.Scalar[int64](ctx, nock.Executor(db), nock.Select(nock.Raw("COUNT(*)")).From(listingsT).Where(listingPr.Eq(1)))); n != 0 {
		t.Fatal("rolled-back update took effect")
	}
	if outside := must(nock.Scalar[string](ctx, db, nock.Raw("SELECT COALESCE(current_setting('app.tenant', true), '')"))); outside != "" {
		t.Fatalf("SET LOCAL leaked out of the transaction: %q", outside)
	}
	if err := nock.ReadOnlyTx(ctx, db, func(tx nock.Executor) error {
		_, err := nock.Exec(ctx, tx, nock.Update(listingsT).Set(listingPr.Set(2)).Where(listingPr.Gt(0)))
		return err
	}); err == nil {
		t.Fatal("write in a read-only transaction succeeded")
	}

	// Per-context statement timeout.
	tctx, cancel := postgres.StatementTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = nock.Tx(tctx, db, func(tx nock.Executor) error {
		_, err := tx.ExecContext(tctx, "SELECT pg_sleep(2)")
		return err
	})
	if err == nil || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("statement timeout: err=%v after %v", err, time.Since(start))
	}

	// Pool-native statements are traced too.
	if _, err := db.Pool().Exec(ctx, "SELECT 42 AS pool_native"); err != nil {
		t.Fatal(err)
	}
	if _, ok := ev.find("pool_native"); !ok {
		t.Fatal("a statement on Pool() was not observed")
	}

	// Rename, type change, drop column, and Down on Postgres.
	next := cloneSchema(s)
	lt, _ := next.Table("listings")
	c, _ := lt.Column("listed_at")
	c.Name = "published_at"
	p, _ := lt.Column("price")
	p.Type.Kind = "numeric"
	p.Type.Precision, p.Type.Scale = 12, 2
	var keep []schemaCol
	for _, col := range lt.Columns {
		if col.Name != "data" {
			keep = append(keep, col)
		}
	}
	lt.Columns = keep
	res2 := must(diff.Generate(must(diff.LoadSnapshot(dir)), next, diff.Options{Dialect: diff.Postgres, Renames: []diff.Rename{{Table: "listings", From: "listed_at", To: "published_at"}}}))
	must(diff.WriteMigration(dir, "reshape", time.Date(2026, 12, 2, 9, 1, 0, 0, time.UTC), res2, next))
	m := db.Migrator(os.DirFS(dir))
	if ms := must(m.Up(ctx)); len(ms) != 1 {
		t.Fatalf("applied %v", ms)
	}
	typ := must(nock.Scalar[string](ctx, db, nock.Raw("SELECT data_type FROM information_schema.columns WHERE table_name = 'listings' AND column_name = 'price'")))
	if typ != "numeric" {
		t.Fatalf("price type = %s", typ)
	}
	if ms := must(m.Down(ctx, 1)); len(ms) != 1 {
		t.Fatalf("down %v", ms)
	}
	cols := must(nock.All[string](ctx, db, nock.Raw("SELECT column_name FROM information_schema.columns WHERE table_name = 'listings' ORDER BY ordinal_position")))
	if strings.Join(cols, ",") != "id,agent_id,title,price,status,listed_at,data" {
		t.Fatalf("columns after down = %v", cols)
	}
	st := must(m.Status(ctx))
	if len(st) != 2 || st[0].Status != migrate.StatusApplied || st[1].Status != migrate.StatusPending {
		t.Fatalf("status = %+v", st)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*_init.sql"))
	orig := must(os.ReadFile(files[0]))
	if err := os.WriteFile(files[0], append(orig, '\n'), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if _, err := m.Up(ctx); !errors.Is(err, migrate.ErrChecksumDrift) {
		t.Fatalf("drift: %v", err)
	}
	if err := os.WriteFile(files[0], orig, 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if ms := must(m.Fresh(ctx, migrate.FreshOptions{})); len(ms) != 2 {
		t.Fatalf("fresh applied %v", ms)
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Raw("SELECT COUNT(*) FROM agents"))); n != 0 {
		t.Fatalf("fresh kept %d agents", n)
	}
}

type schemaCol = schema.ColumnSpec

func cloneSchema(s *diff.Schema) *diff.Schema {
	b, _ := diff.MarshalSnapshot(s)
	out, _ := diff.UnmarshalSnapshot(b)
	return out
}
