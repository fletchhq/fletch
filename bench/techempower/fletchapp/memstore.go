package fletchapp

import (
	"context"
	"slices"

	"github.com/fletchhq/fletch/bench/techempower/tfb"
)

// MemStore is a Store in memory, for tests and microbenchmarks that
// measure the app without a database.
type MemStore struct{ worlds, cached []tfb.World }

// NewMemStore holds every World id with a fixed random number, and a
// cached_world table whose numbers differ from world's.
func NewMemStore() *MemStore {
	ws := make([]tfb.World, tfb.WorldRows)
	cs := make([]tfb.World, tfb.WorldRows)
	for i := range ws {
		ws[i] = tfb.World{ID: int32(i + 1), RandomNumber: int32(i%tfb.WorldRows + 1)}
		cs[i] = tfb.World{ID: int32(i + 1), RandomNumber: int32(tfb.WorldRows - i)}
	}
	return &MemStore{worlds: ws, cached: cs}
}

func (m *MemStore) World(_ context.Context, id int32) (tfb.World, error) {
	return m.worlds[id-1], nil
}

func (m *MemStore) WorldsByID(_ context.Context, ids []int32) ([]tfb.World, error) {
	ws := make([]tfb.World, len(ids))
	for i, id := range ids {
		ws[i] = m.worlds[id-1]
	}
	return ws, nil
}

func (m *MemStore) CachedWorlds(context.Context) ([]tfb.World, error) {
	return slices.Clone(m.cached), nil
}

func (m *MemStore) Fortunes(context.Context) ([]tfb.Fortune, error) {
	fs := make([]tfb.Fortune, len(tfb.Fortunes), len(tfb.Fortunes)+1)
	copy(fs, tfb.Fortunes)
	return fs, nil
}

func (m *MemStore) UpdateWorlds(_ context.Context, ws []tfb.World) error {
	for _, w := range ws {
		m.worlds[w.ID-1] = w
	}
	return nil
}
