// Package migrate is nock's built-in migrator. It applies the timestamped
// .sql files of a directory, each split into "-- +fletch up" and
// "-- +fletch down" sections, on SQLite and Postgres with no external tool.
// Applied migrations are recorded in fletch_migrations with the SHA-256 of
// their file, so an edited migration is reported as drift.
package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/nock"
)

// Table is the default name of the table that records applied migrations.
const Table = "fletch_migrations"

var (
	// ErrChecksumDrift is returned by Up when an applied migration's file
	// changed since it ran.
	ErrChecksumDrift = errors.New("migrate: applied migration files changed")
	// ErrProduction is returned by Fresh in production without Force.
	ErrProduction = errors.New("migrate: refusing to drop every table in production without Force")
	// ErrIrreversible is returned by Down for a migration with no down
	// section.
	ErrIrreversible = errors.New("migrate: migration has no down section")
)

// Migration is one parsed file.
type Migration struct {
	Version       string
	Name          string
	File          string
	Up            string
	Down          string
	NoTransaction bool
	Checksum      string
}

var fileRe = regexp.MustCompile(`^(\d+)_([A-Za-z0-9_.-]+)\.sql$`)

// Parse reads one migration file. Text before the first directive is
// ignored. A file with no directives is all up.
func Parse(file string, content []byte) (Migration, error) {
	m := fileRe.FindStringSubmatch(path.Base(file))
	if m == nil {
		return Migration{}, fmt.Errorf("migrate: %s: name must be <digits>_<name>.sql", file)
	}
	sum := sha256.Sum256(content)
	out := Migration{Version: m[1], Name: m[2], File: path.Base(file), Checksum: hex.EncodeToString(sum[:])}
	var up, down strings.Builder
	section := ""
	directives := 0
	for line := range strings.Lines(string(content)) {
		t := strings.TrimSpace(line)
		if d, ok := strings.CutPrefix(t, "-- +fletch "); ok {
			directives++
			switch strings.TrimSpace(d) {
			case "up":
				section = "up"
			case "down":
				section = "down"
			case "no-transaction":
				out.NoTransaction = true
			default:
				return Migration{}, fmt.Errorf("migrate: %s: unknown directive %q", file, t)
			}
			continue
		}
		switch section {
		case "up":
			up.WriteString(line)
		case "down":
			down.WriteString(line)
		}
	}
	if directives == 0 {
		up.WriteString(string(content))
	}
	out.Up, out.Down = strings.TrimSpace(up.String()), strings.TrimSpace(down.String())
	return out, nil
}

// Load reads the migration files at the root of fsys in version order.
// Other files, such as snapshot.json, are skipped.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("migrate: read migrations: %w", err)
	}
	var out []Migration
	seen := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".sql" {
			continue
		}
		b, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		m, err := Parse(e.Name(), b)
		if err != nil {
			return nil, err
		}
		if other, dup := seen[m.Version]; dup {
			return nil, fmt.Errorf("migrate: %s and %s share version %s", other, m.File, m.Version)
		}
		seen[m.Version] = m.File
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b Migration) int { return compareVersions(a.Version, b.Version) })
	return out, nil
}

