package fletch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/sqlite"
	"github.com/fletchhq/fletch/router"
)

func cliApp(opts ...Option) *App {
	return New(append([]Option{WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hello", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("hello"))
		}), router.WithName("hello"))
	})}, opts...)...)
}

func runApp(t *testing.T, a *App, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err = a.runCLI(context.Background(), args, strings.NewReader(""), &out, &errOut)
	return out.String(), errOut.String(), err
}

func TestRunCLIDefaultsToServe(t *testing.T) {
	for _, args := range [][]string{nil, {"serve"}, {"--addr", "127.0.0.1:0"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("FLETCH_ADDR", "127.0.0.1:0")
			a := cliApp()
			pr, pw := io.Pipe()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- a.runCLI(ctx, args, strings.NewReader(""), pw, io.Discard); pw.Close() }()
			appURL := bannerURL(t, bufio.NewReader(pr), "App:")
			go func() { _, _ = io.Copy(io.Discard, pr) }()
			resp, err := http.Get(appURL + "/hello")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != "hello" {
				t.Fatalf("GET /hello = %q", body)
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("serve returned %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("serve did not stop when its context ended")
			}
		})
	}
}

// bannerURL reads banner lines until the one labelled label and returns
// its URL.
func bannerURL(t *testing.T, r *bufio.Reader, label string) string {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("no %s line in the banner: %v", label, err)
		}
		if _, rest, ok := strings.Cut(line, label); ok {
			return strings.TrimSpace(rest)
		}
	}
}

func TestListenAddr(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"FLETCH_ADDR": "127.0.0.1:3001", "PORT": "9"}, "127.0.0.1:3001"},
		{map[string]string{"PORT": "4000"}, ":4000"},
		{map[string]string{"PORT": "0.0.0.0:5000"}, "0.0.0.0:5000"},
		{nil, ":8080"},
	} {
		if got := listenAddr(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%v: %q, want %q", c.env, got, c.want)
		}
	}
}

func seedCommand(got *[]string) cli.Command {
	return cli.Command{
		Name: "seed-demo", Summary: "Seed demo rows", Usage: "seed-demo [--reset]",
		Flags: func(fs *flag.FlagSet) { fs.Bool("reset", false, "drop rows first") },
		Run: func(ctx context.Context, c *cli.Context) error {
			a := AppFrom(ctx)
			if a == nil {
				return cli.Exit(9)
			}
			*got = append(*got, c.Name, strings.Join(c.Args, ","), func() string {
				if c.Bool("reset") {
					return "reset"
				}
				return ""
			}())
			if DB(ctx) != a.DB() {
				return cli.Exit(8)
			}
			if c.Arg(0) == "fail" {
				return cli.Exit(4)
			}
			return nil
		},
	}
}

