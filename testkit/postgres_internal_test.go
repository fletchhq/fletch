package testkit

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

type fakeServer struct {
	mu          sync.Mutex
	dbs         map[string]bool
	templates   map[string]bool
	calls       []string
	locked      bool
	failMigrate bool
}

func newFakeServer() *fakeServer {
	return &fakeServer{dbs: map[string]bool{}, templates: map[string]bool{}}
}

func (f *fakeServer) log(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeServer) lock(context.Context) (func(), error) {
	f.mu.Lock()
	if f.locked {
		f.mu.Unlock()
		return nil, errors.New("lock taken twice")
	}
	f.locked = true
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.locked = false
		f.mu.Unlock()
	}, nil
}

func (f *fakeServer) exists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dbs[name], nil
}

func (f *fakeServer) create(_ context.Context, name, template string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.locked {
		return errors.New("create outside the lock")
	}
	if template != "" && !f.templates[template] {
		return errors.New("clone of a database that is not a template")
	}
	f.dbs[name] = true
	if template == "" {
		f.calls = append(f.calls, "create "+kind(name))
	} else {
		f.calls = append(f.calls, "clone "+kind(name))
	}
	return nil
}

func kind(name string) string {
	if strings.HasPrefix(name, "fletch_tpl_") {
		return "template"
	}
	return "test"
}

func (f *fakeServer) migrate(_ context.Context, name string, fsys fs.FS) error {
	f.log("migrate " + kind(name))
	if f.failMigrate {
		return errors.New("bad sql")
	}
	return nil
}

func (f *fakeServer) markTemplate(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.templates[name] = true
	f.calls = append(f.calls, "mark template")
	return nil
}

func (f *fakeServer) drop(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.dbs, name)
	f.calls = append(f.calls, "drop "+kind(name))
	return nil
}

func (f *fakeServer) open(string) (*sql.DB, error) { return nil, errors.New("not used") }

func TestTemplateLifecycle(t *testing.T) {
	ctx := context.Background()
	srv := newFakeServer()
	ts := &templates{}
	v1 := fstest.MapFS{"0001_a.sql": {Data: []byte("CREATE TABLE a (id INT);")}}
	a, err := ts.clone(ctx, srv, pgConfig{migrations: v1})
	if err != nil {
		t.Fatal(err)
	}
	b, err := ts.clone(ctx, srv, pgConfig{migrations: v1})
	if err != nil {
		t.Fatal(err)
	}
	if a == b || !strings.HasPrefix(a, "fletch_test_") {
		t.Fatalf("clones %q and %q", a, b)
	}
	if got := strings.Join(srv.calls, ", "); got != "create template, migrate template, mark template, clone test, clone test" {
		t.Fatalf("calls = %s", got)
	}

	// Another process (a fresh cache) finds the template already there.
	srv.calls = nil
	if _, err := (&templates{}).clone(ctx, srv, pgConfig{migrations: v1}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(srv.calls, ", "); got != "clone test" {
		t.Fatalf("calls with an existing template = %s", got)
	}

	// Changed migrations get a new template.
	srv.calls = nil
	v2 := fstest.MapFS{"0001_a.sql": {Data: []byte("CREATE TABLE a (id BIGINT);")}}
	if _, err := ts.clone(ctx, srv, pgConfig{migrations: v2}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(srv.calls, ", "); got != "create template, migrate template, mark template, clone test" {
		t.Fatalf("calls for changed migrations = %s", got)
	}
	n1, _ := templateName(v1)
	n2, _ := templateName(v2)
	if n1 == n2 {
		t.Fatal("different migrations share a template name")
	}
}

func TestTemplateMigrationFailureDropsTemplate(t *testing.T) {
	ctx := context.Background()
	srv := newFakeServer()
	srv.failMigrate = true
	ts := &templates{}
	fsys := fstest.MapFS{"0001_a.sql": {Data: []byte("nope")}}
	_, err := ts.clone(ctx, srv, pgConfig{migrations: fsys})
	if err == nil || !strings.Contains(err.Error(), "bad sql") {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(srv.calls, ", "); got != "create template, migrate template, drop template" {
		t.Fatalf("calls = %s", got)
	}
	if _, err2 := ts.clone(ctx, srv, pgConfig{migrations: fsys}); err2 == nil {
		t.Fatal("a failed template was reused")
	}
	if srv.locked {
		t.Fatal("the lock was not released")
	}
}

func TestPostgresSkipsWithoutURL(t *testing.T) {
	t.Setenv(PostgresEnv, "")
	var skipped bool
	t.Run("inner", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		Postgres(t)
	})
	if !skipped {
		t.Fatal("Postgres did not skip without " + PostgresEnv)
	}
}
