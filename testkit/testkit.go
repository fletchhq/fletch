// Package testkit is Fletch's in-process test harness. It builds an App on
// fakes (outbox mail, in-memory storage, cache, pub/sub, queue, and
// sessions, and an in-memory SQLite database cloned from a migrated
// template), puts them all on one virtual Clock, and drives the app over
// HTTP and Live without a browser, Docker, Node, or an outside network.
package testkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
	msqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Epoch is where a new Clock starts: a fixed instant, so tests do not
// depend on the date they run.
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func urlEscape(s string) string { return url.QueryEscape(s) }

// TK is a test app and its fakes.
type TK struct {
	tb  testing.TB
	mu  sync.Mutex
	srv *MemServer

	// Clock drives the cache, queue, and session fakes.
	Clock *Clock
	// App is the app under test.
	App *fletch.App
	// DB is a private in-memory SQLite database, cloned from the migrations
	// of WithMigrations or WithTemplate. It is nil when neither was given.
	DB *sqlite.DB
	// Nock is DB as a nock database, for the query builder and for
	// transactions that EnqueueTx joins. It is nil when DB is.
	Nock *nock.Database
	// Mail records every message sent.
	Mail *mail.OutboxMailer
	// Storage is an in-memory object store.
	Storage storage.Store
	// Cache is an in-memory cache on the virtual clock.
	Cache cache.Cache
	// PubSub is an in-process broker.
	PubSub pubsub.Broker
	// Quiver is an in-memory queue on the virtual clock. With a DB,
	// EnqueueTx takes a *sql.Tx or *nock.Transaction on it: the jobs are
	// written in the transaction and reach the queue on the next RunDue
	// after commit.
	Quiver quiver.Queue
	// Sessions is an in-memory session store on the virtual clock.
	Sessions auth.SessionStore
	// Images is the default image service.
	Images images.Service
	// Jobs runs due queue work.
	Jobs *Jobs
}

type config struct {
	start      time.Time
	migrations fs.FS
	template   *sqlite.Template
	routes     []func(*router.Router)
	appOpts    []fletch.Option
}

// Option configures New.
type Option func(*config)

// WithClockStart sets the time the virtual clock starts at. Default: Epoch.
func WithClockStart(t time.Time) Option { return func(c *config) { c.start = t } }

// WithMigrations migrates an in-memory SQLite template database with the
// *.sql files of fsys and gives the test its own clone of it as TK.DB. The
// clone takes milliseconds, so every test gets a private database. Files
// with "-- +fletch up" / "-- +fletch down" sections, as fletch db generate
// writes them, apply their up section only.
func WithMigrations(fsys fs.FS) Option { return func(c *config) { c.migrations = fsys } }

// nockError maps SQLite constraint errors to the nock sentinels, as
// nock/sqlite does; testkit keeps to the modules its users already require.
func nockError(err error) error {
	var se *msqlite.Error
	if !errors.As(err, &se) {
		return err
	}
	switch se.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return fmt.Errorf("%w: %w", nock.ErrUniqueViolation, err)
	case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return fmt.Errorf("%w: %w", nock.ErrForeignKey, err)
	}
	return err
}

// upSections copies fsys with every Nock migration cut to its up section,
// since the template migrator runs a file whole.
func upSections(fsys fs.FS) (fs.FS, error) {
	out := fstest.MapFS{}
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if path.Ext(name) == ".sql" && bytes.Contains(b, []byte("-- +fletch ")) {
			m, err := migrate.Parse(name, b)
			if err != nil {
				return err
			}
			b = []byte(m.Up + "\n")
		}
		out[name] = &fstest.MapFile{Data: b, Mode: 0o644}
		return nil
	})
	return out, err
}

// WithTemplate gives the test a clone of a template built once per package
// with NewTemplate, so the migrations do not run for every test.
func WithTemplate(t *sqlite.Template) Option { return func(c *config) { c.template = t } }

// WithRoutes registers routes on the app's router.
func WithRoutes(fn func(*router.Router)) Option {
	return func(c *config) { c.routes = append(c.routes, fn) }
}

// WithAppOptions adds options for fletch.New. They come after the fakes, so
// they replace any of them.
func WithAppOptions(opts ...fletch.Option) Option {
	return func(c *config) { c.appOpts = append(c.appOpts, opts...) }
}

// NewTemplate migrates a template database once, for WithTemplate. Nock
// migrations apply their up section, as with WithMigrations.
func NewTemplate(ctx context.Context, migrations fs.FS) (*sqlite.Template, error) {
	if migrations != nil {
		var err error
		if migrations, err = upSections(migrations); err != nil {
			return nil, err
		}
	}
	return sqlite.NewTemplate(ctx, migrations)
}