func TestAppCommandsRunWithTheAppInContext(t *testing.T) {
	var got []string
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db), WithCommands(seedCommand(&got)))
	a.Command(cli.Command{Name: "hello", Summary: "Say hello", Run: func(ctx context.Context, c *cli.Context) error {
		_, err := io.WriteString(c.Stdout, "hi\n")
		return err
	}})
	if _, _, err := runApp(t, a, "seed-demo", "a", "--reset", "b"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "seed-demo|a,b|reset" {
		t.Fatalf("got %q", got)
	}
	if out, _, err := runApp(t, a, "hello"); err != nil || out != "hi\n" {
		t.Fatalf("hello: %q %v", out, err)
	}
	if _, _, err := runApp(t, a, "seed-demo", "fail"); cli.ExitCode(err) != 4 {
		t.Fatalf("exit code passthrough: %v", err)
	}
	out, _, err := runApp(t, a, "help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"serve (default)", "migrate", "work", "jobs", "routes", "seed-demo", "Seed demo rows", "hello"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
	if _, errOut, err := runApp(t, a, "nope"); cli.ExitCode(err) != 2 || !strings.Contains(errOut, `unknown command "nope"`) {
		t.Fatalf("unknown command: %v %q", err, errOut)
	}
}

func TestCommandManifestAndInspect(t *testing.T) {
	var got []string
	a := cliApp(WithCommands(seedCommand(&got)))
	out, _, err := runApp(t, a, "--fletch-commands", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var m cli.Manifest
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if m.Default != "serve" {
		t.Fatalf("default = %q", m.Default)
	}
	byName := map[string]cli.CommandSpec{}
	for _, c := range m.Commands {
		byName[c.Name] = c
	}
	for _, name := range []string{"serve", "migrate", "work", "jobs", "routes"} {
		if !byName[name].BuiltIn {
			t.Errorf("%s is missing or not built in: %+v", name, byName[name])
		}
	}
	seed := byName["seed-demo"]
	if seed.BuiltIn || seed.Summary != "Seed demo rows" || len(seed.Flags) != 1 || seed.Flags[0].Type != "bool" {
		t.Fatalf("seed-demo = %+v", seed)
	}

	out, _, err = runApp(t, a, "--fletch-inspect", "commands")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []ax.CommandInspect
	if err := json.Unmarshal([]byte(out), &cmds); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(cmds) != 6 || cmds[0].Name != "jobs" || !cmds[0].BuiltIn || cmds[5].Name != "seed-demo" || cmds[5].BuiltIn {
		t.Fatalf("inspect commands = %+v", cmds)
	}
	if rep := a.Inspect(); len(rep.Commands) != 6 {
		t.Fatalf("report commands = %+v", rep.Commands)
	}
	var routes []ax.RouteInfo
	if out, _, err = runApp(t, a, "--fletch-inspect", "routes"); err != nil || json.Unmarshal([]byte(out), &routes) != nil || len(routes) == 0 {
		t.Fatalf("--fletch-inspect routes still works: %v %s", err, out)
	}
}

func TestRoutesCommand(t *testing.T) {
	a := cliApp()
	out, _, err := runApp(t, a, "routes")
	if err != nil || !strings.Contains(out, "METHOD") || !strings.Contains(out, "/hello") {
		t.Fatalf("routes: %v\n%s", err, out)
	}
	out, _, err = runApp(t, a, "routes", "--json")
	var routes []ax.RouteInfo
	if err != nil || json.Unmarshal([]byte(out), &routes) != nil {
		t.Fatalf("routes --json: %v\n%s", err, out)
	}
	found := false
	for _, r := range routes {
		found = found || (r.Pattern == "/hello" && r.Name == "hello")
	}
	if !found {
		t.Fatalf("routes --json lacks /hello: %+v", routes)
	}
}

func TestMigrateCommand(t *testing.T) {
	dir := t.TempDir()
	for name, sql := range map[string]string{
		"0001_init.sql":  "CREATE TABLE notes (id INTEGER PRIMARY KEY);",
		"0002_title.sql": "ALTER TABLE notes ADD COLUMN title TEXT;",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db))
	out, _, err := runApp(t, a, "migrate", "--dir", dir, "--status")
	if err != nil || out != "pending  0001_init\npending  0002_title\n" {
		t.Fatalf("status before: %v %q", err, out)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'fletch_schema_migrations'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("--status created the migrations table: n=%d err=%v", n, err)
	}
	out, _, err = runApp(t, a, "migrate", "--dir", dir, "--dry-run")
	if err != nil || out != "would apply 0001_init\nwould apply 0002_title\n" {
		t.Fatalf("dry run: %v %q", err, out)
	}
	if out, _, err = runApp(t, a, "migrate", "--dir", dir); err != nil || out != "applied 0001_init\napplied 0002_title\n" {
		t.Fatalf("migrate: %v %q", err, out)
	}
	if _, err := db.Exec(`INSERT INTO notes (title) VALUES ('x')`); err != nil {
		t.Fatalf("migrations did not apply: %v", err)
	}
	out, _, err = runApp(t, a, "migrate", "--dir", dir, "--status")
	if err != nil || out != "applied  0001_init\napplied  0002_title\n" {
		t.Fatalf("status after: %v %q", err, out)
	}
	if out, _, err = runApp(t, a, "migrate", "--dir", dir, "--dry-run"); err != nil || out != "up to date\n" {
		t.Fatalf("dry run after: %v %q", err, out)
	}
	if out, _, err = runApp(t, a, "migrate", "--dir", dir); err != nil || out != "up to date\n" {
		t.Fatalf("migrate again: %v %q", err, out)
	}

	if _, _, err := runApp(t, cliApp(), "migrate", "--dir", dir); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("no db: %v", err)
	}
	if _, _, err := runApp(t, cliApp(), "migrate", "--dir", dir, "--dsn", "x.db", "--driver", "nodriver"); err == nil || !strings.Contains(err.Error(), "nodriver") {
		t.Fatalf("unknown driver: %v", err)
	}
	if _, _, err := runApp(t, a, "migrate", "--dir", filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "no migrations directory") {
		t.Fatalf("missing dir: %v", err)
	}
	fileDSN := filepath.Join(t.TempDir(), "other.db")
	if out, _, err = runApp(t, cliApp(), "migrate", "--dir", dir, "--dsn", fileDSN); err != nil || !strings.Contains(out, "applied 0002_title") {
		t.Fatalf("--dsn: %v %q", err, out)
	}
}

