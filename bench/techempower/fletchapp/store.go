package fletchapp

import (
	"context"

	"github.com/fletchhq/fletch/bench/techempower/fletchapp/db"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/fletchhq/fletch/nock"
)

// NockStore reads and writes the TFB tables through Nock.
type NockStore struct{ DB nock.DB }

func worldByID(id int32) *nock.SelectQuery {
	return nock.Select(db.World.AllColumns()...).From(db.World).Where(db.World.ID.Eq(id))
}

// World reads one row by id.
func (s NockStore) World(ctx context.Context, id int32) (tfb.World, error) {
	r, err := nock.One[db.WorldRow](ctx, s.DB, worldByID(id))
	return tfb.World{ID: r.ID, RandomNumber: r.Randomnumber}, err
}

// WorldsByID reads one row per id, each with its own SELECT, pipelined in
// one round trip with nock.SendBatch.
func (s NockStore) WorldsByID(ctx context.Context, ids []int32) ([]tfb.World, error) {
	rows := make([]db.WorldRow, len(ids))
	var b nock.Batch
	for i, id := range ids {
		nock.QueueOne(&b, worldByID(id), &rows[i])
	}
	if err := nock.SendBatch(ctx, s.DB, &b); err != nil {
		return nil, err
	}
	ws := make([]tfb.World, len(rows))
	for i, r := range rows {
		ws[i] = tfb.World{ID: r.ID, RandomNumber: r.Randomnumber}
	}
	return ws, nil
}

// CachedWorlds reads every row of cached_world.
func (s NockStore) CachedWorlds(ctx context.Context) ([]tfb.World, error) {
	rows, err := nock.All[db.CachedWorldRow](ctx, s.DB, nock.Select(db.CachedWorld.AllColumns()...).From(db.CachedWorld))
	ws := make([]tfb.World, len(rows))
	for i, r := range rows {
		ws[i] = tfb.World{ID: r.ID, RandomNumber: r.Randomnumber}
	}
	return ws, err
}

// Fortunes reads every fortune.
func (s NockStore) Fortunes(ctx context.Context) ([]tfb.Fortune, error) {
	rows, err := nock.All[db.FortuneRow](ctx, s.DB, nock.Select(db.Fortune.ID, db.Fortune.Message).From(db.Fortune))
	fs := make([]tfb.Fortune, len(rows), len(rows)+1)
	for i, r := range rows {
		fs[i] = tfb.Fortune{ID: r.ID, Message: r.Message}
	}
	return fs, err
}

// UpdateWorlds writes the random numbers of ws in one statement. The
// builder has no UPDATE ... FROM (VALUES ...), so this is nock.Raw.
func (s NockStore) UpdateWorlds(ctx context.Context, ws []tfb.World) error {
	_, err := nock.Exec(ctx, s.DB, nock.Raw(tfb.UpdateSQLQ(len(ws)), tfb.UpdateArgs(ws)...))
	return err
}
