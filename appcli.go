package fletch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

// WithCommands adds commands to the app's command line (see RunCLI). A
// command named like a built-in one replaces it.
func WithCommands(cmds ...cli.Command) Option {
	return func(a *App) { a.commands = append(a.commands, cmds...) }
}

// Command adds commands to the app's command line, like WithCommands.
func (a *App) Command(cmds ...cli.Command) { a.commands = append(a.commands, cmds...) }

// Commands returns the app's command line: the built-in serve, migrate,
// work, jobs, and routes, then the app's own commands.
func (a *App) Commands() []cli.Command { return a.runner(nil, nil, nil).Commands() }

type appKey struct{}

// AppFrom returns the App running the command whose context is ctx, or nil.
// A command run by RunCLI also reaches the app's database with DB(ctx).
func AppFrom(ctx context.Context) *App {
	a, _ := ctx.Value(appKey{}).(*App)
	return a
}

// RunCLI runs the command that args name, with the process's standard
// streams. With no command, or a leading flag, it runs serve. It also
// answers help, --fletch-inspect (see HandleInspectFlag), and
// --fletch-commands --json, the command manifest the fletch CLI reads.
func (a *App) RunCLI(ctx context.Context, args []string) error {
	return a.runCLI(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}

// Main runs the process's command line with RunCLI, prints any error, and
// exits with the command's exit code: 2 for a bad command line, the code of
// a cli.ExitError, 1 for any other error. SIGINT and SIGTERM cancel ctx.
func (a *App) Main(ctx context.Context) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	code := a.mainCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func (a *App) mainCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if a.HandleInspectFlag(args, stdout) {
		return 0
	}
	return a.runner(stdin, stdout, stderr).Main(a.commandContext(ctx), args)
}

func (a *App) runCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if a.HandleInspectFlag(args, stdout) {
		return nil
	}
	return a.runner(stdin, stdout, stderr).Run(a.commandContext(ctx), args)
}

func (a *App) commandContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, appKey{}, a)
	if a.db != nil {
		ctx = data.WithDB(ctx, a.db)
	}
	return ctx
}

func programName() string {
	if len(os.Args) == 0 {
		return "app"
	}
	return strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
}

func (a *App) runner(stdin io.Reader, stdout, stderr io.Writer) *cli.Runner {
	r := &cli.Runner{Program: programName(), Default: "serve", Stdin: stdin, Stdout: stdout, Stderr: stderr}
	r.Add(a.serveCommand(), a.migrateCommand(), a.workCommand(), a.jobsCommand(), a.routesCommand())
	if a.usesNockMigrations() {
		r.Add(a.dbCommand())
	}
	r.Add(a.commands...)
	return r
}

func commandInspect(c cli.Command) ax.CommandInspect {
	s := cli.Spec(c)
	out := ax.CommandInspect{Name: s.Name, Summary: s.Summary, Usage: s.Usage, BuiltIn: s.BuiltIn, Hidden: s.Hidden, Flags: make([]ax.FlagInspect, len(s.Flags))}
	for i, f := range s.Flags {
		out.Flags[i] = ax.FlagInspect(f)
	}
	return out
}

func withSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

// listenAddr is FLETCH_ADDR (set by fletch dev), then :PORT, else :8080.
func listenAddr(getenv func(string) string) string {
	if v := getenv("FLETCH_ADDR"); v != "" {
		return v
	}
	if v := getenv("PORT"); v != "" {
		if _, err := strconv.Atoi(v); err == nil {
			return ":" + v
		}
		return v
	}
	return ":8080"
}