type cliPing struct{}

func (cliPing) Kind() string { return "fletch.test.cli_ping" }

func TestWorkCommand(t *testing.T) {
	if _, _, err := runApp(t, cliApp(), "work"); err == nil || !strings.Contains(err.Error(), "quiver.memory") {
		t.Fatalf("work on an in-process queue: %v", err)
	}
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db), WithoutQueueWorker(), WithQuiver(sqlite.New(db, quiver.WithPollInterval(5*time.Millisecond))))
	ran := make(chan struct{}, 1)
	quiver.Handle(a.Quiver(), func(context.Context, *quiver.Job[cliPing]) error { ran <- struct{}{}; return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := quiver.Enqueue(ctx, a.Quiver(), cliPing{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.runCLI(ctx, []string{"work"}, strings.NewReader(""), io.Discard, io.Discard) }()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("work did not run the queued job (even though WithoutQueueWorker only applies to serve)")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("work did not stop when its context ended")
	}
}

type cliLaneJob struct{}

func (cliLaneJob) Kind() string { return "fletch.test.cli_lane" }

func TestWorkQueuesFlag(t *testing.T) {
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db), WithoutQueueWorker(), WithQuiver(sqlite.New(db, quiver.WithPollInterval(5*time.Millisecond))))
	var mu sync.Mutex
	ran := map[string]int{}
	quiver.Handle(a.Quiver(), func(_ context.Context, j *quiver.Job[cliLaneJob]) error {
		mu.Lock()
		ran[j.Queue]++
		mu.Unlock()
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	for _, q := range []string{"critical", "bulk"} {
		if _, err := quiver.Enqueue(ctx, a.Quiver(), cliLaneJob{}, quiver.OnQueue(q)); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := a.runCLI(ctx, []string{"work", "--queues=critical"}, strings.NewReader(""), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if ran["critical"] != 1 || ran["bulk"] != 0 || !strings.Contains(out.String(), "queues critical") {
		t.Fatalf("ran = %v, out = %q; want only the critical queue", ran, out.String())
	}
	if _, _, err := runApp(t, a, "work", "--queues", " , "); cli.ExitCode(err) != 2 {
		t.Fatalf("empty --queues: %v", err)
	}
	if out, _, err := runApp(t, a, "help"); err != nil || !strings.Contains(out, "work") {
		t.Fatalf("help: %v %s", err, out)
	}
}

func TestJobsCommand(t *testing.T) {
	if _, _, err := runApp(t, cliApp(), "jobs", "stats"); err == nil || !strings.Contains(err.Error(), "quiver.memory") {
		t.Fatalf("jobs on an in-process queue: %v", err)
	}
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db), WithoutQueueWorker(), WithQuiver(sqlite.New(db)))
	ctx := context.Background()
	id1, err := quiver.Enqueue(ctx, a.Quiver(), cliLaneJob{}, quiver.OnQueue("mail"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, a.Quiver(), cliLaneJob{}, quiver.OnQueue("bulk")); err != nil {
		t.Fatal(err)
	}

	out, _, err := runApp(t, a, "jobs", "list", "--queue", "mail", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var jobs []quiver.RawJob
	if err := json.Unmarshal([]byte(out), &jobs); err != nil || len(jobs) != 1 || jobs[0].ID != id1 || jobs[0].State != quiver.JobPending {
		t.Fatalf("jobs list --queue mail: %v %s", err, out)
	}
	if out, _, err = runApp(t, a, "jobs", "list", "--state", "pending"); err != nil || !strings.Contains(out, id1) || !strings.Contains(out, "fletch.test.cli_lane") {
		t.Fatalf("jobs list table: %v %s", err, out)
	}
	if _, _, err := runApp(t, a, "jobs", "list", "--state", "nope"); cli.ExitCode(err) != 2 {
		t.Fatalf("bad --state: %v", err)
	}

	if _, _, err := runApp(t, a, "jobs", "pause", "mail"); err != nil {
		t.Fatal(err)
	}
	out, _, err = runApp(t, a, "jobs", "stats", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var stats []quiver.QueueStats
	if err := json.Unmarshal([]byte(out), &stats); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	paused := map[string]bool{}
	for _, s := range stats {
		paused[s.Name] = s.Paused
	}
	if !paused["mail"] || paused["bulk"] {
		t.Fatalf("stats after pause = %+v", stats)
	}
	if _, _, err := runApp(t, a, "jobs", "resume", "mail"); err != nil {
		t.Fatal(err)
	}
	if out, _, err = runApp(t, a, "jobs", "stats"); err != nil || !strings.Contains(out, "QUEUE") || !strings.Contains(out, "mail") {
		t.Fatalf("stats table: %v %s", err, out)
	}

	if _, _, err := runApp(t, a, "jobs", "cancel", id1); err != nil {
		t.Fatal(err)
	}
	out, _, _ = runApp(t, a, "jobs", "list", "--state", "cancelled", "--json")
	if !strings.Contains(out, id1) {
		t.Fatalf("job not cancelled: %s", out)
	}
	if _, _, err := runApp(t, a, "jobs", "retry", id1); err != nil {
		t.Fatal(err)
	}
	out, _, _ = runApp(t, a, "jobs", "list", "--state", "pending", "--json")
	if !strings.Contains(out, id1) {
		t.Fatalf("job not retried: %s", out)
	}
	if _, _, err := runApp(t, a, "jobs", "retry", "missing"); cli.ExitCode(err) != 1 {
		t.Fatalf("retry of an unknown job: %v", err)
	}
	for _, args := range [][]string{{"jobs"}, {"jobs", "bogus"}, {"jobs", "retry"}, {"jobs", "pause"}, {"jobs", "list", "extra"}} {
		if _, _, err := runApp(t, a, args...); cli.ExitCode(err) != 2 {
			t.Errorf("%v: exit %d, want 2 (%v)", args, cli.ExitCode(err), err)
		}
	}
}

func writeNockMigrations(t *testing.T) {
	t.Helper()
	dir := filepath.Join("database", "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"20260101000000_create_notes.sql": "-- +fletch up\nCREATE TABLE notes (id INTEGER PRIMARY KEY);\n-- +fletch down\nDROP TABLE notes;\n",
		"20260102000000_add_title.sql":    "-- +fletch up\nALTER TABLE notes ADD COLUMN title TEXT;\n-- +fletch down\nSELECT 1;\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateCommandScaffoldedNockMigrations(t *testing.T) {
	t.Chdir(t.TempDir())
	writeNockMigrations(t)
	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db))
	out, _, err := runApp(t, a, "migrate", "--status")
	if err != nil || out != "pending  20260101000000_create_notes\npending  20260102000000_add_title\n" {
		t.Fatalf("status before: %v %q", err, out)
	}
	out, _, err = runApp(t, a, "migrate", "--dry-run")
	if err != nil || !strings.Contains(out, "would apply 20260101000000_create_notes") {
		t.Fatalf("dry run: %v %q", err, out)
	}
	if out, _, err = runApp(t, a, "migrate"); err != nil || !strings.Contains(out, "applied 20260102000000_add_title") {
		t.Fatalf("migrate: %v %q", err, out)
	}
	if _, err := db.Exec(`INSERT INTO notes (title) VALUES ('x')`); err != nil {
		t.Fatalf("migrations did not apply: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM fletch_migrations`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("fletch_migrations rows = %d, %v", n, err)
	}
	if out, _, err = runApp(t, a, "migrate", "--status"); err != nil || out != "applied  20260101000000_create_notes\napplied  20260102000000_add_title\n" {
		t.Fatalf("status after: %v %q", err, out)
	}
	if out, _, err = runApp(t, a, "migrate"); err != nil || out != "nothing to do\n" {
		t.Fatalf("migrate again: %v %q", err, out)
	}
}