// New builds an app on fakes. Everything it opens is closed when the test
// ends.
func New(tb testing.TB, opts ...Option) *TK {
	tb.Helper()
	tk, appOpts := build(tb, opts)
	tk.App = fletch.New(appOpts...)
	return tk
}

// Deps is what testkit hands to the constructor of NewFor: the fakes, on the
// test's virtual clock.
type Deps struct {
	Clock    *Clock
	Mailer   *mail.OutboxMailer
	Storage  storage.Store
	Cache    cache.Cache
	PubSub   pubsub.Broker
	Quiver   quiver.Queue
	Sessions auth.SessionStore
	Images   images.Service
	// DB is nil unless WithMigrations or WithTemplate was given.
	DB *sqlite.DB
	// Nock wraps DB; nil when DB is.
	Nock *nock.Database

	opts []fletch.Option
}

// Options returns fletch.New options that wire every fake of Deps, then the
// routes and app options given to NewFor. A constructor that builds its own
// fletch.App passes them to fletch.New; one that needs other options appends
// them after these.
func (d Deps) Options() []fletch.Option { return append([]fletch.Option(nil), d.opts...) }

// NewFor is New for an app that builds its own fletch.App: build gets the
// fakes and returns the app, which becomes TK.App. A build error fails the
// test.
func NewFor(tb testing.TB, build_ func(Deps) (*fletch.App, error), opts ...Option) *TK {
	tb.Helper()
	tk, appOpts := build(tb, opts)
	app, err := build_(Deps{
		Clock: tk.Clock, Mailer: tk.Mail, Storage: tk.Storage, Cache: tk.Cache,
		PubSub: tk.PubSub, Quiver: tk.Quiver, Sessions: tk.Sessions, Images: tk.Images,
		DB: tk.DB, Nock: tk.Nock, opts: appOpts,
	})
	if err != nil {
		tb.Fatalf("testkit: building the app: %v", err)
	}
	tk.App = app
	return tk
}

func build(tb testing.TB, opts []Option) (*TK, []fletch.Option) {
	tb.Helper()
	cfg := config{start: Epoch}
	for _, o := range opts {
		o(&cfg)
	}
	clock := NewClock(cfg.start)
	tk := &TK{
		tb:       tb,
		Clock:    clock,
		Mail:     mail.Outbox(),
		Storage:  storage.Memory(),
		Cache:    cache.Memory(cache.WithClock(clock.Now)),
		PubSub:   pubsub.Memory(),
		Sessions: auth.MemorySessions(auth.WithClock(clock.Now)),
		Images:   images.New(),
	}

	tpl := cfg.template
	if tpl == nil && cfg.migrations != nil {
		migrations, err := upSections(cfg.migrations)
		if err != nil {
			tb.Fatalf("testkit: reading the migrations: %v", err)
		}
		if tpl, err = sqlite.NewTemplate(context.Background(), migrations); err != nil {
			tb.Fatalf("testkit: migrating the template database: %v", err)
		}
	}
	queueOpts := []quiver.Option{quiver.WithClock(clock.Now)}
	if tpl != nil {
		tk.DB = tpl.Clone(tb)
		tk.Nock = nock.Wrap(tk.DB.DB, nock.SQLite, nock.WithErrorMapper(nockError))
		queueOpts = append(queueOpts, quiver.WithOutbox(tk.DB.DB))
	}
	tk.Quiver = quiver.Memory(queueOpts...)
	tk.Jobs = &Jobs{tb: tb, q: tk.Quiver}
	appOpts := []fletch.Option{
		fletch.WithMailer(tk.Mail),
		fletch.WithStorage(tk.Storage),
		fletch.WithCache(tk.Cache),
		fletch.WithPubSub(tk.PubSub),
		fletch.WithQuiver(tk.Quiver),
		fletch.WithSessions(tk.Sessions),
		fletch.WithImages(tk.Images),
	}
	if tk.DB != nil {
		appOpts = append(appOpts, fletch.WithDB(tk.DB.DB))
	}
	for _, fn := range cfg.routes {
		appOpts = append(appOpts, fletch.WithRoutes(fn))
	}
	appOpts = append(appOpts, cfg.appOpts...)
	tb.Cleanup(func() {
		tk.mu.Lock()
		defer tk.mu.Unlock()
		if tk.srv != nil {
			tk.srv.Close()
		}
	})
	return tk, appOpts
}

// Handler returns the app's HTTP handler.
func (tk *TK) Handler() http.Handler { return tk.App.Handler() }

// Server returns an in-memory server for the app, started on first use and
// closed when the test ends. Live needs it for WebSockets; plain requests
// go through Get and PostJSON. It opens no OS socket.
func (tk *TK) Server() *MemServer {
	tk.mu.Lock()
	defer tk.mu.Unlock()
	if tk.srv == nil {
		tk.srv = newMemServer(tk.Handler())
	}
	return tk.srv
}
