package river_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	quiverriver "github.com/fletchhq/fletch/quiver/river"
	"github.com/jackc/pgx/v5/pgxpool"
)

// unreachable is a DSN nothing listens on: any I/O would fail or hang.
const unreachable = "postgres://app:hunter2secret@127.0.0.1:1/jobs?sslmode=disable&connect_timeout=1"

type kJob struct{}

func (kJob) Kind() string { return "k" }

func TestOpenDoesNoIO(t *testing.T) {
	start := time.Now()
	q, err := quiverriver.Open(unreachable)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Open took %v", d)
	}
	q.HandleRaw("k", func(context.Context, quiver.Job) error { return nil })
	if err := quiver.Every(q, "tick", quiver.Interval(time.Minute), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := quiver.Backoff[kJob](q, func(int) time.Duration { return time.Minute }); err != nil {
		t.Fatal(err)
	}
	if err := q.Start(t.Context()); err == nil {
		t.Fatal("Start against an unreachable server succeeded")
	}
}

func TestNewDoesNoIO(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(unreachable)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q, err := quiverriver.New(pool, quiverriver.WithSchema("jobs"), quiverriver.WithQueueName("mail"))
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	if st := pool.Stat(); st.TotalConns() != 0 {
		t.Fatalf("constructor opened %d connections", st.TotalConns())
	}
	if err := pool.Ping(t.Context()); err == nil {
		t.Fatal("Close on a caller-owned pool should leave it open, and the test server should be unreachable")
	}
}

func TestDescribeRedactsSecrets(t *testing.T) {
	q, err := quiverriver.Open(unreachable, quiverriver.WithSchema("jobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	d := q.Describe()
	if d.Provider != "quiver.river" {
		t.Fatalf("provider = %q", d.Provider)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "hunter2") {
			t.Errorf("setting %q leaks the password: %q", k, v)
		}
	}
	if d.Settings["dsn"] != quiver.Redacted || d.Settings["password"] != quiver.Redacted {
		t.Errorf("dsn/password not redacted: %+v", d.Settings)
	}
	want := map[string]string{"host": "127.0.0.1", "database": "jobs", "user": "app", "schema": "jobs", "river_queue": quiverriver.DefaultQueue}
	for k, v := range want {
		if d.Settings[k] != v {
			t.Errorf("setting %q = %q, want %q", k, d.Settings[k], v)
		}
	}
}

func TestRiverEscapeHatch(t *testing.T) {
	q, err := quiverriver.Open(unreachable)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if c, ok := quiverriver.River(q); !ok || c == nil {
		t.Fatal("River(q) did not return the client")
	}
	var asQueue quiver.Queue = q
	if _, ok := quiverriver.River(asQueue); !ok {
		t.Fatal("River on a quiver.Queue value failed")
	}
	if c, ok := quiverriver.River(quiver.Memory()); ok || c != nil {
		t.Fatal("River on a non-River queue succeeded")
	}
}

func TestOptionValidation(t *testing.T) {
	cases := map[string]quiverriver.Option{
		"schema":    quiverriver.WithSchema("bad schema"),
		"table":     quiverriver.WithSchedulesTable("x;drop"),
		"queue":     quiverriver.WithQueueName("Has Spaces"),
		"emptyq":    quiverriver.WithQueueName(""),
		"longqueue": quiverriver.WithQueueName(strings.Repeat("q", 65)),
	}
	for name, opt := range cases {
		if _, err := quiverriver.Open(unreachable, opt); err == nil {
			t.Errorf("%s: invalid option accepted", name)
		}
	}
	if _, err := quiverriver.Open("::not a dsn::"); err == nil {
		t.Error("bad DSN accepted")
	} else if strings.Contains(err.Error(), "not a dsn") {
		t.Errorf("DSN echoed in error: %v", err)
	}
	if _, err := quiverriver.New(nil); err == nil {
		t.Error("nil pool accepted")
	}
	q, err := quiverriver.Open(unreachable, quiverriver.WithQueueName("mail_v2"), quiverriver.WithSchedulesTable("my_sched"), quiverriver.WithoutMigrations())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if s := q.Describe().Settings; s["river_queue"] != "mail_v2" || s["schedules_table"] != "my_sched" || s["migrations"] != "false" {
		t.Fatalf("%+v", s)
	}
}