func (a *App) serveCommand() cli.Command {
	return cli.Command{
		Name: "serve", BuiltIn: true, Usage: "serve [--addr host:port] [--dev [--https]] [--dashboard-addr 127.0.0.1:port] [--no-dashboard]",
		Summary: "Serve HTTP and run the job queue's workers until SIGINT or SIGTERM",
		Flags: func(fs *flag.FlagSet) {
			fs.String("addr", "", "listen address (default $FLETCH_ADDR, then :$PORT, then :8080)")
			fs.Bool("dev", false, "dev mode: request log and the dev dashboard (also FLETCH_DEV=1)")
			fs.String("dashboard-addr", "", "loopback address of the dev dashboard (default $FLETCH_DASHBOARD_ADDR, then 127.0.0.1 on the app's port + 1000; the next free port when busy)")
			fs.Bool("no-dashboard", false, "do not serve the dev dashboard")
			fs.Bool("https", false, "with --dev, serve HTTPS at https://<app>.localhost:<port> with a certificate from the local CA in ~/.fletch (also FLETCH_HTTPS=1; trust the CA once with fletch tls trust)")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			ctx, stop := withSignals(ctx)
			defer stop()
			addr := c.String("addr")
			if addr == "" {
				addr = listenAddr(os.Getenv)
			}
			cfg := devServeConfig(os.Getenv)
			cfg.dev = cfg.dev || c.Bool("dev")
			cfg.noDash = cfg.noDash || c.Bool("no-dashboard")
			cfg.https = cfg.https || c.Bool("https")
			if v := c.String("dashboard-addr"); v != "" {
				cfg.dashAddr = v
			}
			cfg.out = c.Stdout
			cfg.grace, cfg.deregister = envDuration("FLETCH_SHUTDOWN_GRACE"), envDuration("FLETCH_DEREGISTER_DELAY")
			cfg.closeProviders = true
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			return a.serveWith(ctx, ln, cfg)
		},
	}
}

func (a *App) workCommand() cli.Command {
	return cli.Command{
		Name: "work", BuiltIn: true, Usage: "work [--queues critical,mail,default]",
		Summary: "Run the job queue's workers without serving HTTP until SIGINT or SIGTERM",
		Flags: func(fs *flag.FlagSet) {
			fs.String("queues", "", "comma-separated queues to work, each with its configured concurrency (default every queue)")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			var names []string
			for n := range strings.SplitSeq(c.String("queues"), ",") {
				if n = strings.TrimSpace(n); n != "" {
					names = append(names, n)
				}
			}
			if c.IsSet("queues") && len(names) == 0 {
				return &cli.ExitError{Code: 2, Err: errors.New("work: --queues needs at least one queue name")}
			}
			if d := a.queue.Describe(); d.Provider == "quiver.memory" {
				return errors.New("work: the job queue is in process (quiver.memory), so a separate worker would see no jobs; give the app a shared queue with fletch.WithDB or fletch.WithQuiver")
			}
			if len(names) > 0 {
				sel, ok := a.queue.(quiver.QueueSelector)
				if !ok {
					return fmt.Errorf("work: the job queue %s cannot be limited to queues", a.queue.Describe().Provider)
				}
				sel.WorkQueues(names...)
			}
			if !a.started.CompareAndSwap(false, true) {
				return errors.New("work: the app is already running")
			}
			ctx, stop := withSignals(ctx)
			defer stop()
			if err := a.runStartHooks(ctx); err != nil {
				return err
			}
			a.working.Store(true)
			defer a.working.Store(false)
			lanes := ""
			if len(names) > 0 {
				lanes = ", queues " + strings.Join(names, ",")
			}
			fmt.Fprintf(c.Stdout, "%s: job workers running (%s%s)\n", programName(), a.queue.Describe().Provider, lanes)
			if err := a.queue.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		},
	}
}

