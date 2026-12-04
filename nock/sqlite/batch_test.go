package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
)

func TestSendBatchRunsOneAtATimeWithoutBatchRunner(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE w (id INTEGER PRIMARY KEY, n INTEGER NOT NULL); INSERT INTO w VALUES (1, 10), (2, 20), (3, 30)`); err != nil {
		t.Fatal(err)
	}
	id, n := nock.NewCol[int64]("w", "id"), nock.NewCol[int64]("w", "n")
	type row struct {
		ID int64
		N  int64
	}
	var b nock.Batch
	var one row
	var all []row
	nock.QueueOne(&b, nock.Select(id, n).From(nock.T("w")).Where(id.Eq(2)), &one)
	nock.QueueAll(&b, nock.Select(id, n).From(nock.T("w")).OrderBy(id.Desc()), &all)
	if err := nock.SendBatch(ctx, db, &b); err != nil {
		t.Fatal(err)
	}
	if one.N != 20 || len(all) != 3 || all[0].ID != 3 {
		t.Fatalf("one %+v all %+v", one, all)
	}
	var miss nock.Batch
	nock.QueueOne(&miss, nock.Select(id).From(nock.T("w")).Where(id.Eq(9)), &one)
	if err := nock.SendBatch(ctx, db, &miss); !errors.Is(err, nock.ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
}