func compareVersions(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// Migrator applies a directory of migrations to one database.
type Migrator struct {
	db      *nock.Database
	fsys    fs.FS
	table   string
	lockKey int64
	allowDr bool
	now     func() time.Time
}

// Option configures New.
type Option func(*Migrator)

// WithTable records migrations in name instead of fletch_migrations.
func WithTable(name string) Option { return func(m *Migrator) { m.table = name } }

// WithLockKey sets the Postgres advisory lock key. The default is derived
// from the table name.
func WithLockKey(key int64) Option { return func(m *Migrator) { m.lockKey = key } }

// WithAllowDrift lets Up run when applied migration files have changed.
func WithAllowDrift() Option { return func(m *Migrator) { m.allowDr = true } }

// New returns a migrator for the migrations at the root of fsys.
func New(db *nock.Database, fsys fs.FS, opts ...Option) *Migrator {
	m := &Migrator{db: db, fsys: fsys, table: Table, now: time.Now}
	for _, o := range opts {
		o(m)
	}
	if m.lockKey == 0 {
		h := fnv.New64a()
		h.Write([]byte("fletch:" + m.table))
		m.lockKey = int64(h.Sum64() >> 1)
	}
	return m
}

func (m *Migrator) ph(n int) string {
	if m.db.Dialect() == nock.Postgres {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// session pins one connection, takes the migration lock on Postgres, and
// makes sure the table exists. SQLite takes its lock per migration with
// BEGIN IMMEDIATE.
func (m *Migrator) session(ctx context.Context, fn func(conn *sql.Conn) error) (err error) {
	conn, err := m.db.StdDB().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if m.db.Dialect() == nock.Postgres {
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", m.lockKey); err != nil {
			return fmt.Errorf("migrate: take advisory lock: %w", err)
		}
		defer func() {
			_, uerr := conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", m.lockKey)
			err = errors.Join(err, uerr)
		}()
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+nock.QuoteIdent(m.table)+` (
	version TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	checksum TEXT NOT NULL,
	applied_at TIMESTAMP NOT NULL
)`); err != nil {
		return fmt.Errorf("migrate: create %s: %w", m.table, err)
	}
	return fn(conn)
}

type applied struct {
	version, name, checksum string
	at                      time.Time
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (m *Migrator) applied(ctx context.Context, q querier) (map[string]applied, error) {
	rows, err := q.QueryContext(ctx, `SELECT version, name, checksum, applied_at FROM `+nock.QuoteIdent(m.table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]applied{}
	for rows.Next() {
		var a applied
		var at any
		if err := rows.Scan(&a.version, &a.name, &a.checksum, &at); err != nil {
			return nil, err
		}
		a.at = toTime(at)
		out[a.version] = a
	}
	return out, rows.Err()
}

func toTime(v any) time.Time {
	switch x := v.(type) {
	case time.Time:
		return x
	case []byte:
		return parseTime(string(x))
	case string:
		return parseTime(x)
	}
	return time.Time{}
}

func parseTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999 -0700 MST"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Up applies every pending migration in version order and returns them. It
// refuses to run when an applied file changed, unless WithAllowDrift.
func (m *Migrator) Up(ctx context.Context) ([]Migration, error) {
	migs, err := Load(m.fsys)
	if err != nil {
		return nil, err
	}
	var done []Migration
	err = m.session(ctx, func(conn *sql.Conn) error {
		have, err := m.applied(ctx, conn)
		if err != nil {
			return err
		}
		if !m.allowDr {
			var drift []string
			for _, mg := range migs {
				if a, ok := have[mg.Version]; ok && a.checksum != mg.Checksum {
					drift = append(drift, mg.File)
				}
			}
			if len(drift) > 0 {
				return fmt.Errorf("%w: %s", ErrChecksumDrift, strings.Join(drift, ", "))
			}
		}
		for _, mg := range migs {
			if _, ok := have[mg.Version]; ok {
				continue
			}
			ran, err := m.apply(ctx, conn, mg, true, func(ctx context.Context, ex execer) error {
				_, err := ex.ExecContext(ctx, `INSERT INTO `+nock.QuoteIdent(m.table)+` (version, name, checksum, applied_at) VALUES (`+m.ph(1)+`, `+m.ph(2)+`, `+m.ph(3)+`, `+m.ph(4)+`)`,
					mg.Version, mg.Name, mg.Checksum, m.now().UTC())
				return err
			})
			if err != nil {
				return fmt.Errorf("migrate: up %s: %w", mg.File, err)
			}
			if ran {
				done = append(done, mg)
			}
		}
		return nil
	})
	return done, err
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// apply runs body and record together. Postgres runs them in a transaction
// under the session's advisory lock. SQLite runs them in BEGIN IMMEDIATE and
// checks again that the version is still pending, since its lock is taken
// here. A no-transaction migration runs as written; if it fails the
// connection is discarded, so a half-run script's session state (such as
// PRAGMA foreign_keys = OFF) does not leak.
func (m *Migrator) apply(ctx context.Context, conn *sql.Conn, mg Migration, up bool, record func(context.Context, execer) error) (bool, error) {
	body := mg.Down
	if up {
		body = mg.Up
	}
	if mg.NoTransaction {
		if body != "" {
			var kept []sqliteIndex
			if m.db.Dialect() == nock.SQLite {
				var err error
				if kept, err = sqliteIndexes(ctx, conn); err != nil {
					return false, err
				}
			}
			if _, err := conn.ExecContext(ctx, body); err != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				return false, err
			}
			if err := restoreSQLiteIndexes(ctx, conn, kept, body); err != nil {
				return false, err
			}
		}
		return true, record(ctx, conn)
	}
	if m.db.Dialect() == nock.SQLite {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return false, err
		}
		ok, err := m.sqliteStep(ctx, conn, mg, up, body, record)
		if err != nil {
			return false, errors.Join(err, sqliteRollback(ctx, conn))
		}
		if !ok {
			return false, sqliteRollback(ctx, conn)
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return false, errors.Join(err, sqliteRollback(ctx, conn))
		}
		return true, nil
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	if body != "" {
		if _, err := tx.ExecContext(ctx, body); err != nil {
			tx.Rollback()
			return false, err
		}
	}
	if err := record(ctx, tx); err != nil {
		tx.Rollback()
		return false, err
	}
	return true, tx.Commit()
}

// sqliteRollback ends the BEGIN IMMEDIATE that apply opened. A failed COMMIT
// leaves it open, and a connection returned to the pool inside it would run
// every later statement in the abandoned transaction, so when ROLLBACK fails
// too the connection is discarded.
func sqliteRollback(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	if err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return err
}

func (m *Migrator) sqliteStep(ctx context.Context, conn *sql.Conn, mg Migration, up bool, body string, record func(context.Context, execer) error) (bool, error) {
	have, err := m.applied(ctx, conn)
	if err != nil {
		return false, err
	}
	if _, isApplied := have[mg.Version]; isApplied == up {
		return false, nil
	}
	if body != "" {
		kept, err := sqliteIndexes(ctx, conn)
		if err != nil {
			return false, err
		}
		if _, err := conn.ExecContext(ctx, body); err != nil {
			return false, err
		}
		if err := restoreSQLiteIndexes(ctx, conn, kept, body); err != nil {
			return false, err
		}
	}
	return true, record(ctx, conn)
}

type sqliteIndex struct {
	name, table, sql string
	columns          []string
}

// sqliteIndexes lists the explicitly created indexes, with the columns each
// names. Expression parts of an index have no column name and are left out.
func sqliteIndexes(ctx context.Context, conn *sql.Conn) ([]sqliteIndex, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name, tbl_name, sql FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	var out []sqliteIndex
	for rows.Next() {
		var ix sqliteIndex
		if err := rows.Scan(&ix.name, &ix.table, &ix.sql); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, ix)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		cols, err := strings1(ctx, conn, `SELECT name FROM pragma_index_info(?) WHERE name IS NOT NULL`, out[i].name)
		if err != nil {
			return nil, err
		}
		out[i].columns = cols
	}
	return out, nil
}

const sqlIdentPat = `"(?:[^"]|"")+"|` + "`(?:[^`]|``)+`" + `|\[[^\]]+\]|\w+`

var (
	dropIndexRe = regexp.MustCompile(`(?i)\bDROP\s+INDEX\s+(?:IF\s+EXISTS\s+)?(?:(?:` + sqlIdentPat + `)\s*\.\s*)?(` + sqlIdentPat + `)`)
	dropTableRe = regexp.MustCompile(`(?i)\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:(?:` + sqlIdentPat + `)\s*\.\s*)?(` + sqlIdentPat + `)`)
)

func unquoteSQLIdent(name string) string {
	if len(name) >= 2 {
		switch name[0] {
		case '"':
			return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
		case '`':
			return strings.ReplaceAll(name[1:len(name)-1], "``", "`")
		case '[':
			return name[1 : len(name)-1]
		}
	}
	return name
}

func stripSQLComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			b.WriteByte(q)
			i++
			for i < len(s) {
				b.WriteByte(s[i])
				if s[i] == q {
					i++
					if i < len(s) && s[i] == q {
						b.WriteByte(s[i])
						i++
						continue
					}
					break
				}
				i++
			}
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				i += 2
				for i < len(s) && s[i] != '\n' {
					i++
				}
				b.WriteByte(' ')
				continue
			}
			b.WriteByte(s[i])
			i++
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				if i+1 < len(s) {
					i += 2
				}
				b.WriteByte(' ')
				continue
			}
			b.WriteByte(s[i])
			i++
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

func droppedNames(re *regexp.Regexp, body string) map[string]bool {
	out := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		out[strings.ToLower(unquoteSQLIdent(m[1]))] = true
	}
	return out
}

