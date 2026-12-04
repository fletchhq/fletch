package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/postgres"
)

var (
	worldT  = nock.T("world")
	worldID = nock.NewCol[int32]("world", "id")
	worldRN = nock.NewCol[int32]("world", "randomnumber")
)

type worldRow struct {
	ID           int32 `db:"id"`
	Randomnumber int32 `db:"randomnumber"`
}

func TestNativeQueriesAndBatch(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(8)))
	defer db.Close()
	must(db.ExecContext(ctx, `CREATE TABLE world (id integer PRIMARY KEY, randomnumber integer NOT NULL)`))
	res := must(db.ExecContext(ctx, `INSERT INTO world SELECT g, g * 10 FROM generate_series(1, 100) g`))
	if n, _ := res.RowsAffected(); n != 100 {
		t.Fatalf("rows affected %d", n)
	}

	w := must(nock.One[worldRow](ctx, db, nock.Select(worldID, worldRN).From(worldT).Where(worldID.Eq(7))))
	if w.ID != 7 || w.Randomnumber != 70 {
		t.Fatalf("one = %+v", w)
	}
	if _, err := nock.One[worldRow](ctx, db, nock.Select(worldID, worldRN).From(worldT).Where(worldID.Eq(1000))); !errors.Is(err, nock.ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO world VALUES (1, 1)`); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("duplicate through ExecContext: %v", err)
	}

	var b nock.Batch
	got := make([]worldRow, 20)
	for i := range got {
		nock.QueueOne(&b, nock.Select(worldID, worldRN).From(worldT).Where(worldID.Eq(int32(i*5+1))), &got[i])
	}
	var all []worldRow
	nock.QueueAll(&b, nock.Select(worldID, worldRN).From(worldT).Where(worldID.Lte(3)).OrderBy(worldID.Asc()), &all)
	if err := nock.SendBatch(ctx, db, &b); err != nil {
		t.Fatal(err)
	}
	for i, r := range got {
		if id := int32(i*5 + 1); r.ID != id || r.Randomnumber != id*10 {
			t.Fatalf("batch row %d = %+v", i, r)
		}
	}
	if len(all) != 3 || all[2].ID != 3 {
		t.Fatalf("batch all = %+v", all)
	}

	var miss nock.Batch
	var x worldRow
	nock.QueueOne(&miss, nock.Select(worldID).From(worldT).Where(worldID.Eq(1)), &x)
	nock.QueueOne(&miss, nock.Select(worldID).From(worldT).Where(worldID.Eq(-1)), &x)
	if err := nock.SendBatch(ctx, db, &miss); !errors.Is(err, nock.ErrNotFound) {
		t.Fatalf("batch with a missing row: %v", err)
	}
	if one := must(nock.Scalar[int32](ctx, db, nock.Raw("SELECT 1"))); one != 1 {
		t.Fatal("pool unusable after a failed batch")
	}
}

func TestStdDBReusesPoolConnections(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(16)))
	defer db.Close()
	std := db.StdDB()
	for range 5 {
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rows, err := std.QueryContext(ctx, "SELECT pg_sleep(0.01)")
				if err != nil {
					t.Error(err)
					return
				}
				rows.Close()
			}()
		}
		wg.Wait()
	}
	if n := db.Pool().Stat().NewConnsCount(); n > 16 {
		t.Fatalf("the pool opened %d connections for 16 concurrent database/sql queries", n)
	}
}

func TestTracerSkipsUnobservedDatabase(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn))
	defer db.Close()
	if db.Observed() {
		t.Fatal("observed without an observer")
	}
	var seen []nock.QueryEvent
	var mu sync.Mutex
	remove := db.AddObserver(nock.QueryObserverFunc(func(e nock.QueryEvent) {
		mu.Lock()
		seen = append(seen, e)
		mu.Unlock()
	}))
	must(nock.Scalar[int32](ctx, db, nock.Raw("SELECT 1")))
	remove()
	must(nock.Scalar[int32](ctx, db, nock.Raw("SELECT 2")))
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].SQL != "SELECT 1" || seen[0].Caller == "" {
		t.Fatalf("events = %+v", seen)
	}
}

func TestStdDBDoesNotHoldNativeConnections(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(1)))
	defer db.Close()
	if err := db.StdDB().PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if idle := db.StdDB().Stats().Idle; idle != 0 {
		t.Fatalf("database/sql keeps %d idle pool connections", idle)
	}
	qctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	n, err := nock.Scalar[int](qctx, db, nock.Raw("SELECT 1"))
	if err != nil || n != 1 {
		t.Fatalf("native query after StdDB use: %d, %v", n, err)
	}
}

func TestBatchStatementsRunAsIfSentAlone(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(1)))
	defer db.Close()

	txid := nock.Raw("SELECT txid_current()::bigint")
	scanInt := func(dst *int64) func(nock.RowScanner) error {
		return func(r nock.RowScanner) error { return r.Scan(dst) }
	}
	var b nock.Batch
	var x, y int64
	b.Queue(txid, scanInt(&x))
	b.Queue(txid, scanInt(&y))
	if err := nock.SendBatch(ctx, db, &b); err != nil {
		t.Fatal(err)
	}
	if x == y {
		t.Fatalf("both batch statements ran in transaction %d", x)
	}

	must(db.ExecContext(ctx, `CREATE TABLE t (v integer NOT NULL)`))
	var w nock.Batch
	noRows := func(nock.RowScanner) error { return nil }
	w.Queue(nock.Raw("INSERT INTO t VALUES (1)"), noRows)
	w.Queue(nock.Raw("SELECT 1 / (SELECT count(*) - 1 FROM t)"), noRows)
	w.Queue(nock.Raw("INSERT INTO t VALUES (2)"), noRows)
	err := nock.SendBatch(ctx, db, &w)
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) || pg.SQLState() != "22012" {
		t.Fatalf("batch error = %v, want division_by_zero", err)
	}
	if n := must(nock.Scalar[int](ctx, db, nock.Raw("SELECT count(*) FROM t"))); n != 2 {
		t.Fatalf("%d rows survived a failed batch statement, want both inserts", n)
	}
}

func TestBatchStatementCacheEvicts(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(1)))
	defer db.Close()
	for i := range 300 {
		var b nock.Batch
		var got int
		nock.QueueOne(&b, nock.Raw(fmt.Sprintf("SELECT %d", i)), &got)
		if err := nock.SendBatch(ctx, db, &b); err != nil || got != i {
			t.Fatalf("batch %d: %d, %v", i, got, err)
		}
	}
	n := must(nock.Scalar[int](ctx, db, nock.Raw("SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'nock_batch_%'")))
	if n > 256 {
		t.Fatalf("%d batch statements prepared on one connection", n)
	}
	must(db.ExecContext(ctx, "DEALLOCATE ALL"))
	var b nock.Batch
	var got int
	nock.QueueOne(&b, nock.Raw("SELECT 299"), &got)
	if err := nock.SendBatch(ctx, db, &b); err == nil {
		t.Log("statement survived DEALLOCATE ALL")
	}
	b = nock.Batch{}
	nock.QueueOne(&b, nock.Raw("SELECT 299"), &got)
	if err := nock.SendBatch(ctx, db, &b); err != nil || got != 299 {
		t.Fatalf("batch after DEALLOCATE ALL and one failure: %d, %v", got, err)
	}
}

func TestBatchLargerThanStatementCache(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	db := must(postgres.Open(ctx, dsn, postgres.WithMaxConns(1)))
	defer db.Close()
	for _, n := range []int{257, 600} {
		var b nock.Batch
		got := make([]int, n)
		for i := range got {
			nock.QueueOne(&b, nock.Raw(fmt.Sprintf("SELECT %d", i)), &got[i])
		}
		if err := nock.SendBatch(ctx, db, &b); err != nil {
			t.Fatalf("batch of %d distinct statements: %v", n, err)
		}
		for i, v := range got {
			if v != i {
				t.Fatalf("batch of %d: statement %d scanned %d", n, i, v)
			}
		}
	}
	prepared := must(nock.Scalar[int](ctx, db, nock.Raw("SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'nock_batch_%'")))
	if prepared > 256 {
		t.Fatalf("%d batch statements prepared on one connection", prepared)
	}

	must(db.ExecContext(ctx, `CREATE TABLE t (v integer NOT NULL)`))
	var w nock.Batch
	noRows := func(nock.RowScanner) error { return nil }
	w.Queue(nock.Raw("SELECT 1 / 0"), noRows)
	for i := range 300 {
		w.Queue(nock.Raw(fmt.Sprintf("INSERT INTO t VALUES (%d)", i)), noRows)
	}
	err := nock.SendBatch(ctx, db, &w)
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) || pg.SQLState() != "22012" {
		t.Fatalf("batch error = %v, want division_by_zero", err)
	}
	if n := must(nock.Scalar[int](ctx, db, nock.Raw("SELECT count(*) FROM t"))); n != 300 {
		t.Fatalf("%d of 300 inserts ran after a failure in an earlier chunk", n)
	}
}
