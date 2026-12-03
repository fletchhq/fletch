package fletch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/quiver"
)

type clockE2EJob struct{}

func (clockE2EJob) Kind() string { return "fletch.test.clock_e2e" }

func TestWithClockEndToEndSessionAndQueue(t *testing.T) {
	var now atomic.Pointer[time.Time]
	start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	now.Store(&start)
	app := New(WithClock(func() time.Time { return *now.Load() }))

	c, err := app.SessionCookie([]byte("0123456789abcdef0123456789abcdef"), auth.WithTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if err := c.Login(w, r, "u1", nil); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	mux.HandleFunc("GET /me", func(w http.ResponseWriter, r *http.Request) {
		if _, err := c.Authenticate(r); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/login", nil))
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login set no cookie")
	}
	me := func() int {
		r := httptest.NewRequest("GET", "/me", nil)
		r.AddCookie(cookies[0])
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	if got := me(); got != http.StatusNoContent {
		t.Fatalf("authenticated request under a clock far behind the wall clock: %d", got)
	}
	us := app.Sessions().(auth.UserSessionStore)
	if list, err := us.ListByUser(context.Background(), "u1"); err != nil || len(list) != 1 {
		t.Fatalf("sessions: %v %v", list, err)
	}

	q := app.Quiver()
	var runs atomic.Int32
	quiver.Handle(q, func(context.Context, *quiver.Job[clockE2EJob]) error { runs.Add(1); return nil })
	ctx := context.Background()
	if _, err := quiver.Enqueue(ctx, q, clockE2EJob{}, quiver.In(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunDue(ctx); err != nil || runs.Load() != 0 {
		t.Fatalf("job ran early: %d %v", runs.Load(), err)
	}
	if got := me(); got != http.StatusNoContent {
		t.Fatalf("session lost before expiry: %d", got)
	}

	later := start.Add(30 * time.Minute)
	now.Store(&later)
	if _, err := q.RunDue(ctx); err != nil || runs.Load() != 1 {
		t.Fatalf("job did not run on the app clock: %d %v", runs.Load(), err)
	}
	if got := me(); got != http.StatusNoContent {
		t.Fatalf("session lost before expiry: %d", got)
	}

	later = start.Add(2 * time.Hour)
	now.Store(&later)
	if got := me(); got == http.StatusNoContent {
		t.Fatal("session outlived its ttl on the app clock")
	}
}