// restoreSQLiteIndexes recreates indexes that a SQLite table rebuild (DROP
// TABLE, then renaming a copy into its place) removed as a side effect. An
// index on a table that was not dropped, an index the migration dropped by
// name, or one whose table or columns are gone stays gone.
func restoreSQLiteIndexes(ctx context.Context, conn *sql.Conn, before []sqliteIndex, body string) error {
	if len(before) == 0 {
		return nil
	}
	clean := stripSQLComments(body)
	rebuiltTables := droppedNames(dropTableRe, clean)
	if len(rebuiltTables) == 0 {
		return nil
	}
	after, err := sqliteIndexes(ctx, conn)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, ix := range after {
		exists[strings.ToLower(ix.name)] = true
	}
	dropped := droppedNames(dropIndexRe, clean)
	for _, ix := range before {
		if !rebuiltTables[strings.ToLower(ix.table)] {
			continue
		}
		key := strings.ToLower(ix.name)
		if exists[key] || dropped[key] {
			continue
		}
		cols, err := strings1(ctx, conn, `SELECT name FROM pragma_table_info(?)`, ix.table)
		if err != nil {
			return err
		}
		if len(cols) == 0 || !hasColumns(cols, ix.columns) {
			continue
		}
		if _, err := conn.ExecContext(ctx, ix.sql); err != nil {
			return fmt.Errorf("restore index %s on %s: %w", ix.name, ix.table, err)
		}
	}
	return nil
}

