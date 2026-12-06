package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const scaffoldAutoMigrateTest = `package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"example.com/demo/config"
)

func notesTableExists(t *testing.T, cfg config.Config) bool {
	t.Helper()
	db, err := config.OpenDB(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.StdDB().QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'notes'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func TestAutoMigrateRunsOnStartNotOnOtherCommands(t *testing.T) {
	dir := t.TempDir()
	mdir := filepath.Join(dir, "migrations")
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatal(err)
	}
	sql := "-- +fletch up\nCREATE TABLE notes (id INTEGER PRIMARY KEY);\n-- +fletch down\nDROP TABLE notes;\n"
	if err := os.WriteFile(filepath.Join(mdir, "20260101000000_create_notes.sql"), []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Env: "test"}
	cfg.Database = config.DatabaseConfig{URL: filepath.Join(dir, "app.db"), AutoMigrate: true, MigrationsDir: mdir}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, args := range [][]string{{"migrate", "--dir", mdir, "--status"}, {"migrate", "--dir", mdir, "--dry-run"}, {"routes"}, {"help"}} {
		if err := app.RunCLI(ctx, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if notesTableExists(t, cfg) {
			t.Fatalf("%v applied the pending migration", args)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done, err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if !notesTableExists(t, cfg) {
		t.Fatal("Start did not apply the pending migration")
	}
}
`

func TestScaffoldAutoMigrateOnlyOnStart(t *testing.T) {
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), "demo")
	if out, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--module", "example.com/demo", "--fletch-path", root); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if err := os.WriteFile(filepath.Join(dir, "bootstrap", "automigrate_test.go"), []byte(scaffoldAutoMigrateTest), 0o644); err != nil {
		t.Fatal(err)
	}
	out := goIn(t, dir, "test", "-count=1", "-run", "TestAutoMigrateRunsOnStartNotOnOtherCommands", "-v", "./bootstrap")
	if !strings.Contains(out, "--- PASS: TestAutoMigrateRunsOnStartNotOnOtherCommands") {
		t.Fatalf("auto-migrate test did not pass:\n%s", out)
	}
}
