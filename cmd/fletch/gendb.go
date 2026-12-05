package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/migrate"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/router/bindgen"
	"github.com/fletchhq/fletch/router/jsongen"
)

// packageDirs expands dir arguments ("x" or "x/...") to the directories
// that hold non-test Go files.
func packageDirs(args []string) ([]string, error) {
	var dirs []string
	add := func(d string) {
		if hasGoFiles(d) {
			dirs = append(dirs, d)
		}
	}
	for _, a := range args {
		root, rec := strings.CutSuffix(filepath.ToSlash(a), "/...")
		if !rec {
			add(a)
			continue
		}
		if root == "" {
			root = "."
		}
		root = filepath.FromSlash(root)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			if skipDir(root, p, d) {
				return filepath.SkipDir
			}
			add(p)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return dirs, nil
}

func hasGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			return true
		}
	}
	return false
}

// genBinders writes the _bind.go files of every package in dirs.
func genBinders(dirs []string) error {
	pkgs, err := packageDirs(dirs)
	if err != nil {
		return err
	}
	for _, d := range pkgs {
		if _, err := bindgen.Generate(d); err != nil {
			return fmt.Errorf("binders for %s: %w", d, err)
		}
	}
	return nil
}

// genJSONEncoders writes the AppendJSON methods of the types marked
// //fletch:json in every package in dirs.
func genJSONEncoders(dirs []string) error {
	pkgs, err := packageDirs(dirs)
	if err != nil {
		return err
	}
	for _, d := range pkgs {
		if _, err := jsongen.Generate(d); err != nil {
			return fmt.Errorf("JSON encoders for %s: %w", d, err)
		}
	}
	return nil
}

const bobConfig = "bobgen.yaml"

// genModels runs Bob when the app has a bobgen.yaml: bobgen-psql when it
// configures psql, else bobgen-sqlite.
func genModels(ctx context.Context, stdout, stderr io.Writer) error {
	cfg, err := os.ReadFile(bobConfig)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	o := migrate.Options{Dir: ".", Stdout: stdout, Stderr: stderr}
	for line := range strings.Lines(string(cfg)) {
		if strings.HasPrefix(line, "psql:") {
			return toolRunner.BobGenPostgres(ctx, bobConfig, o)
		}
	}
	return toolRunner.BobGenSQLite(ctx, bobConfig, o)
}

func dbLegacyDiff(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o := migrate.Options{Dir: ".", Stdout: stdout, Stderr: stderr}
	fl := newFlags("db diff", stderr)
	env := fl.String("env", "dev", "Atlas env in atlas.hcl")
	if err := fl.Parse(interspersed(args)); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, dbUsage)
		return 2
	}
	if err := toolRunner.AtlasDiff(ctx, fl.Arg(0), *env, o); err != nil {
		fmt.Fprintln(stderr, "fletch db diff:", err)
		return 1
	}
	return 0
}

func dbLegacyMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o := migrate.Options{Dir: ".", Stdout: stdout, Stderr: stderr}
	fl := newFlags("db migrate", stderr)
	dsn := fl.String("dsn", filepath.Join("data", "app.db"), "SQLite database file")
	dir := fl.String("dir", filepath.Join("db", "migrations"), "directory of *.sql migrations")
	atlas := fl.Bool("atlas", false, "apply with `atlas migrate apply` instead")
	env := fl.String("env", "dev", "Atlas env, with --atlas")
	if err := fl.Parse(args); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, dbUsage)
		return 2
	}
	if *atlas {
		if err := toolRunner.AtlasApply(ctx, *env, o); err != nil {
			fmt.Fprintln(stderr, "fletch db migrate:", err)
			return 1
		}
		return 0
	}
	applied, err := migrateSQLite(ctx, *dsn, *dir)
	if err != nil {
		fmt.Fprintln(stderr, "fletch db migrate:", err)
		return 1
	}
	if len(applied) == 0 {
		fmt.Fprintln(stdout, "up to date")
	}
	for _, v := range applied {
		fmt.Fprintln(stdout, "applied", v)
	}
	return 0
}

// migrateSQLite applies dir's migrations to a SQLite file with no external
// tool.
func migrateSQLite(ctx context.Context, dsn, dir string) ([]string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return nil, errors.New("the built-in migrator opens SQLite files; use --atlas for Postgres")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("no migrations directory %s", dir)
	}
	if !strings.HasPrefix(dsn, "file:") && !strings.Contains(dsn, ":memory:") {
		if err := os.MkdirAll(filepath.Dir(dsn), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sqlite.Open(dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return data.MigrateDir(ctx, db.DB, os.DirFS(dir))
}
