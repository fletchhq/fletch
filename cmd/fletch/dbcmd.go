package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/config"
	"github.com/fletchhq/fletch/data/migrate"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	nmigrate "github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/postgres"
	"github.com/fletchhq/fletch/nock/sqlite"
)

const (
	migrationsDir   = "database/migrations"
	legacyMigDir    = "db/migrations"
	defaultSQLiteDB = "storage/app.db"
)

// toolRunner runs Atlas and Bob; tests replace it.
var toolRunner = migrate.Runner{}

const dbUsage = `usage:
  fletch db generate [name] [--dialect sqlite|postgres] [--rename table.old:new]... [--non-interactive] [--dry-run] [--json]
  fletch db migrate [--dsn <url|file>] [--json]
  fletch db rollback [--steps N] [--dsn <url|file>] [--json]
  fletch db status [--dsn <url|file>] [--json]
  fletch db fresh [--seed] [--force] [--dsn <url|file>]
  fletch db seed [--dsn <url|file>]`

// dbCmd is fletch db: the schema differ and the built-in migrator. The
// Atlas commands of earlier versions still run for an app that has db/migrations
// and no database/migrations.
func dbCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, dbUsage)
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "generate":
		return dbGenerate(rest, stdout, stderr)
	case "migrate":
		if legacyDB(rest) {
			return dbLegacyMigrate(ctx, rest, stdout, stderr)
		}
		return dbMigrate(ctx, rest, stdout, stderr)
	case "rollback":
		return dbRollback(ctx, rest, stdout, stderr)
	case "status":
		return dbStatus(ctx, rest, stdout, stderr)
	case "fresh":
		return dbFresh(ctx, rest, stdout, stderr)
	case "seed":
		return dbSeed(ctx, rest, stdout, stderr)
	case "diff":
		return dbLegacyDiff(ctx, rest, stdout, stderr)
	}
	fmt.Fprintln(stderr, dbUsage)
	return 2
}

type dbFlags struct {
	dsn    *string
	asJSON *bool
}

func newDBFlags(name string, stderr io.Writer) (*flag.FlagSet, dbFlags) {
	fl := newFlags("db "+name, stderr)
	return fl, dbFlags{
		dsn:    fl.String("dsn", "", "database URL or SQLite file (default $DATABASE_URL, else "+defaultSQLiteDB+")"),
		asJSON: fl.Bool("json", false, "print JSON"),
	}
}

func dbDSN(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	return defaultSQLiteDB
}

func isPostgresDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// sqliteTarget turns sqlite://path, sqlite:path, and file:path into what the
// SQLite driver opens.
func sqliteTarget(dsn string) string {
	for _, p := range []string{"sqlite3://", "sqlite://", "sqlite:"} {
		if rest, ok := strings.CutPrefix(dsn, p); ok {
			return rest
		}
	}
	return dsn
}

type openedDB struct {
	*nock.Database
	closer  io.Closer
	migrate func(fsDir string) *nmigrate.Migrator
}

func (o *openedDB) Close() error { return o.closer.Close() }