func hasColumns(have, want []string) bool {
	set := map[string]bool{}
	for _, c := range have {
		set[strings.ToLower(c)] = true
	}
	for _, c := range want {
		if !set[strings.ToLower(c)] {
			return false
		}
	}
	return true
}

// Down rolls back the newest steps applied migrations, newest first, and
// returns them. Each needs its file and a down section.
func (m *Migrator) Down(ctx context.Context, steps int) ([]Migration, error) {
	if steps < 1 {
		return nil, errors.New("migrate: Down needs at least one step")
	}
	migs, err := Load(m.fsys)
	if err != nil {
		return nil, err
	}
	byVersion := map[string]Migration{}
	for _, mg := range migs {
		byVersion[mg.Version] = mg
	}
	var done []Migration
	err = m.session(ctx, func(conn *sql.Conn) error {
		have, err := m.applied(ctx, conn)
		if err != nil {
			return err
		}
		var versions []string
		for v := range have {
			versions = append(versions, v)
		}
		slices.SortFunc(versions, func(a, b string) int { return compareVersions(b, a) })
		if len(versions) > steps {
			versions = versions[:steps]
		}
		for _, v := range versions {
			mg, ok := byVersion[v]
			if !ok {
				return fmt.Errorf("migrate: down %s_%s: its file is missing", v, have[v].name)
			}
			if mg.Down == "" {
				return fmt.Errorf("%w: %s", ErrIrreversible, mg.File)
			}
			ran, err := m.apply(ctx, conn, mg, false, func(ctx context.Context, ex execer) error {
				_, err := ex.ExecContext(ctx, `DELETE FROM `+nock.QuoteIdent(m.table)+` WHERE version = `+m.ph(1), mg.Version)
				return err
			})
			if err != nil {
				return fmt.Errorf("migrate: down %s: %w", mg.File, err)
			}
			if ran {
				done = append(done, mg)
			}
		}
		return nil
	})
	return done, err
}

// The states Status reports.
const (
	StatusApplied = "applied"
	StatusPending = "pending"
	// StatusMissing is an applied migration whose file is gone.
	StatusMissing = "missing"
)