func (a *App) routesCommand() cli.Command {
	return cli.Command{
		Name: "routes", BuiltIn: true, Usage: "routes [--host <host>] [--json]",
		Summary: "List the registered routes",
		Flags: func(fs *flag.FlagSet) {
			fs.Bool("json", false, "print JSON")
			fs.String("host", "", "list only the routes a request for this host reaches")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			routes := a.Registry().Routes()
			if c.IsSet("host") {
				reach, err := a.router.RoutesFor(c.String("host"))
				if err != nil {
					return fmt.Errorf("routes: %w", err)
				}
				routes = slices.DeleteFunc(routes, func(r ax.RouteInfo) bool {
					return !slices.ContainsFunc(reach, func(x router.Route) bool {
						return x.Host == r.Host && x.Method == r.Method && x.Path == r.Pattern
					})
				})
			}
			if c.Bool("json") {
				enc := json.NewEncoder(c.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(routes)
			}
			st := cli.StyleFor(c.Stdout)
			hosted := slices.ContainsFunc(routes, func(r ax.RouteInfo) bool { return r.Host != "" })
			header := []string{"METHOD", "PATTERN", "NAME"}
			if hosted {
				header = []string{"METHOD", "HOST", "PATTERN", "NAME"}
			}
			rows := make([][]string, len(routes))
			for i, r := range routes {
				rows[i] = []string{st.Cyan(r.Method), r.Pattern, st.Dim(r.Name)}
				if hosted {
					rows[i] = []string{st.Cyan(r.Method), r.Host, r.Pattern, st.Dim(r.Name)}
				}
			}
			cli.Table(c.Stdout, st, "", header, rows)
			return nil
		},
	}
}

func (a *App) migrateCommand() cli.Command {
	return cli.Command{
		Name: "migrate", BuiltIn: true, Usage: "migrate [--dir database/migrations] [--dsn <dsn> [--driver sqlite]] [--status | --dry-run]",
		Summary: "Apply the database migrations that have not run yet",
		Flags: func(fs *flag.FlagSet) {
			fs.String("dir", "", "directory of *.sql migrations (default database/migrations, else db/migrations)")
			fs.String("dsn", "", "database to migrate instead of the app's own (fletch.WithDB)")
			fs.String("driver", "sqlite", "database/sql driver for --dsn; the app must link it")
			fs.Bool("status", false, "list applied and pending migrations without applying any")
			fs.Bool("dry-run", false, "list the migrations that would be applied without applying them")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			var src migrationSource
			if c.IsSet("dir") {
				dir := c.String("dir")
				if st, err := os.Stat(dir); err != nil || !st.IsDir() {
					return fmt.Errorf("migrate: no migrations directory %s", dir)
				}
				src = migrationSource{dir: dir, fsys: os.DirFS(dir), nock: isNockDir(dir)}
			} else {
				s, ok := a.migrationSource()
				if !ok {
					if a.usesNockMigrations() && !c.IsSet("dsn") {
						return a.runDB(ctx, c, "migrate")
					}
					if a.db == nil && c.String("dsn") == "" {
						return errors.New("migrate: the app has no database; configure fletch.WithDB or pass --dsn")
					}
					return fmt.Errorf("migrate: no migrations directory %s or %s", nockMigrationsDir, legacyMigrationsDir)
				}
				src = s
			}
			db := a.db
			if dsn := c.String("dsn"); dsn != "" {
				opened, err := sql.Open(c.String("driver"), dsn)
				if err != nil {
					return fmt.Errorf("migrate: open --dsn: %w (import the driver's package in the app)", err)
				}
				defer opened.Close()
				db = opened
			}
			if db == nil {
				return errors.New("migrate: the app has no database; configure fletch.WithDB or pass --dsn")
			}
			st := cli.StyleFor(c.Stdout)
			states, err := func() ([]migrationState, error) {
				if c.Bool("status") || c.Bool("dry-run") {
					return src.states(ctx, a, db, c.String("dsn") != "")
				}
				return nil, nil
			}()
			if err != nil {
				return err
			}
			if !c.Bool("status") && !c.Bool("dry-run") {
				applied, err := src.apply(ctx, a, db, c.String("dsn") != "")
				for _, v := range applied {
					fmt.Fprintln(c.Stdout, st.Green("applied"), v)
				}
				if err == nil && len(applied) == 0 {
					if src.nock {
						fmt.Fprintln(c.Stdout, st.Dim("nothing to do"))
					} else {
						fmt.Fprintln(c.Stdout, st.Dim("up to date"))
					}
				}
				return err
			}
			pending := 0
			for _, s := range states {
				if c.Bool("status") {
					state := st.Green(fmt.Sprintf("%-8s", s.state))
					if s.state == "pending" {
						state = st.Yellow(fmt.Sprintf("%-8s", s.state))
					}
					fmt.Fprintf(c.Stdout, "%s %s\n", state, s.version)
				} else if s.state == "pending" {
					fmt.Fprintln(c.Stdout, st.Yellow("would apply"), s.version)
				}
				if s.state == "pending" {
					pending++
				}
			}
			if c.Bool("dry-run") && pending == 0 {
				fmt.Fprintln(c.Stdout, st.Dim("up to date"))
			}
			return nil
		},
	}
}

const legacyMigrationsDir = "db/migrations"

// migrationSource is the migrations the migrate command and the dashboard
// act on: Nock's (database/migrations or WithMigrations, tracked in
// nock_migrations) or the legacy data migrator's (db/migrations).
type migrationSource struct {
	dir  string
	fsys fs.FS
	nock bool
}

// isNockDir reports whether the *.sql files of dir use Nock's
// -- +fletch directives.
func isNockDir(dir string) bool {
	if filepath.ToSlash(filepath.Clean(dir)) == nockMigrationsDir {
		return true
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil && strings.Contains(string(b), "-- +fletch") {
			return true
		}
	}
	return false
}

// migrationSource resolves the app's migrations: WithMigrations, then
// database/migrations, then the legacy db/migrations.
func (a *App) migrationSource() (migrationSource, bool) {
	if a.migrations != nil {
		return migrationSource{dir: nockMigrationsDir, fsys: a.migrations, nock: true}, true
	}
	for _, d := range []string{nockMigrationsDir, legacyMigrationsDir} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return migrationSource{dir: d, fsys: os.DirFS(d), nock: d == nockMigrationsDir || isNockDir(d)}, true
		}
	}
	return migrationSource{}, false
}