// openDB opens the app's database for the migrator: Postgres through a pgx
// pool, anything else as a SQLite file that is created when missing.
func openDB(ctx context.Context, dsn string) (*openedDB, error) {
	if isPostgresDSN(dsn) {
		db, err := postgres.Open(ctx, dsn)
		if err != nil {
			return nil, err
		}
		return &openedDB{Database: db.Database, closer: db, migrate: func(dir string) *nmigrate.Migrator { return db.Migrator(os.DirFS(dir)) }}, nil
	}
	target := sqliteTarget(dsn)
	if target != "" && target != ":memory:" && !strings.HasPrefix(target, "file:") {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sqlite.Open(target)
	if err != nil {
		return nil, err
	}
	return &openedDB{Database: db.Database, closer: db, migrate: func(dir string) *nmigrate.Migrator { return db.Migrator(os.DirFS(dir)) }}, nil
}

func requireMigrations() error {
	if st, err := os.Stat(migrationsDir); err != nil || !st.IsDir() {
		return &ax.ToolError{Code: "no_migrations", Message: "no " + migrationsDir + " directory", Hint: "run fletch db generate <name>, or fletch make migration <name>"}
	}
	return nil
}

// dbFail reports a failed db command: {"error":{...}} on stdout with
// --json, else text on stderr.
func dbFail(stdout, stderr io.Writer, sub string, asJSON bool, err error) int {
	if asJSON {
		writeJSONError(stdout, "db_failed", err)
	} else {
		fmt.Fprintln(stderr, "fletch db "+sub+":", err)
	}
	return 1
}

func dbUsageFail(stdout, stderr io.Writer, asJSON bool) int {
	if asJSON {
		writeJSONError(stdout, "bad_arguments", &ax.ToolError{Code: "bad_arguments", Message: dbUsage})
	} else {
		fmt.Fprintln(stderr, dbUsage)
	}
	return 2
}

// dbTarget is the database a DSN names, for output: a Postgres URL with its
// password masked, or the SQLite file.
func dbTarget(dsn string) string {
	if isPostgresDSN(dsn) {
		out, _ := config.RedactURLPassword(dsn)
		return out
	}
	return sqliteTarget(dsn)
}

// dbSource says where dbDSN found the DSN.
func dbSource(flagValue string) string {
	switch {
	case flagValue != "":
		return "--dsn"
	case os.Getenv("DATABASE_URL") != "":
		return "$DATABASE_URL"
	}
	return "default"
}

// openDBFor is openDB with the database named in its error.
func openDBFor(ctx context.Context, dsn string) (*openedDB, error) {
	db, err := openDB(ctx, dsn)
	if err != nil {
		return nil, &ax.ToolError{Code: "db_open_failed", Message: fmt.Sprintf("open %s: %v", dbTarget(dsn), err), Hint: "pass --dsn, or set DATABASE_URL"}
	}
	return db, nil
}

type migrationRow struct {
	Version string `json:"version"`
	Name    string `json:"name"`
}

func printMigrations(stdout io.Writer, verb string, ms []nmigrate.Migration, empty string, asJSON bool) int {
	rows := make([]migrationRow, 0, len(ms))
	for _, m := range ms {
		rows = append(rows, migrationRow{m.Version, m.Name})
	}
	if asJSON {
		b, _ := json.MarshalIndent(map[string]any{verb: rows}, "", "  ")
		fmt.Fprintf(stdout, "%s\n", b)
		return 0
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, empty)
	}
	for _, r := range rows {
		fmt.Fprintf(stdout, "%s %s_%s\n", verb, r.Version, r.Name)
	}
	return 0
}

func dbMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl, f := newDBFlags("migrate", stderr)
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		return dbUsageFail(stdout, stderr, *f.asJSON)
	}
	if err := requireMigrations(); err != nil {
		return dbFail(stdout, stderr, "migrate", *f.asJSON, err)
	}
	db, err := openDBFor(ctx, dbDSN(*f.dsn))
	if err != nil {
		return dbFail(stdout, stderr, "migrate", *f.asJSON, err)
	}
	defer db.Close()
	done, err := db.migrate(migrationsDir).Up(ctx)
	if err != nil {
		return dbFail(stdout, stderr, "migrate", *f.asJSON, err)
	}
	return printMigrations(stdout, "applied", done, "up to date", *f.asJSON)
}

func dbRollback(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl, f := newDBFlags("rollback", stderr)
	steps := fl.Int("steps", 1, "migrations to roll back")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 || *steps < 1 {
		return dbUsageFail(stdout, stderr, *f.asJSON)
	}
	if err := requireMigrations(); err != nil {
		return dbFail(stdout, stderr, "rollback", *f.asJSON, err)
	}
	db, err := openDBFor(ctx, dbDSN(*f.dsn))
	if err != nil {
		return dbFail(stdout, stderr, "rollback", *f.asJSON, err)
	}
	defer db.Close()
	done, err := db.migrate(migrationsDir).Down(ctx, *steps)
	if err != nil {
		return dbFail(stdout, stderr, "rollback", *f.asJSON, err)
	}
	return printMigrations(stdout, "rolled back", done, "nothing to roll back", *f.asJSON)
}

