package fletch

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"reflect"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
)

// NockDB is a Nock database: a *nock.Database, or a driver's database that
// embeds one (nock/postgres.DB, nock/sqlite.DB).
type NockDB interface {
	nock.DB
	StdDB() *sql.DB
	AddObserver(o nock.QueryObserver) (remove func())
}

// WithNock sets the app's Nock database. Its *sql.DB becomes the app's
// database (see WithDB) unless WithDB is given too, its statements show in
// the dev dashboard's Queries panel, and the app's command line gets db
// migrate|rollback|status|fresh|seed.
func WithNock(db NockDB) Option { return func(a *App) { a.nock = db } }

// Nock returns the database given to WithNock, or nil.
func (a *App) Nock() NockDB { return a.nock }

// NockObserver returns an observer that sends statements to the dev
// dashboard while one is running, for a Nock database the app does not
// pass to WithNock (nock.WithObserver, nock/postgres.WithObserver).
func (a *App) NockObserver() nock.QueryObserver { return devQueryObserver{} }

// WithMigrations sets the migrations the app's db and migrate commands
// apply, usually an embed.FS of database/migrations, so a deployed binary
// migrates without the source tree. Default: the database/migrations
// directory.
func WithMigrations(fsys fs.FS) Option { return func(a *App) { a.migrations = fsys } }

// WithSeeders sets what the app's db seed command runs, in order.
func WithSeeders(s ...migrate.Seeder) Option {
	return func(a *App) { a.seeders = append(a.seeders, s...) }
}

// WithPgxPool sets the app's Postgres pool: a *pgxpool.Pool, a
// data/postgres.Pool, or a nock/postgres.DB. Handlers reach it with Pool.
// When it has a database/sql view (StdDB, or an embedded *sql.DB) and
// WithDB is not given, that view becomes the app's database; a Replica()
// *sql.DB becomes what ReadDB returns. /readyz pings it.
func WithPgxPool(pool any) Option { return func(a *App) { a.pool = pool } }

// adoptDatabases fills the app's *sql.DB and replica from WithNock and
// WithPgxPool.
func (a *App) adoptDatabases() {
	if a.db == nil && a.nock != nil {
		a.db = a.nock.StdDB()
	}
	if a.pool == nil {
		return
	}
	if a.db == nil {
		a.db = sqlView(a.pool)
	}
	if r, ok := a.pool.(interface{ Replica() *sql.DB }); ok {
		a.replica = r.Replica()
	}
}

// sqlView is v's *sql.DB: StdDB(), or an embedded *sql.DB field.
func sqlView(v any) *sql.DB {
	if s, ok := v.(interface{ StdDB() *sql.DB }); ok {
		return s.StdDB()
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	if f := rv.FieldByName("DB"); f.IsValid() && f.CanInterface() {
		db, _ := f.Interface().(*sql.DB)
		return db
	}
	return nil
}

// requestApp is the app serving ctx's request; it works with a *live.Ctx too.
func requestApp(ctx context.Context) *App {
	if a := AppFrom(ctx); a != nil {
		return a
	}
	if lc, ok := ctx.(*live.Ctx); ok {
		if r := lc.Request(); r != nil {
			return AppFrom(r.Context())
		}
	}
	return nil
}

// Pool returns the pool given to WithPgxPool as a T, such as
// *pgxpool.Pool or *postgres.Pool, for the app serving ctx. A wrapper whose
// Pool() method returns a T works too. ok is false without a pool of that
// type.
func Pool[T any](ctx context.Context) (pool T, ok bool) {
	a := requestApp(ctx)
	if a == nil || a.pool == nil {
		return pool, false
	}
	if p, ok := a.pool.(T); ok {
		return p, true
	}
	p, ok := nativePool(a.pool).(T)
	return p, ok
}

// ReadDB returns the read replica of the app serving ctx (the Replica of
// WithPgxPool), or its primary database when it has none.
func ReadDB(ctx context.Context) *sql.DB {
	if a := requestApp(ctx); a != nil && a.replica != nil {
		return a.replica
	}
	return DB(ctx)
}

// migrator is the Nock migrator over the app's database.
func (a *App) migrator(fsys fs.FS) (*migrate.Migrator, error) {
	switch db := a.nock.(type) {
	case interface {
		Migrator(fs.FS, ...migrate.Option) *migrate.Migrator
	}:
		return db.Migrator(fsys), nil
	case *nock.Database:
		return migrate.New(db, fsys), nil
	}
	if a.db == nil {
		return nil, fmt.Errorf("the app has no database; configure fletch.WithNock or fletch.WithDB")
	}
	dialect := nock.SQLite
	if isPostgres(a.db) {
		dialect = nock.Postgres
	}
	return migrate.New(nock.Wrap(a.db, dialect), fsys), nil
}

// queryRingSize is how many statements the dashboard keeps.
const queryRingSize = 500

// devQuery is one Nock statement in the dev dashboard.
type devQuery struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"`
	Op         string    `json:"op"`
	SQL        string    `json:"sql"`
	Args       []string  `json:"args,omitempty"`
	DurationMS float64   `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
	Caller     string    `json:"caller,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
	// Shape is SQL with its values replaced by "?", for the N+1 detector.
	Shape string `json:"shape"`
	Slow  bool   `json:"slow,omitempty"`
	// args are the arguments EXPLAIN reuses, kept only when every one is
	// a plain value; nil otherwise.
	args []any
}