func (s migrationSource) migrator(a *App, db *sql.DB, external bool) (*migrate.Migrator, error) {
	if !external && a.db == db {
		return a.migrator(s.fsys)
	}
	dialect := nock.SQLite
	if isPostgres(db) {
		dialect = nock.Postgres
	}
	return migrate.New(nock.Wrap(db, dialect), s.fsys), nil
}

func (s migrationSource) states(ctx context.Context, a *App, db *sql.DB, external bool) ([]migrationState, error) {
	if !s.nock {
		return migrationStates(ctx, db, s.fsys)
	}
	m, err := s.migrator(a, db, external)
	if err != nil {
		return nil, err
	}
	rows, err := m.Status(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]migrationState, len(rows))
	for i, r := range rows {
		out[i] = migrationState{r.Version + "_" + r.Name, r.Status}
	}
	return out, nil
}

func (s migrationSource) apply(ctx context.Context, a *App, db *sql.DB, external bool) ([]string, error) {
	if !s.nock {
		return data.MigrateDir(ctx, db, s.fsys)
	}
	m, err := s.migrator(a, db, external)
	if err != nil {
		return nil, err
	}
	migs, err := m.Up(ctx)
	out := make([]string, len(migs))
	for i, mg := range migs {
		out[i] = mg.Version + "_" + mg.Name
	}
	return out, err
}

type migrationState struct{ version, state string }

// migrationStates lists each migration of fsys as applied or pending. It
// reads the migrations table inside a transaction that it rolls back, so it
// leaves a database it has never migrated untouched.
func migrationStates(ctx context.Context, db *sql.DB, fsys fs.FS) ([]migrationState, error) {
	migs, err := data.DialectMigrations(fsys, data.DialectOf(db))
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+data.MigrationsTable+` (
		version TEXT PRIMARY KEY,
		applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT version FROM `+data.MigrationsTable)
	if err != nil {
		return nil, err
	}
	applied := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, err
		}
		applied[v] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]migrationState, len(migs))
	for i, m := range migs {
		out[i] = migrationState{m.Version, "pending"}
		if applied[m.Version] {
			out[i].state = "applied"
		}
	}
	return out, nil
}