type statusRow struct {
	Version   string `json:"version"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	AppliedAt string `json:"applied_at,omitempty"`
	Drift     bool   `json:"checksum_drift"`
}

func dbStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl, f := newDBFlags("status", stderr)
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		return dbUsageFail(stdout, stderr, *f.asJSON)
	}
	if err := requireMigrations(); err != nil {
		return dbFail(stdout, stderr, "status", *f.asJSON, err)
	}
	db, err := openDBFor(ctx, dbDSN(*f.dsn))
	if err != nil {
		return dbFail(stdout, stderr, "status", *f.asJSON, err)
	}
	defer db.Close()
	st, err := db.migrate(migrationsDir).Status(ctx)
	if err != nil {
		return dbFail(stdout, stderr, "status", *f.asJSON, err)
	}
	rows := make([]statusRow, 0, len(st))
	for _, s := range st {
		r := statusRow{Version: s.Version, Name: s.Name, Status: s.Status, Drift: s.Drift}
		if !s.AppliedAt.IsZero() {
			r.AppliedAt = s.AppliedAt.UTC().Format(time.RFC3339)
		}
		rows = append(rows, r)
	}
	dsn := dbDSN(*f.dsn)
	if *f.asJSON {
		return writeValue(stdout, stderr, map[string]any{"database": dbTarget(dsn), "database_source": dbSource(*f.dsn), "migrations": rows})
	}
	fmt.Fprintf(stdout, "database: %s (%s)\n", dbTarget(dsn), dbSource(*f.dsn))
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no migrations")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "VERSION\tNAME\tSTATUS\tAPPLIED AT\tDRIFT")
	for _, r := range rows {
		applied, drift := "-", "-"
		if r.AppliedAt != "" {
			applied = r.AppliedAt
		}
		if r.Drift {
			drift = "CHANGED"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Version, r.Name, r.Status, applied, drift)
	}
	tw.Flush()
	return 0
}

func dbFresh(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl, f := newDBFlags("fresh", stderr)
	seed := fl.Bool("seed", false, "run the seeders afterwards")
	force := fl.Bool("force", false, "allow it when APP_ENV is production")
	if err := fl.Parse(interspersed(args, "json", "seed", "force")); err != nil || fl.NArg() > 0 {
		return dbUsageFail(stdout, stderr, *f.asJSON)
	}
	if err := requireMigrations(); err != nil {
		return dbFail(stdout, stderr, "fresh", *f.asJSON, err)
	}
	prod := strings.EqualFold(os.Getenv("APP_ENV"), "production")
	if prod && !*force {
		return dbFail(stdout, stderr, "fresh", *f.asJSON, &ax.ToolError{Code: "refused", Message: "refusing to drop every table with APP_ENV=production", Hint: "pass --force to do it anyway"})
	}
	dsn := dbDSN(*f.dsn)
	db, err := openDBFor(ctx, dsn)
	if err != nil {
		return dbFail(stdout, stderr, "fresh", *f.asJSON, err)
	}
	done, err := db.migrate(migrationsDir).Fresh(ctx, nmigrate.FreshOptions{IsProduction: prod, Force: *force})
	db.Close()
	if err != nil {
		return dbFail(stdout, stderr, "fresh", *f.asJSON, err)
	}
	if code := printMigrations(stdout, "applied", done, "no migrations", *f.asJSON); code != 0 {
		return code
	}
	if *seed {
		return runSeeders(ctx, dsn, stdout, stderr, *f.asJSON)
	}
	return 0
}

func dbSeed(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl, f := newDBFlags("seed", stderr)
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		return dbUsageFail(stdout, stderr, *f.asJSON)
	}
	return runSeeders(ctx, dbDSN(*f.dsn), stdout, stderr, *f.asJSON)
}

const seedRunner = `// Code generated by fletch db seed; DO NOT EDIT.

package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/postgres"
	"github.com/fletchhq/fletch/nock/sqlite"

	"{{module}}/database/seeders"
)