// MigrationStatus is one row of Status.
type MigrationStatus struct {
	Version   string    `json:"version"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	AppliedAt time.Time `json:"applied_at,omitzero"`
	// Drift is true when the file changed after it was applied.
	Drift bool `json:"drift,omitempty"`
}

// Status lists every migration file and every applied migration in version
// order.
func (m *Migrator) Status(ctx context.Context) ([]MigrationStatus, error) {
	migs, err := Load(m.fsys)
	if err != nil {
		return nil, err
	}
	var out []MigrationStatus
	err = m.session(ctx, func(conn *sql.Conn) error {
		have, err := m.applied(ctx, conn)
		if err != nil {
			return err
		}
		for _, mg := range migs {
			s := MigrationStatus{Version: mg.Version, Name: mg.Name, Status: StatusPending}
			if a, ok := have[mg.Version]; ok {
				s.Status, s.AppliedAt, s.Drift = StatusApplied, a.at, a.checksum != mg.Checksum
				delete(have, mg.Version)
			}
			out = append(out, s)
		}
		for _, a := range have {
			out = append(out, MigrationStatus{Version: a.version, Name: a.name, Status: StatusMissing, AppliedAt: a.at})
		}
		return nil
	})
	slices.SortFunc(out, func(a, b MigrationStatus) int { return compareVersions(a.Version, b.Version) })
	return out, err
}

// FreshOptions guard Fresh.
type FreshOptions struct {
	IsProduction bool
	Force        bool
}

// Fresh drops every table and view (in the current schema on Postgres) and
// runs Up. In production it needs Force.
func (m *Migrator) Fresh(ctx context.Context, opts FreshOptions) ([]Migration, error) {
	if opts.IsProduction && !opts.Force {
		return nil, ErrProduction
	}
	conn, err := m.db.StdDB().Conn(ctx)
	if err != nil {
		return nil, err
	}
	err = m.dropAll(ctx, conn)
	conn.Close()
	if err != nil {
		return nil, fmt.Errorf("migrate: fresh: %w", err)
	}
	return m.Up(ctx)
}

func (m *Migrator) dropAll(ctx context.Context, conn *sql.Conn) error {
	if m.db.Dialect() == nock.Postgres {
		var stmts []string
		for _, q := range []struct{ kind, query string }{
			{"VIEW", `SELECT table_name FROM information_schema.views WHERE table_schema = current_schema()`},
			{"TABLE", `SELECT tablename FROM pg_tables WHERE schemaname = current_schema()`},
		} {
			names, err := strings1(ctx, conn, q.query)
			if err != nil {
				return err
			}
			for _, n := range names {
				stmts = append(stmts, "DROP "+q.kind+" IF EXISTS "+nock.QuoteIdent(n)+" CASCADE")
			}
		}
		for _, s := range stmts {
			if _, err := conn.ExecContext(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}
	views, err := strings1(ctx, conn, `SELECT name FROM sqlite_master WHERE type = 'view'`)
	if err != nil {
		return err
	}
	tables, err := strings1(ctx, conn, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON") }()
	for _, v := range views {
		if _, err := conn.ExecContext(ctx, "DROP VIEW IF EXISTS "+nock.QuoteIdent(v)); err != nil {
			return err
		}
	}
	for _, t := range tables {
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+nock.QuoteIdent(t)); err != nil {
			return err
		}
	}
	return nil
}

func strings1(ctx context.Context, conn *sql.Conn, query string, args ...any) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Seeder fills the database with data. Each runs in its own transaction.
type Seeder interface {
	Seed(ctx context.Context, tx nock.Executor) error
}

// SeederFunc adapts a function to Seeder.
type SeederFunc func(ctx context.Context, tx nock.Executor) error

// Seed calls f.
func (f SeederFunc) Seed(ctx context.Context, tx nock.Executor) error { return f(ctx, tx) }

// Seed runs seeders in order, each in a transaction, and stops at the first
// error.
func (m *Migrator) Seed(ctx context.Context, seeders ...Seeder) error {
	for i, s := range seeders {
		err := nock.Tx(ctx, m.db, func(tx nock.Executor) error { return s.Seed(ctx, tx) })
		if err != nil {
			return fmt.Errorf("migrate: seeder %d: %w", i+1, err)
		}
	}
	return nil
}
