package testkit_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/testkit"
)

var messages = pubsub.NewTopic[string]("messages")

func newBoardKit(t *testing.T, opts ...live.Option) *testkit.TK {
	t.Helper()
	var tk *testkit.TK
	tk = testkit.New(t, testkit.WithRoutes(func(r *router.Router) {
		fletch.MountLive(r, "board", "/board", func() live.Component {
			return &board{topic: pubsub.Bind(tk.PubSub, messages)}
		}, opts...)
	}))
	return tk
}

func TestLiveDriverEventsAndDiffs(t *testing.T) {
	tk := newBoardKit(t)
	s := tk.Live("/board")

	s.Expect().Text("Count: 0")
	s.Expect().Text("Write ADR Ship runtime Bench router")
	if !strings.Contains(s.DeadRender(), "Write ADR") || s.Seq() != 1 {
		t.Fatalf("dead render %q, seq %d", s.DeadRender(), s.Seq())
	}

	// A handler ref, an id selector, and a class selector reach the same action.
	s.Click("h0")
	s.Expect().Text("Count: 1")
	s.Click("button#inc")
	s.Expect().Text("Count: 2")
	s.Click("button.btn.primary[id=inc]")
	s.Expect().Text("Count: 3")
	s.Click("text=Plus")
	s.Expect().Text("Count: 4")

	// Toggling a row sends only that row's class.
	s.Click("text=Ship runtime")
	s.Expect().HTML(`class="done"`)
	s.LastDiff().BytesAtMost(128)
	if s.LastDiff().Len() == 0 || !strings.Contains(string(s.LastDiff().Bytes()), `"t":"diff"`) {
		t.Errorf("LastDiff = %s", s.LastDiff().Bytes())
	}

	// A form submit adds a list row; moved rows are not resent.
	s.Fill("title", "From Fill")
	s.Submit("form#new", nil)
	s.Expect().Text("From Fill")
	s.Submit("#new", map[string]string{"title": "Explicit"})
	s.Expect().Text("Explicit")
	s.Click("text=Drop first")
	s.Expect().NoText("Write ADR")
	s.Expect().Text("Ship runtime Bench router From Fill Explicit")
	s.LastDiff().BytesAtMost(160)

	// An action error comes back in the same frame as the diff.
	s.Submit("form", map[string]string{"title": ""})
	if e := s.LastError(); e == nil || e.Code != "W6010" || e.Field != "title" {
		t.Errorf("LastError = %v", e)
	}
	s.Expect().Error("W6010")

	// Signals come from the server.
	if s.Signal("0") != false {
		t.Errorf("signal 0 = %v", s.Signal("0"))
	}
	s.Click("text=Open sesame")
	s.Expect().Signal("0", true)
	if got := s.Signals(); got["0"] != true || len(got) != 1 {
		t.Errorf("signals = %v", got)
	}
}

func TestLivePushedFramesAndReconnect(t *testing.T) {
	tk := newBoardKit(t, live.WithGrace(time.Minute), live.WithReplay(8))
	s := tk.Live("/board")

	_ = pubsub.Publish(context.Background(), tk.PubSub, messages, "hello")
	s.Expect().Text("hello")

	// Frames pushed while the socket is down wait in the replay ring.
	s.Click("h0")
	s.Disconnect()
	_ = pubsub.Publish(context.Background(), tk.PubSub, messages, "while away")
	time.Sleep(50 * time.Millisecond)
	before := s.Seq()
	s.Rejoin()
	if s.Recovery() != "replay" || s.Seq() <= before {
		t.Errorf("recovery = %q, seq %d -> %d", s.Recovery(), before, s.Seq())
	}
	s.Expect().Text("while away")
	s.Expect().Text("Count: 1")

	// A reconnect with nothing missed replays nothing and keeps the page.
	s.Reconnect()
	if s.Recovery() != "replay" {
		t.Errorf("recovery = %q", s.Recovery())
	}
	s.Expect().Text("Count: 1")
	s.Click("h0")
	s.Expect().Text("Count: 2")

	// A last sequence the ring no longer holds gets a full render of the
	// same session: state is kept and Mount does not run again.
	s.ReconnectFrom(0)
	if s.Recovery() != "rerender" {
		t.Errorf("recovery = %q", s.Recovery())
	}
	s.Expect().Text("Count: 2")
	s.Expect().Text("while away")
}

func TestLiveRemountAfterGrace(t *testing.T) {
	tk := newBoardKit(t, live.WithGrace(20*time.Millisecond))
	s := tk.Live("/board")
	s.Click("h0")
	s.Expect().Text("Count: 1")
	s.Disconnect()
	time.Sleep(150 * time.Millisecond)
	s.Rejoin()
	if s.Recovery() != "remount" {
		t.Fatalf("recovery = %q", s.Recovery())
	}
	s.Expect().Text("Count: 0")
	s.Click("h0")
	s.Expect().Text("Count: 1")
}

