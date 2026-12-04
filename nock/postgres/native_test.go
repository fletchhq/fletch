package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"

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

func TestStdDBKeepsIdleConnections(t *testing.T) {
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
	if s := std.Stats(); s.MaxIdleClosed != 0 {
		t.Fatalf("database/sql closed %d connections for the idle limit", s.MaxIdleClosed)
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
