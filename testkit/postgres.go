package testkit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/postgres"
)

// PostgresEnv names the variable that holds the admin URL of the Postgres
// server testkit.Postgres uses, such as
// postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable.
const PostgresEnv = "FLETCH_TEST_POSTGRES_URL"

type pgConfig struct {
	migrations fs.FS
}

// PostgresOption configures Postgres.
type PostgresOption func(*pgConfig)

// WithPostgresMigrations migrates the template database with
// data.MigrateDir(fsys) before it is cloned.
func WithPostgresMigrations(fsys fs.FS) PostgresOption {
	return func(c *pgConfig) { c.migrations = fsys }
}

// Postgres returns a database of the test's own, cloned with CREATE
// DATABASE ... TEMPLATE from a template that is migrated once per set of
// migrations and reused across tests and test processes. The clone is
// dropped when the test ends. The test is skipped when FLETCH_TEST_POSTGRES_URL
// is unset.
func Postgres(t testing.TB, opts ...PostgresOption) *sql.DB {
	t.Helper()
	base := os.Getenv(PostgresEnv)
	if base == "" {
		t.Skip("set " + PostgresEnv + " to run tests against Postgres")
	}
	var cfg pgConfig
	for _, o := range opts {
		o(&cfg)
	}
	srv, err := realServers.get(base)
	if err != nil {
		t.Fatalf("testkit: postgres: %v", err)
	}
	ctx := context.Background()
	name, err := defaultTemplates.clone(ctx, srv, cfg)
	if err != nil {
		t.Fatalf("testkit: postgres: %v", err)
	}
	db, err := srv.open(name)
	if err != nil {
		_ = srv.drop(ctx, name)
		t.Fatalf("testkit: postgres: open %s: %v", name, err)
	}
	t.Cleanup(func() {
		db.Close()
		if err := srv.drop(context.Background(), name); err != nil {
			t.Errorf("testkit: postgres: drop %s: %v", name, err)
		}
	})
	return db
}

// pgServer is what the template lifecycle needs from a Postgres server.
type pgServer interface {
	// lock serializes template work across test processes.
	lock(ctx context.Context) (unlock func(), err error)
	exists(ctx context.Context, name string) (bool, error)
	create(ctx context.Context, name, template string) error
	migrate(ctx context.Context, name string, fsys fs.FS) error
	markTemplate(ctx context.Context, name string) error
	drop(ctx context.Context, name string) error
	open(name string) (*sql.DB, error)
}

type templateState struct {
	once sync.Once
	err  error
}

// templates remembers, per process, which templates are ready.
type templates struct {
	mu    sync.Mutex
	ready map[string]*templateState
}

var defaultTemplates = &templates{}

// templateName is fletch_tpl_ plus a hash of the migrations, so changed
// migrations get a new template instead of a stale one.
func templateName(fsys fs.FS) (string, error) {
	h := sha256.New()
	if fsys != nil {
		migs, err := data.DialectMigrations(fsys, data.Postgres)
		if err != nil {
			return "", err
		}
		for _, m := range migs {
			fmt.Fprintf(h, "%s\x00%s\x00", m.Version, m.SQL)
		}
	}
	return "fletch_tpl_" + hex.EncodeToString(h.Sum(nil))[:16], nil
}

func (ts *templates) clone(ctx context.Context, srv pgServer, cfg pgConfig) (string, error) {
	tpl, err := templateName(cfg.migrations)
	if err != nil {
		return "", err
	}
	ts.mu.Lock()
	if ts.ready == nil {
		ts.ready = map[string]*templateState{}
	}
	st, ok := ts.ready[tpl]
	if !ok {
		st = &templateState{}
		ts.ready[tpl] = st
	}
	ts.mu.Unlock()

	unlock, err := srv.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	st.once.Do(func() { st.err = ensureTemplate(ctx, srv, tpl, cfg.migrations) })
	if st.err != nil {
		return "", st.err
	}
	b := make([]byte, 8)
	rand.Read(b)
	name := "fletch_test_" + hex.EncodeToString(b)
	if err := srv.create(ctx, name, tpl); err != nil {
		return "", fmt.Errorf("clone %s: %w", tpl, err)
	}
	return name, nil
}

func ensureTemplate(ctx context.Context, srv pgServer, tpl string, fsys fs.FS) error {
	ok, err := srv.exists(ctx, tpl)
	if err != nil || ok {
		return err
	}
	if err := srv.create(ctx, tpl, ""); err != nil {
		return fmt.Errorf("create template %s: %w", tpl, err)
	}
	if fsys != nil {
		if err := srv.migrate(ctx, tpl, fsys); err != nil {
			return errors.Join(fmt.Errorf("migrate template %s: %w", tpl, err), srv.drop(ctx, tpl))
		}
	}
	if err := srv.markTemplate(ctx, tpl); err != nil {
		return errors.Join(fmt.Errorf("mark template %s: %w", tpl, err), srv.drop(ctx, tpl))
	}
	return nil
}

type serverCache struct {
	mu   sync.Mutex
	byID map[string]*realServer
}

var realServers = &serverCache{}

func (c *serverCache) get(base string) (*realServer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.byID[base]; ok {
		return s, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("%s must be a postgres:// URL", PostgresEnv)
	}
	admin, err := postgres.Open(base)
	if err != nil {
		return nil, err
	}
	s := &realServer{base: u, admin: admin.DB}
	if c.byID == nil {
		c.byID = map[string]*realServer{}
	}
	c.byID[base] = s
	return s, nil
}

type realServer struct {
	base  *url.URL
	admin *sql.DB
	mu    sync.Mutex
}

var templateLockKey = func() int64 {
	h := fnv.New64a()
	h.Write([]byte("fletch:testkit:templates"))
	return int64(h.Sum64() >> 1)
}()

func (s *realServer) lock(ctx context.Context) (func(), error) {
	s.mu.Lock()
	conn, err := s.admin.Conn(ctx)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", templateLockKey); err != nil {
		conn.Close()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", templateLockKey)
		conn.Close()
		s.mu.Unlock()
	}, nil
}

func (s *realServer) exists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.admin.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_database WHERE datname = $1", name).Scan(&n)
	return n > 0, err
}

func quoteIdent(name string) string { return `"` + name + `"` }

func (s *realServer) create(ctx context.Context, name, template string) error {
	q := "CREATE DATABASE " + quoteIdent(name)
	if template != "" {
		q += " TEMPLATE " + quoteIdent(template)
	}
	_, err := s.admin.ExecContext(ctx, q)
	return err
}

func (s *realServer) migrate(ctx context.Context, name string, fsys fs.FS) error {
	db, err := s.open(name)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = data.MigrateDir(ctx, db, fsys)
	return err
}

func (s *realServer) markTemplate(ctx context.Context, name string) error {
	_, err := s.admin.ExecContext(ctx, "ALTER DATABASE "+quoteIdent(name)+" WITH IS_TEMPLATE true")
	return err
}

func (s *realServer) drop(ctx context.Context, name string) error {
	_, err := s.admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent(name)+" WITH (FORCE)")
	return err
}

func (s *realServer) open(name string) (*sql.DB, error) {
	u := *s.base
	u.Path = "/" + name
	db, err := postgres.Open(u.String())
	if err != nil {
		return nil, err
	}
	return db.DB, nil
}
