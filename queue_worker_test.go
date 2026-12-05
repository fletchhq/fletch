package fletch

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

type workerPing struct{}

func (workerPing) Kind() string { return "fletch.test.worker_ping" }

func TestDefaultQueueUsesTheAppClock(t *testing.T) {
	for name, opts := range map[string][]Option{
		"memory": nil,
		"sqlite": {WithDB(openMemoryDB(t).DB)},
	} {
		t.Run(name, func(t *testing.T) {
			var now atomic.Pointer[time.Time]
			start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			now.Store(&start)
			clock := func() time.Time { return *now.Load() }
			app := New(append(opts, WithClock(clock))...)
			q := app.Quiver()
			var runs atomic.Int32
			quiver.Handle(q, func(context.Context, *quiver.Job[workerPing]) error { runs.Add(1); return nil })
			ctx := context.Background()
			if _, err := quiver.Enqueue(ctx, q, workerPing{}, quiver.In(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := q.RunDue(ctx); err != nil || runs.Load() != 0 {
				t.Fatalf("delayed job ran early: runs=%d err=%v", runs.Load(), err)
			}
			later := start.Add(time.Hour)
			now.Store(&later)
			if _, err := q.RunDue(ctx); err != nil || runs.Load() != 1 {
				t.Fatalf("job delayed by the app clock did not run: runs=%d err=%v", runs.Load(), err)
			}
		})
	}
}

func openMemoryDB(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

func TestStartRunsQueuedJobs(t *testing.T) {
	app := New(WithQuiver(quiver.Memory(quiver.WithPollInterval(5 * time.Millisecond))))
	ran := make(chan struct{}, 1)
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[workerPing]) error { ran <- struct{}{}; return nil })
	if s := app.Inspect().Subsystems["quiver"].Settings; s["workers_enabled"] != "true" || hasKey(s, "workers_running") {
		t.Fatalf("before Start: %v", s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done, err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, app.Quiver(), workerPing{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not run the queued job")
	}
	if s := app.Inspect().Subsystems["quiver"].Settings; s["workers_running"] != "true" {
		t.Fatalf("while running: %v", s)
	}
	if _, err := app.Start(ctx); err == nil {
		t.Fatal("second Start accepted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("workers did not stop when ctx was canceled")
	}
	if s := app.Inspect().Subsystems["quiver"].Settings; hasKey(s, "workers_running") {
		t.Fatalf("after stop: %v", s)
	}
}

func TestWithoutQueueWorker(t *testing.T) {
	app := New(WithoutQueueWorker(), WithQuiver(quiver.Memory(quiver.WithPollInterval(5*time.Millisecond))))
	var runs atomic.Int32
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[workerPing]) error { runs.Add(1); return nil })
	ctx, cancel := context.WithCancel(context.Background())
	done, err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, app.Quiver(), workerPing{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if runs.Load() != 0 {
		t.Fatal("a job ran with WithoutQueueWorker")
	}
	if s := app.Inspect().Subsystems["quiver"].Settings; s["workers_enabled"] != "false" || hasKey(s, "workers_running") {
		t.Fatalf("inspect: %v", s)
	}
	cancel()
	<-done
}

func TestServeRunsHTTPAndWorkersAndStopsOnCancel(t *testing.T) {
	ran := make(chan struct{}, 1)
	q := quiver.Memory(quiver.WithPollInterval(5 * time.Millisecond))
	app := New(
		WithQuiver(q),
		WithRoutes(func(r *router.Router) {
			r.Handle(http.MethodGet, "/ping", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := quiver.Enqueue(r.Context(), q, workerPing{}); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				_, _ = io.WriteString(w, "pong")
			}))
		}),
	)
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[workerPing]) error { ran <- struct{}{}; return nil })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- app.serve(ctx, ln) }()
	res, err := http.Get("http://" + ln.Addr().String() + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the job enqueued by the request did not run")
	}
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not return after cancel")
	}
}

type staleRunningQueue struct{ quiver.Queue }

func (q staleRunningQueue) Describe() quiver.Description {
	return quiver.Description{
		Provider: "custom",
		Settings: map[string]string{"workers_running": "false"},
	}
}

func TestColdInspectStripsProviderWorkersRunning(t *testing.T) {
	app := New(WithQuiver(staleRunningQueue{Queue: quiver.Memory()}))
	s := app.Inspect().Subsystems["quiver"].Settings
	if s["workers_enabled"] != "true" || hasKey(s, "workers_running") {
		t.Fatalf("cold inspect leaked workers_running: %v", s)
	}
}
