package fletch

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/nock/migrate"
)

// nockMigrationsDir is where the app's db command reads migrations without
// WithMigrations.
var nockMigrationsDir = filepath.Join("database", "migrations")

// usesNockMigrations reports whether the app migrates with Nock: it was
// given WithNock or WithMigrations.
func (a *App) usesNockMigrations() bool { return a.nock != nil || a.migrations != nil }

func (a *App) migrationsFS() (fs.FS, error) {
	if a.migrations != nil {
		return a.migrations, nil
	}
	if st, err := os.Stat(nockMigrationsDir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("no migrations: give the app fletch.WithMigrations or create %s", nockMigrationsDir)
	}
	return os.DirFS(nockMigrationsDir), nil
}

func (a *App) dbCommand() cli.Command {
	return cli.Command{
		Name: "db", BuiltIn: true, Usage: "db migrate|rollback [--steps n]|status|fresh [--force]|seed",
		Summary: "Run the app's Nock migrations and seeders",
		Flags: func(fs *flag.FlagSet) {
			fs.Int("steps", 1, "rollback: how many migrations to undo")
			fs.Bool("force", false, "fresh: drop every table outside dev mode")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			if c.NArg() != 1 {
				return &cli.ExitError{Code: 2, Err: errors.New("db: name one of migrate, rollback, status, fresh, seed")}
			}
			return a.runDB(ctx, c, c.Arg(0))
		},
	}
}

func (a *App) runDB(ctx context.Context, c *cli.Context, action string) error {
	fsys, err := a.migrationsFS()
	if err != nil {
		return fmt.Errorf("db %s: %w", action, err)
	}
	m, err := a.migrator(fsys)
	if err != nil {
		return fmt.Errorf("db %s: %w", action, err)
	}
	st := cli.StyleFor(c.Stdout)
	report := func(verb string, migs []migrate.Migration, err error) error {
		for _, mg := range migs {
			fmt.Fprintln(c.Stdout, st.Green(verb), mg.Version+"_"+mg.Name)
		}
		if err == nil && len(migs) == 0 {
			fmt.Fprintln(c.Stdout, st.Dim("nothing to do"))
		}
		return err
	}
	switch action {
	case "migrate":
		migs, err := m.Up(ctx)
		return report("applied", migs, err)
	case "rollback":
		steps := 1
		if c.IsSet("steps") {
			steps = c.Int("steps")
		}
		migs, err := m.Down(ctx, steps)
		return report("rolled back", migs, err)
	case "status":
		rows, err := m.Status(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			state := r.Status
			if r.Drift {
				state += " (changed since applied)"
			}
			fmt.Fprintf(c.Stdout, "%-8s %s_%s\n", state, r.Version, r.Name)
		}
		return nil
	case "fresh":
		dev := os.Getenv("FLETCH_DEV") == "1"
		migs, err := m.Fresh(ctx, migrate.FreshOptions{IsProduction: !dev, Force: c.IsSet("force") && c.Bool("force")})
		if errors.Is(err, migrate.ErrProduction) {
			return errors.New("db fresh: drops every table; outside dev mode (FLETCH_DEV=1) pass --force")
		}
		return report("applied", migs, err)
	case "seed":
		if len(a.seeders) == 0 {
			return errors.New("db seed: the app has no seeders; give it fletch.WithSeeders")
		}
		if err := m.Seed(ctx, a.seeders...); err != nil {
			return err
		}
		fmt.Fprintln(c.Stdout, st.Green("seeded"), len(a.seeders))
		return nil
	}
	return &cli.ExitError{Code: 2, Err: fmt.Errorf("db: unknown action %q; use migrate, rollback, status, fresh, or seed", action)}
}