var devQueries = &ring[devQuery]{size: queryRingSize}

// devQueryObserver records statements while a dashboard runs.
type devQueryObserver struct{}

func (devQueryObserver) ObserveQuery(e nock.QueryEvent) {
	if !devHub.isActive() {
		return
	}
	q := devQueries.add(func(id int64) devQuery {
		d := devQuery{ID: id, Time: e.Start, Op: e.Op, SQL: e.SQL, DurationMS: float64(e.Duration.Microseconds()) / 1000, Caller: e.Caller, Shape: queryShape(e.SQL), args: plainArgs(e.Args)}
		d.Slow = d.DurationMS >= slowQueryMS()
		if e.Context != nil {
			d.RequestID = RequestIDFrom(e.Context)
		}
		for _, arg := range e.Args {
			s := fmt.Sprint(arg)
			if len(s) > 200 {
				s = s[:200] + "…"
			}
			d.Args = append(d.Args, s)
		}
		if e.Err != nil {
			d.Error = e.Err.Error()
		}
		return d
	})
	devHub.events.publish("query", q)
}

// plainArgs copies args when every one is a plain value EXPLAIN can bind
// again, and returns nil otherwise.
func plainArgs(args []any) []any {
	if len(args) == 0 {
		return []any{}
	}
	out := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, time.Time:
			out[i] = v
		case string:
			if len(v) > 4096 {
				return nil
			}
			out[i] = v
		default:
			return nil
		}
	}
	return out
}

// dbConnections describes the app's primary database and read replica for
// the db_connections tool and inspect section, with passwords redacted.
func (a *App) dbConnections(ctx context.Context) []ax.DBConnection {
	if a.db == nil {
		return nil
	}
	driver := dbDriver(a)
	primary := ax.DBConnection{Role: "primary", Driver: driver, Pool: poolStats(a.db)}
	if dsn := a.primaryDSN(ctx, driver); dsn != "" {
		primary.DSN = data.RedactDSN(dsn)
	}
	out := []ax.DBConnection{primary}
	if a.replica != nil && a.replica != a.db {
		replica := ax.DBConnection{Role: "replica", Driver: driver, Pool: poolStats(a.replica)}
		for _, v := range []any{a.nock, a.pool} {
			if dsn := connString(v, "ReplicaPool"); dsn != "" {
				replica.DSN = data.RedactDSN(dsn)
				break
			}
		}
		out = append(out, replica)
	}
	return out
}

// primaryDSN is the connection string of a pgx pool behind WithNock or
// WithPgxPool, or the main file of a SQLite database.
func (a *App) primaryDSN(ctx context.Context, driver string) string {
	for _, v := range []any{a.pool, a.nock} {
		if dsn := connString(v, "Pool"); dsn != "" {
			return dsn
		}
	}
	if driver != "sqlite" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var file string
	_ = a.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file)
	return file
}

// connString follows v.<method>().Config().ConnString(), the shape of a
// pgxpool.Pool behind nock/postgres and data/postgres, without linking pgx.
func connString(v any, method string) string {
	if v == nil {
		return ""
	}
	rv := reflect.ValueOf(v)
	for _, name := range []string{method, "Config", "ConnString"} {
		m := rv.MethodByName(name)
		if !m.IsValid() || m.Type().NumIn() != 0 || m.Type().NumOut() != 1 {
			return ""
		}
		rv = m.Call(nil)[0]
		if (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) && rv.IsNil() {
			return ""
		}
	}
	s, _ := rv.Interface().(string)
	return s
}

func poolStats(db *sql.DB) *ax.DBPoolStats {
	st := db.Stats()
	return &ax.DBPoolStats{
		MaxOpen: st.MaxOpenConnections, Open: st.OpenConnections, InUse: st.InUse, Idle: st.Idle,
		WaitCount: st.WaitCount, WaitDurationMS: st.WaitDuration.Milliseconds(),
	}
}