func TestOpenLiveDrivesABareHandler(t *testing.T) {
	tk := testkit.New(t)
	h := live.New(func() live.Component { return &board{topic: pubsub.Bind(tk.PubSub, messages)} })
	s := testkit.OpenLive(t, h, "/")
	s.Expect().Text("Count: 0")
	s.Click("h0")
	s.Expect().Text("Count: 1")
}

func TestClockAdvanceRunsDueJobs(t *testing.T) {
	tk := testkit.New(t)
	ctx := context.Background()

	var ran []string
	quiver.Handle(tk.Quiver, func(ctx context.Context, job *quiver.Job[welcome]) error {
		a := job.Args
		ran = append(ran, a.To)
		return nil
	})
	if _, err := quiver.Enqueue(ctx, tk.Quiver, welcome{To: "now"}); err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, tk.Quiver, welcome{To: "later"}, quiver.In(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if n := tk.Jobs.RunDue(ctx); n != 1 || len(ran) != 1 || ran[0] != "now" {
		t.Fatalf("first run: n=%d ran=%v", n, ran)
	}
	tk.Clock.Advance(59 * time.Minute)
	if n := tk.Jobs.RunDue(ctx); n != 0 {
		t.Fatalf("a job ran %d minutes early: %v", 1, ran)
	}
	tk.Clock.Advance(time.Minute)
	if n := tk.Jobs.RunDue(ctx); n != 1 || ran[1] != "later" {
		t.Fatalf("scheduled run: n=%d ran=%v", n, ran)
	}

	// Periodic jobs fire once per due interval.
	var ticks int
	if err := quiver.Every(tk.Quiver, "tick", quiver.Interval(10*time.Minute), func(context.Context) error { ticks++; return nil }); err != nil {
		t.Fatal(err)
	}
	tk.Jobs.RunDue(ctx)
	tk.Clock.Advance(10 * time.Minute)
	tk.Jobs.RunDue(ctx)
	tk.Clock.Advance(10 * time.Minute)
	tk.Jobs.RunDue(ctx)
	if ticks < 2 {
		t.Errorf("ticks = %d, want at least 2", ticks)
	}
}

func TestClockRetriesFailedJobsAfterBackoff(t *testing.T) {
	tk := testkit.New(t)
	ctx := context.Background()
	attempts := 0
	quiver.Handle(tk.Quiver, func(ctx context.Context, _ *quiver.Job[welcome]) error {
		attempts++
		if attempts == 1 {
			return errors.New("smtp down")
		}
		return nil
	})
	_, _ = quiver.Enqueue(ctx, tk.Quiver, welcome{To: "x"})
	tk.Jobs.RunDue(ctx)
	if attempts != 1 {
		t.Fatalf("attempts = %d", attempts)
	}
	tk.Jobs.RunDue(ctx)
	if attempts != 1 {
		t.Fatal("the retry ran before its backoff")
	}
	tk.Clock.Advance(quiver.DefaultBackoff(1))
	tk.Jobs.RunDue(ctx)
	if attempts != 2 {
		t.Errorf("attempts after backoff = %d, want 2", attempts)
	}
}

type welcome struct{ To string }

func (welcome) Kind() string { return "welcome" }

func TestClockMovesCacheAndSessionExpiry(t *testing.T) {
	tk := testkit.New(t)
	ctx := context.Background()

	_ = tk.Cache.Set(ctx, "k", []byte("v"), 10*time.Second)
	if _, ok, _ := tk.Cache.Get(ctx, "k"); !ok {
		t.Fatal("fresh key missing")
	}
	tk.Clock.Advance(11 * time.Second)
	if _, ok, _ := tk.Cache.Get(ctx, "k"); ok {
		t.Error("key outlived its ttl")
	}

	sess := auth.Session{ID: "s1", Subject: "ada", ExpiresAt: tk.Clock.Now().Add(time.Hour)}
	if err := tk.Sessions.Save(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Sessions.Load(ctx, "s1"); err != nil {
		t.Fatalf("fresh session: %v", err)
	}
	tk.Clock.Advance(2 * time.Hour)
	if _, err := tk.Sessions.Load(ctx, "s1"); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("expired session: %v", err)
	}

	start := tk.Clock.Now()
	tk.Clock.Set(testkit.Epoch)
	if !tk.Clock.Now().Equal(testkit.Epoch) || !start.After(testkit.Epoch) {
		t.Errorf("Set: now=%v start=%v", tk.Clock.Now(), start)
	}
}

const schema = `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);`

var migrations = fstest.MapFS{"001_notes.sql": {Data: []byte(schema)}}

func TestTemplateDatabasesAreIsolated(t *testing.T) {
	ctx := context.Background()
	count := func(tk *testkit.TK) (n int) {
		t.Helper()
		if err := tk.DB.QueryRowContext(ctx, `SELECT count(*) FROM notes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a := testkit.New(t, testkit.WithMigrations(migrations))
	b := testkit.New(t, testkit.WithMigrations(migrations))
	if _, err := a.DB.ExecContext(ctx, `INSERT INTO notes (body) VALUES ('only in a')`); err != nil {
		t.Fatal(err)
	}
	if count(a) != 1 || count(b) != 0 {
		t.Errorf("a has %d rows, b has %d", count(a), count(b))
	}
	if testkit.New(t).DB != nil {
		t.Error("DB must be nil without migrations")
	}

	tpl, err := testkit.NewTemplate(ctx, migrations)
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.New(t, testkit.WithTemplate(tpl))
	d := testkit.New(t, testkit.WithTemplate(tpl))
	_, _ = c.DB.ExecContext(ctx, `INSERT INTO notes (body) VALUES ('c')`)
	if count(c) != 1 || count(d) != 0 {
		t.Errorf("c has %d rows, d has %d", count(c), count(d))
	}
}

func TestHandlersReachTheDatabaseAndFakes(t *testing.T) {
	var tk *testkit.TK
	tk = testkit.New(t, testkit.WithMigrations(migrations), testkit.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodPost, "/notes", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var in struct{ Body string }
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			db := fletch.DB(req.Context())
			if _, err := db.ExecContext(req.Context(), `INSERT INTO notes (body) VALUES (?)`, in.Body); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			err := tk.App.Mailer().Send(req.Context(), mail.Message{From: "app@example.com", To: []string{"ada@example.com"}, Subject: "saved", Text: in.Body})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = tk.App.Storage().Put(req.Context(), "notes/"+in.Body+".txt", strings.NewReader(in.Body))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"saved": in.Body})
		}))
		r.Handle(http.MethodGet, "/notes", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var n int
			_ = fletch.DB(req.Context()).QueryRowContext(req.Context(), `SELECT count(*) FROM notes`).Scan(&n)
			_ = json.NewEncoder(w).Encode(map[string]int{"count": n})
		}))
	}))

	res := tk.PostJSON("/notes", map[string]string{"Body": "hello"}).RequireStatus(http.StatusCreated)
	var saved map[string]string
	res.JSON(&saved)
	if saved["saved"] != "hello" || res.Header.Get(fletch.RequestIDHeader) == "" {
		t.Errorf("response = %v, headers %v", saved, res.Header)
	}
	var got map[string]int
	tk.Get("/notes").RequireStatus(http.StatusOK).JSON(&got)
	if got["count"] != 1 {
		t.Errorf("count = %v", got)
	}

	msgs := tk.Mail.Messages()
	if len(msgs) != 1 || msgs[0].Subject != "saved" || msgs[0].To[0] != "ada@example.com" {
		t.Errorf("mail = %+v", msgs)
	}
	rc, err := tk.Storage.Open(context.Background(), "notes/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "hello" {
		t.Errorf("stored %q", b)
	}
	if _, err := tk.Storage.Open(context.Background(), "nope"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("missing key: %v", err)
	}

	tk.PostJSON("/notes", "not an object").RequireStatus(http.StatusBadRequest)
	if tk.Get("/missing").Status != http.StatusNotFound {
		t.Error("unknown route must be 404")
	}
}

func TestFakesAreWiredIntoTheApp(t *testing.T) {
	tk := testkit.New(t)
	subs := tk.App.Inspect().Subsystems
	for name, provider := range map[string]string{
		"mailer": "mail.outbox", "storage": "storage.memory", "cache": "cache.memory", "pubsub": "pubsub.memory",
		"quiver": "quiver.memory", "sessions": "auth.memorysessions",
	} {
		if subs[name].Provider != provider {
			t.Errorf("%s = %q, want %s", name, subs[name].Provider, provider)
		}
	}
	if tk.App.Mailer() != mail.Mailer(tk.Mail) || tk.App.Quiver() != tk.Quiver || tk.App.Cache() != tk.Cache {
		t.Error("the app does not hold the kit's fakes")
	}
	if tk.App.DB() != nil {
		t.Error("DB must be nil without migrations")
	}
}

func TestServerIsSafeForConcurrentFirstCalls(t *testing.T) {
	tk := testkit.New(t)
	const n = 16
	urls := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			urls[i] = tk.Server().URL
		}()
	}
	wg.Wait()
	for _, u := range urls {
		if u == "" || u != urls[0] {
			t.Fatalf("Server() started more than one server: %v", urls)
		}
	}
}

func TestServerIsInMemoryAndBindsNoPort(t *testing.T) {
	tk := testkit.New(t, testkit.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "pong") }))
	}))
	srv := tk.Server()
	if strings.Contains(srv.URL, "127.0.0.1") || strings.Contains(srv.URL, "localhost") || strings.Contains(srv.URL, "[::1]") {
		t.Fatalf("Server().URL = %q: it must not name a loopback address", srv.URL)
	}
	res, err := srv.Client().Get(srv.URL + "/ping")
	if err != nil {
		t.Fatalf("GET through the in-memory client: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "pong" {
		t.Fatalf("body = %q, want pong", body)
	}
	other := &http.Client{Timeout: 2 * time.Second}
	if r, err := other.Get(srv.URL + "/ping"); err == nil {
		r.Body.Close()
		t.Fatal("an ordinary client reached the server, so it listens on a real socket")
	}
	srv.Close()
	srv.Close()
	if r, err := srv.Client().Get(srv.URL + "/ping"); err == nil {
		r.Body.Close()
		t.Fatal("the server still answers after Close")
	}
}
