package sqlite_test

import (
	"context"
	"testing"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
)

func TestReplicaRouting(t *testing.T) {
	ctx := context.Background()
	primary, replica := sqlite.Memory(t), sqlite.Memory(t)
	for name, db := range map[string]*sqlite.DB{"primary": primary, "replica": replica} {
		if _, err := db.ExecContext(ctx, `CREATE TABLE who (name TEXT); INSERT INTO who VALUES ('`+name+`')`); err != nil {
			t.Fatal(err)
		}
	}
	db := nock.Wrap(primary.StdDB(), nock.SQLite, nock.WithReplica(replica.StdDB()))
	read := func(ctx context.Context, ex nock.Executor) string {
		return must(nock.Scalar[string](ctx, ex, nock.Raw("SELECT name FROM who")))
	}
	if got := read(ctx, db); got != "replica" {
		t.Fatalf("plain read went to %s", got)
	}
	if got := read(nock.OnPrimary(ctx), db); got != "primary" {
		t.Fatalf("OnPrimary read went to %s", got)
	}
	if got := must(nock.All[string](ctx, db, nock.Raw("UPDATE who SET name = name RETURNING name"))); got[0] != "primary" {
		t.Fatalf("a write with RETURNING went to %s", got[0])
	}
	err := nock.Tx(ctx, db, func(tx nock.Executor) error {
		if got := read(ctx, tx); got != "primary" {
			t.Errorf("read in a transaction went to %s", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRemoveObserver(t *testing.T) {
	ctx := context.Background()
	db := sqlite.Memory(t)
	n := 0
	remove := db.AddObserver(nock.QueryObserverFunc(func(nock.QueryEvent) { n++ }))
	must(db.ExecContext(ctx, "SELECT 1"))
	remove()
	must(db.ExecContext(ctx, "SELECT 1"))
	if n != 1 {
		t.Fatalf("observer saw %d statements, want 1", n)
	}
}

type statementKey struct{}

func TestObserverGetsStatementContext(t *testing.T) {
	db := sqlite.Memory(t)
	var got []any
	defer db.AddObserver(nock.QueryObserverFunc(func(e nock.QueryEvent) { got = append(got, e.Context.Value(statementKey{})) }))()
	ctx := context.WithValue(context.Background(), statementKey{}, "req-1")
	must(db.ExecContext(ctx, "SELECT 1"))
	tx := must(db.BeginTx(context.WithValue(context.Background(), statementKey{}, "tx"), nil))
	must(tx.ExecContext(context.WithValue(ctx, statementKey{}, "req-2"), "SELECT 1"))
	_ = tx.Rollback()
	if len(got) < 2 || got[0] != "req-1" || got[len(got)-1] != "req-2" {
		t.Fatalf("contexts = %v", got)
	}
}
