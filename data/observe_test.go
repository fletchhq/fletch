package data_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/data"
)

type spanKey struct{}

// fakeDriver answers every query with one row holding the span value the
// driver saw in its context. "fail" statements return an error. legacy
// conns implement only the pre-context interfaces, so database/sql
// prepares every statement.
type fakeDriver struct{ legacy bool }

func (d fakeDriver) Open(string) (driver.Conn, error) {
	if d.legacy {
		return &legacyConn{}, nil
	}
	return &ctxConn{}, nil
}

type legacyConn struct{}

func (*legacyConn) Prepare(q string) (driver.Stmt, error) { return &legacyStmt{q: q}, nil }
func (*legacyConn) Close() error                          { return nil }
func (*legacyConn) Begin() (driver.Tx, error)             { return fakeTx{}, nil }

type ctxConn struct{ legacyConn }

func (*ctxConn) ExecContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if q == "fail" {
		return nil, errors.New("no such table")
	}
	return driver.RowsAffected(1), nil
}

func (*ctxConn) QueryContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	return answer(ctx, q)
}

type legacyStmt struct{ q string }

func (*legacyStmt) Close() error                                 { return nil }
func (*legacyStmt) NumInput() int                                { return -1 }
func (s *legacyStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (s *legacyStmt) Query([]driver.Value) (driver.Rows, error) {
	return answer(context.Background(), s.q)
}

func answer(ctx context.Context, q string) (driver.Rows, error) {
	if q == "fail" {
		return nil, errors.New("no such table")
	}
	v, _ := ctx.Value(spanKey{}).(string)
	return &oneRow{v: v}, nil
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

type oneRow struct {
	v    string
	done bool
}

func (*oneRow) Columns() []string { return []string{"v"} }
func (*oneRow) Close() error      { return nil }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.v
	return nil
}

type queryObserver struct {
	mu    sync.Mutex
	calls []string
}

func (o *queryObserver) StartQuery(ctx context.Context, op, query string) (context.Context, func(error)) {
	return context.WithValue(ctx, spanKey{}, op+" span"), func(err error) {
		o.mu.Lock()
		o.calls = append(o.calls, fmt.Sprintf("%s %q err=%v", op, query, err))
		o.mu.Unlock()
	}
}

func (o *queryObserver) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.calls)
}

func TestObserveConnector(t *testing.T) {
	o := &queryObserver{}
	db := sql.OpenDB(data.ObserveConnector(connector{fakeDriver{}}, o))
	defer db.Close()
	ctx := context.Background()

	var v string
	if err := db.QueryRowContext(ctx, "select v").Scan(&v); err != nil || v != "query span" {
		t.Fatalf("driver saw %q, err %v; want the observer's context", v, err)
	}
	if _, err := db.ExecContext(ctx, "update t", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "fail"); err == nil {
		t.Fatal("want the driver's error")
	}
	st, err := db.PrepareContext(ctx, "select p")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.QueryRowContext(ctx).Scan(&v); err != nil {
		t.Fatal(err)
	}
	st.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "insert"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	want := []string{
		`query "select v" err=<nil>`,
		`exec "update t" err=<nil>`,
		`exec "fail" err=no such table`,
		`query "select p" err=<nil>`,
		`exec "insert" err=<nil>`,
	}
	if got := o.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%q\nwant:\n%q", got, want)
	}
}

func TestOpenObservedPreparesForLegacyDrivers(t *testing.T) {
	sql.Register("data-observe-legacy", fakeDriver{legacy: true})
	o := &queryObserver{}
	db, err := data.OpenObserved("data-observe-legacy", "dsn", o)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow("select v").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("update t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true}); err == nil {
		t.Fatal("a driver without ConnBeginTx accepted a read-only transaction")
	}
	want := []string{`query "select v" err=<nil>`, `exec "update t" err=<nil>`}
	if got := o.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%q\nwant:\n%q", got, want)
	}
	if _, err := data.OpenObserved("no-such-driver", "", o); err == nil {
		t.Fatal("want an unknown-driver error")
	}
}

type connector struct{ d fakeDriver }

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.d.Open("") }
func (c connector) Driver() driver.Driver                        { return c.d }