func open(ctx context.Context, dsn string) (*nock.Database, func() error, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		db, err := postgres.Open(ctx, dsn)
		if err != nil {
			return nil, nil, err
		}
		return db.Database, db.Close, nil
	}
	db, err := sqlite.Open(dsn)
	if err != nil {
		return nil, nil, err
	}
	return db.Database, db.Close, nil
}

func main() {
	ctx := context.Background()
	db, closeDB, err := open(ctx, os.Getenv("FLETCH_SEED_DSN"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer closeDB()
	all := seeders.All()
	if err := migrate.New(db, os.DirFS("database/migrations")).Seed(ctx, all...); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("ran %d seeders\n", len(all))
}
`

// runSeeders compiles and runs the app's database/seeders package. Seeders
// are Go, so they run in a small generated program inside the app module.
func runSeeders(ctx context.Context, dsn string, stdout, stderr io.Writer, asJSON bool) int {
	if st, err := os.Stat(filepath.Join("database", "seeders")); err != nil || !st.IsDir() {
		return dbFail(stdout, stderr, "seed", asJSON, &ax.ToolError{Code: "no_seeders", Message: "no database/seeders package", Hint: "run fletch make seeder <name>"})
	}
	mod, err := modulePath()
	if err != nil {
		return dbFail(stdout, stderr, "seed", asJSON, err)
	}
	dir := filepath.Join(".fletch", "cache", "seed")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return dbFail(stdout, stderr, "seed", asJSON, err)
	}
	src := strings.ReplaceAll(seedRunner, "{{module}}", mod)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		return dbFail(stdout, stderr, "seed", asJSON, err)
	}
	if !isPostgresDSN(dsn) {
		dsn = sqliteTarget(dsn)
	}
	cmd := exec.CommandContext(ctx, "go", "run", "./"+filepath.ToSlash(dir))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "FLETCH_SEED_DSN="+dsn)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return dbFail(stdout, stderr, "seed", asJSON, err)
	}
	return 0
}

// renameFlags collects repeated --rename table.old:new values.
type renameFlags []diff.Rename

func (r *renameFlags) String() string { return fmt.Sprint([]diff.Rename(*r)) }

func (r *renameFlags) Set(v string) error {
	rn, err := diff.ParseRename(v)
	if err != nil {
		return err
	}
	*r = append(*r, rn)
	return nil
}

type generateReport struct {
	Dialect          diff.Dialect  `json:"dialect"`
	DryRun           bool          `json:"dry_run"`
	File             string        `json:"file,omitempty"`
	Changes          []diff.Change `json:"changes"`
	Warnings         []string      `json:"warnings,omitempty"`
	RenameCandidates []diff.Rename `json:"rename_candidates,omitempty"`
	Destructive      bool          `json:"destructive"`
	Up               string        `json:"up,omitempty"`
	Down             string        `json:"down,omitempty"`
}

func dbGenerate(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("db generate", stderr)
	dialect := fl.String("dialect", "", "sqlite or postgres (default: from $DATABASE_URL, else sqlite)")
	var renames renameFlags
	fl.Var(&renames, "rename", "a column rename, table.old:new; repeatable")
	nonInteractive := fl.Bool("non-interactive", false, "never ask about renames")
	dry := fl.Bool("dry-run", false, "print the migration without writing it")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "non-interactive", "dry-run", "json")); err != nil || fl.NArg() > 1 {
		return dbUsageFail(stdout, stderr, *asJSON)
	}
	d := diff.SQLite
	switch strings.ToLower(*dialect) {
	case "":
		if isPostgresDSN(os.Getenv("DATABASE_URL")) {
			d = diff.Postgres
		}
	case "sqlite":
	case "postgres", "postgresql":
		d = diff.Postgres
	default:
		dbFail(stdout, stderr, "generate", *asJSON, &ax.ToolError{Code: "bad_arguments", Message: fmt.Sprintf("unknown dialect %q", *dialect), Hint: "use sqlite or postgres"})
		return 2
	}
	next, err := diff.ParseProject(".")
	if err != nil {
		return dbFail(stdout, stderr, "generate", *asJSON, err)
	}
	prev, err := diff.LoadSnapshot(migrationsDir)
	if err != nil {
		return dbFail(stdout, stderr, "generate", *asJSON, err)
	}
	res, err := diff.Generate(prev, next, diff.Options{Dialect: d, Renames: renames})
	if err != nil {
		return dbFail(stdout, stderr, "generate", *asJSON, err)
	}
	if len(res.RenameCandidates) > 0 && !*nonInteractive && !*asJSON && stdinIsTerminal() {
		if extra := askRenames(res.RenameCandidates, os.Stdin, stderr); len(extra) > 0 {
			renames = append(renames, extra...)
			if res, err = diff.Generate(prev, next, diff.Options{Dialect: d, Renames: renames}); err != nil {
				return dbFail(stdout, stderr, "generate", *asJSON, err)
			}
		}
	}
	rep := generateReport{Dialect: d, DryRun: *dry, Changes: res.Changes, Warnings: res.Warnings, RenameCandidates: res.RenameCandidates, Destructive: res.Destructive()}
	if rep.Changes == nil {
		rep.Changes = []diff.Change{}
	}
	if !res.Empty() {
		if *dry {
			rep.Up, rep.Down = res.Up, res.Down
		} else {
			name := fl.Arg(0)
			if name == "" {
				name = autoMigrationName(res)
			}
			file, err := diff.WriteMigration(migrationsDir, name, time.Now(), res, next)
			if err != nil {
				return dbFail(stdout, stderr, "generate", *asJSON, err)
			}
			rep.File = filepath.ToSlash(file)
		}
	}
	if *asJSON {
		return writeValue(stdout, stderr, rep)
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, "warning:", w)
	}
	for _, c := range res.RenameCandidates {
		fmt.Fprintf(stderr, "warning: %s may be a rename; pass --rename %s to keep the data\n", c, c)
	}
	switch {
	case res.Empty():
		fmt.Fprintln(stdout, "no schema changes")
	case *dry:
		fmt.Fprintf(stdout, "-- dry run: %d changes\n%s", len(res.Changes), res.File())
	default:
		fmt.Fprintf(stdout, "wrote %s (%d changes)\n", rep.File, len(res.Changes))
	}
	return 0
}

func stdinIsTerminal() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func askRenames(cands []diff.Rename, in io.Reader, out io.Writer) []diff.Rename {
	sc := bufio.NewScanner(in)
	var picked []diff.Rename
	for _, c := range cands {
		fmt.Fprintf(out, "rename %s? [y/N] ", c)
		if !sc.Scan() {
			break
		}
		if a := strings.ToLower(strings.TrimSpace(sc.Text())); a == "y" || a == "yes" {
			picked = append(picked, c)
		}
	}
	return picked
}

func autoMigrationName(res *diff.Result) string {
	if len(res.Changes) == 1 {
		c := res.Changes[0]
		switch c.Kind {
		case diff.CreateTable:
			return "create_" + c.Table
		case diff.DropTable:
			return "drop_" + c.Table
		case diff.AddColumn:
			return "add_" + c.Column + "_to_" + c.Table
		}
	}
	return "schema_update"
}

// legacyDB reports whether `db migrate` should take the older path: an
// Atlas run, or the db/migrations layout with no database/migrations.
func legacyDB(args []string) bool {
	if _, err := os.Stat(migrationsDir); err == nil {
		return false
	}
	for _, a := range args {
		n := strings.TrimLeft(a, "-")
		if strings.HasPrefix(n, "atlas") || strings.HasPrefix(n, "dir") {
			return true
		}
	}
	st, err := os.Stat(legacyMigDir)
	return err == nil && st.IsDir()
}
