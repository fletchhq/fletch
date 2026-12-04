// Package pgstore is the database access of the reference servers: plain
// pgx/v5 on a pgxpool, with the statements every TFB Go entry uses.
package pgstore

import (
	"context"
	"html/template"
	"os"

	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store reads and writes the TFB tables.
type Store struct {
	Pool   *pgxpool.Pool
	Cached []tfb.World
}

// Open connects to $TFB_DSN with the suite's pool size and loads the
// cached_world table into Cached.
func Open(ctx context.Context) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(os.Getenv("TFB_DSN"))
	if err != nil {
		return nil, err
	}
	cfg.MaxConns, cfg.MinConns = serve.PoolSize(), serve.PoolSize()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &Store{Pool: pool, Cached: make([]tfb.World, tfb.WorldRows+1)}
	rows, err := pool.Query(ctx, "SELECT id, randomnumber FROM cached_world")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var w tfb.World
		if err := rows.Scan(&w.ID, &w.RandomNumber); err != nil {
			return nil, err
		}
		s.Cached[w.ID] = w
	}
	return s, rows.Err()
}

// World reads one row by id.
func (s *Store) World(ctx context.Context, id int32) (tfb.World, error) {
	w := tfb.World{ID: id}
	err := s.Pool.QueryRow(ctx, "SELECT randomnumber FROM world WHERE id = $1", id).Scan(&w.RandomNumber)
	return w, err
}

// Fortunes reads every fortune, with room for the one a request adds.
func (s *Store) Fortunes(ctx context.Context) ([]tfb.Fortune, error) {
	rows, err := s.Pool.Query(ctx, "SELECT id, message FROM fortune")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fs := make([]tfb.Fortune, 0, 16)
	for rows.Next() {
		var f tfb.Fortune
		if err := rows.Scan(&f.ID, &f.Message); err != nil {
			return nil, err
		}
		fs = append(fs, f)
	}
	return fs, rows.Err()
}

// Queries reads n random rows.
func (s *Store) Queries(ctx context.Context, n int) ([]tfb.World, error) {
	ws := make([]tfb.World, n)
	for i := range ws {
		w, err := s.World(ctx, tfb.RandomID())
		if err != nil {
			return nil, err
		}
		ws[i] = w
	}
	return ws, nil
}

// Updates reads n distinct random rows, gives each a new random number,
// and writes them back in one statement.
func (s *Store) Updates(ctx context.Context, n int) ([]tfb.World, error) {
	ids := tfb.DistinctIDs(n)
	ws := make([]tfb.World, len(ids))
	for i, id := range ids {
		w, err := s.World(ctx, id)
		if err != nil {
			return nil, err
		}
		ws[i] = w
	}
	tfb.NewRandomNumbers(ws)
	_, err := s.Pool.Exec(ctx, tfb.UpdateSQL(len(ws)), tfb.UpdateArgs(ws)...)
	return ws, err
}

// CachedWorlds picks n random rows from Cached.
func (s *Store) CachedWorlds(n int) []tfb.World {
	ws := make([]tfb.World, n)
	for i := range ws {
		ws[i] = s.Cached[tfb.RandomID()]
	}
	return ws
}

// SortedFortunes reads the fortunes, adds the request-time one, and sorts.
func (s *Store) SortedFortunes(ctx context.Context) ([]tfb.Fortune, error) {
	fs, err := s.Fortunes(ctx)
	if err != nil {
		return nil, err
	}
	fs = append(fs, tfb.Fortune{ID: 0, Message: tfb.AdditionalFortune})
	tfb.SortFortunes(fs)
	return fs, nil
}

// FortunesTemplate is the /fortunes page for html/template.
var FortunesTemplate = template.Must(template.New("fortunes").Parse(
	`<!DOCTYPE html><html><head><title>Fortunes</title></head><body><table><tr><th>id</th><th>message</th></tr>` +
		`{{range .}}<tr><td>{{.ID}}</td><td>{{.Message}}</td></tr>{{end}}</table></body></html>`))
