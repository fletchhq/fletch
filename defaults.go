package fletch

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/sqlite"
	"github.com/fletchhq/fletch/storage"
)

// The defaults of every subsystem. None does I/O until first use: disk
// storage creates its folder on the first Put, and database-backed stores
// create their tables on first use.

func defaultStorage() storage.Store { return storage.Disk(filepath.Join("data", "uploads")) }

// defaultImages reads Stored refs from store. An in-memory store means a
// test or dev run, so its variants stay in memory too instead of landing in
// data/variants of the working directory.
func defaultImages(store storage.Store, extra []images.Option) images.Service {
	opts := []images.Option{images.WithSource(images.KindStored, images.StorageSource(store))}
	if store.Describe().Provider == "storage.memory" {
		opts = append(opts, images.WithVariants(images.MemoryVariants()))
	}
	return images.New(append(opts, extra...)...)
}

func defaultCache() cache.Cache { return ObserveCache(cache.Memory()) }

func defaultBroker() pubsub.Broker { return pubsub.Memory() }

func defaultMailer() mail.Mailer { return mail.Outbox() }

func defaultAuth() auth.Authenticator { return auth.NoAuth() }

// defaultQueue is the SQLite-backed queue when the app has a SQLite
// database, and an in-process queue otherwise: quiver/sqlite speaks only SQLite.
func defaultQueue(db *sql.DB, opts ...quiver.Option) quiver.Queue {
	if db != nil && !isPostgres(db) {
		return sqlite.New(db, opts...)
	}
	return quiver.Memory(opts...)
}

func defaultSessions(db *sql.DB, now func() time.Time) auth.SessionStore {
	clock := auth.WithClock(now)
	switch {
	case db == nil:
		return auth.MemorySessions(clock)
	case isPostgres(db):
		return auth.DBSessions(db, auth.WithPostgres(), clock)
	}
	return auth.DBSessions(db, clock)
}

// isPostgres tells the Postgres drivers (pgx, lib/pq) from SQLite by the
// package of the driver type; db.Driver does not connect.
func isPostgres(db *sql.DB) bool {
	t := reflect.TypeOf(db.Driver())
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return false
	}
	p := strings.ToLower(t.PkgPath())
	return strings.Contains(p, "pgx") || strings.Contains(p, "lib/pq") || strings.Contains(p, "postgres")
}

// noAssets is the file system behind the default asset Resolver before a
// pipeline build exists: an empty manifest over nothing.
type noAssets struct{}

func (noAssets) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}
