package fletch

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

// dashServer serves a's dashboard on an ephemeral loopback port with the
// dev hub active, as startDashboard does.
type dashServer struct {
	t    *testing.T
	url  string
	csrf string
	ring *requestRing
}

func newDashServer(t *testing.T, a *App) *dashServer {
	t.Helper()
	ring := &requestRing{}
	d := a.newDashboard(ring, "http://localhost:3000")
	release := devHub.activate()
	srv := httptest.NewServer(d)
	t.Cleanup(func() {
		srv.Close()
		release()
	})
	return &dashServer{t: t, url: srv.URL, csrf: d.csrf, ring: ring}
}

// do sends a request; a nil hdr sends the CSRF token as the dashboard's
// own page would.
func (s *dashServer) do(method, path string, body any, hdr http.Header) (int, []byte, http.Header) {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, s.url+path, rd)
	if hdr == nil {
		hdr = http.Header{csrfHeader: {s.csrf}, "Origin": {s.url}, "Sec-Fetch-Site": {"same-origin"}}
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (s *dashServer) json(method, path string, body any, want int, v any) {
	s.t.Helper()
	code, b, _ := s.do(method, path, body, nil)
	if code != want {
		s.t.Fatalf("%s %s = %d, want %d: %s", method, path, code, want, b)
	}
	if v != nil {
		if err := json.Unmarshal(b, v); err != nil {
			s.t.Fatalf("%s %s: %v\n%s", method, path, err, b)
		}
	}
}

// TestDashboardAcceptsTheAdvertisedDevOrigin covers fletch dev, whose
// dashboard proxy reaches the app's dashboard on another port than the one
// the browser opened.
func TestDashboardAcceptsTheAdvertisedDevOrigin(t *testing.T) {
	clearDevEnv(t)
	t.Setenv("FLETCH_DEV_DASHBOARD", "http://localhost:4123")
	s := newDashServer(t, dashApp(t))
	for _, tc := range []struct {
		name string
		hdr  http.Header
		want int
	}{
		{"advertised origin", http.Header{"Origin": {"http://localhost:4123"}, "Sec-Fetch-Site": {"same-origin"}}, 200},
		{"advertised origin, cross-site fetch", http.Header{"Origin": {"http://localhost:4123"}, "Sec-Fetch-Site": {"cross-site"}}, 403},
		{"another port", http.Header{"Origin": {"http://localhost:4124"}}, 403},
		{"https on the advertised host", http.Header{"Origin": {"https://localhost:4123"}}, 403},
		{"foreign origin", http.Header{"Origin": {"https://evil.example"}}, 403},
	} {
		tc.hdr.Set(csrfHeader, s.csrf)
		if code, body, _ := s.do(http.MethodPost, "/api/requests/clear", map[string]string{}, tc.hdr); code != tc.want {
			t.Errorf("%s: POST = %d, want %d: %s", tc.name, code, tc.want, body)
		}
	}

	t.Setenv("FLETCH_DEV_DASHBOARD", "http://evil.example:4123")
	s = newDashServer(t, dashApp(t))
	hdr := http.Header{csrfHeader: {s.csrf}, "Origin": {"http://evil.example:4123"}}
	if code, _, _ := s.do(http.MethodPost, "/api/requests/clear", map[string]string{}, hdr); code != 403 {
		t.Errorf("a non-loopback FLETCH_DEV_DASHBOARD origin = %d, want 403", code)
	}
}

func TestDashboardMutationsNeedSameOriginAndToken(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, dashApp(t))
	_, _, h := s.do(http.MethodGet, "/api/panels", nil, http.Header{})
	if h.Get(csrfTokenHeader) != s.csrf || len(s.csrf) < 16 {
		t.Fatalf("GET /api/panels hands out token %q, want the dashboard's %q", h.Get(csrfTokenHeader), s.csrf)
	}
	var ov struct {
		CSRF string `json:"csrf_token"`
	}
	s.json(http.MethodGet, "/api/overview", nil, 200, &ov)
	if ov.CSRF != s.csrf {
		t.Errorf("overview csrf_token = %q", ov.CSRF)
	}

	for _, tc := range []struct {
		name string
		hdr  http.Header
		want int
	}{
		{"no token", http.Header{}, 403},
		{"wrong token", http.Header{csrfHeader: {"guess"}}, 403},
		{"cross-site fetch", http.Header{csrfHeader: {s.csrf}, "Sec-Fetch-Site": {"cross-site"}}, 403},
		{"same-site fetch", http.Header{csrfHeader: {s.csrf}, "Sec-Fetch-Site": {"same-site"}}, 403},
		{"foreign origin", http.Header{csrfHeader: {s.csrf}, "Origin": {"https://evil.example"}}, 403},
		{"http origin of another port", http.Header{csrfHeader: {s.csrf}, "Origin": {"http://127.0.0.1:1"}}, 403},
		{"null origin", http.Header{csrfHeader: {s.csrf}, "Origin": {"null"}}, 403},
		{"forwarded host from a page", http.Header{csrfHeader: {s.csrf}, "Origin": {"https://dashboard.shop.test"}}, 403},
		{"same origin", http.Header{csrfHeader: {s.csrf}, "Origin": {s.url}, "Sec-Fetch-Site": {"same-origin"}}, 200},
		{"typed URL", http.Header{csrfHeader: {s.csrf}, "Sec-Fetch-Site": {"none"}}, 200},
		{"behind the fletch proxy", http.Header{csrfHeader: {s.csrf}, "Origin": {"https://dashboard.shop.test"}, "X-Forwarded-Host": {"dashboard.shop.test"}, "X-Forwarded-Proto": {"https"}}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/api/mail/clear", "/api/logs/clear", "/api/dumps/clear", "/api/requests/clear", "/api/jobs/purge"} {
				code, body, _ := s.do(http.MethodPost, path, map[string]string{}, tc.hdr)
				if code != tc.want {
					t.Errorf("POST %s = %d, want %d: %s", path, code, tc.want, body)
				}
			}
			code, _, _ := s.do(http.MethodDelete, "/api/mail/999", nil, tc.hdr)
			if want := map[int]int{403: 403, 200: 404}[tc.want]; code != want {
				t.Errorf("DELETE /api/mail/999 = %d, want %d", code, want)
			}
		})
	}
	if code, _, _ := s.do(http.MethodPost, "/api/overview", nil, nil); code != http.StatusMethodNotAllowed {
		t.Errorf("POST to a read-only path = %d", code)
	}
	if code, _, h := s.do(http.MethodOptions, "/api/mail/clear", nil, http.Header{"Origin": {"https://evil.example"}, "Access-Control-Request-Method": {"POST"}}); code < 400 || h.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight = %d, allow-origin %q", code, h.Get("Access-Control-Allow-Origin"))
	}
}

func TestDashboardHosts(t *testing.T) {
	d := cliApp().newDashboard(&requestRing{}, "")
	for host, want := range map[string]int{
		"localhost:9000": 200, "shop.localhost:9000": 200, "dashboard.shop.localhost": 200, "127.0.0.1:9000": 200, "[::1]:9000": 200,
		"attacker.example": 403, "localhost.attacker.example": 403, "shop.test": 403,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/panels", nil)
		req.Host = host
		d.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %s = %d, want %d", host, rec.Code, want)
		}
	}
}

type failingJob struct{ N int }

func (failingJob) Kind() string { return "failing" }

func TestDashboardJobs(t *testing.T) {
	clearDevEnv(t)
	a := dashApp(t, WithoutQueueWorker())
	fail := true
	quiver.Handle(a.Quiver(), func(context.Context, *quiver.Job[failingJob]) error {
		if fail {
			return errors.New("card declined")
		}
		return nil
	})
	ctx := context.Background()
	_, _ = quiver.Enqueue(ctx, a.Quiver(), failingJob{N: 7}, quiver.MaxAttempts(1))
	_, _ = quiver.Enqueue(ctx, a.Quiver(), welcomeEmail{To: "ada"})
	_, _ = a.Quiver().RunDue(ctx)
	s := newDashServer(t, a)

	var jobs struct {
		Managed   bool
		Counts    map[string]int
		Jobs      map[string][]*quiver.RawJob
		Schedules []quiver.ScheduleState
	}
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if !jobs.Managed || jobs.Counts["failed"] != 1 || jobs.Counts["completed"] != 1 || len(jobs.Jobs["failed"]) != 1 {
		t.Fatalf("jobs = %+v", jobs)
	}
	failed := jobs.Jobs["failed"][0]
	if failed.Error != "card declined" || string(failed.Payload) != `{"N":7}` {
		t.Errorf("failed job = %+v", failed)
	}
	if len(jobs.Schedules) != 1 || jobs.Schedules[0].Name != "nightly-digest" || jobs.Schedules[0].Next.IsZero() {
		t.Errorf("schedules = %+v", jobs.Schedules)
	}

	s.json(http.MethodPost, "/api/jobs/retry", map[string]string{"id": "nope"}, 404, nil)
	s.json(http.MethodPost, "/api/jobs/retry", map[string]string{}, 400, nil)
	fail = false
	s.json(http.MethodPost, "/api/jobs/retry", map[string]string{"id": failed.ID}, 200, nil)
	if n, _ := a.Quiver().RunDue(ctx); n != 1 {
		t.Errorf("retried job not run: %d", n)
	}
	s.json(http.MethodPost, "/api/jobs/schedule/run", map[string]string{"name": "nope"}, 404, nil)
	s.json(http.MethodPost, "/api/jobs/schedule/run", map[string]string{"name": "nightly-digest"}, 200, nil)
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if len(jobs.Jobs["pending"]) != 1 || jobs.Jobs["pending"][0].Schedule() != "nightly-digest" {
		t.Fatalf("pending after schedule/run = %+v", jobs.Jobs["pending"])
	}
	s.json(http.MethodPost, "/api/jobs/delete", map[string]string{"id": jobs.Jobs["pending"][0].ID}, 200, nil)
	var purged struct{ Deleted int }
	s.json(http.MethodPost, "/api/jobs/purge", map[string]string{"kind": "failing"}, 200, &purged)
	if purged.Deleted != 1 {
		t.Errorf("purge deleted %d, want the completed failing job", purged.Deleted)
	}
	s.json(http.MethodPost, "/api/jobs/purge", map[string]string{"state": "running"}, 400, nil)
}

func TestDashboardJobQueues(t *testing.T) {
	clearDevEnv(t)
	a := dashApp(t, WithoutQueueWorker())
	quiver.Handle(a.Quiver(), func(context.Context, *quiver.Job[failingJob]) error { return nil })
	ctx := context.Background()
	idOf := func(id string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mailID := idOf(quiver.Enqueue(ctx, a.Quiver(), failingJob{N: 1}, quiver.OnQueue("mail"), quiver.Tags("welcome"), quiver.Meta("tenant", "acme")))
	critID := idOf(quiver.Enqueue(ctx, a.Quiver(), failingJob{N: 2}, quiver.OnQueue("critical"), quiver.Priority(1)))
	s := newDashServer(t, a)

	var jobs struct {
		Queues []quiver.QueueStats
		Counts map[string]int
		Jobs   map[string][]*quiver.RawJob
	}
	queueNamed := func(name string) quiver.QueueStats {
		t.Helper()
		for _, q := range jobs.Queues {
			if q.Name == name {
				return q
			}
		}
		t.Fatalf("no queue %q in %+v", name, jobs.Queues)
		return quiver.QueueStats{}
	}
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if q := queueNamed("mail"); q.Paused || q.Counts[quiver.JobPending] != 1 {
		t.Fatalf("mail queue = %+v", q)
	}
	if q := queueNamed("critical"); q.Counts[quiver.JobPending] != 1 {
		t.Fatalf("critical queue = %+v", q)
	}
	var mailJob *quiver.RawJob
	for _, j := range jobs.Jobs["pending"] {
		if j.ID == mailID {
			mailJob = j
		}
	}
	if mailJob == nil || mailJob.Queue != "mail" || mailJob.Priority != 2 || len(mailJob.Tags) != 1 || mailJob.Meta["tenant"] != "acme" {
		t.Fatalf("mail job = %+v", mailJob)
	}
	s.json(http.MethodGet, "/api/jobs?queue=critical", nil, 200, &jobs)
	if len(jobs.Jobs["pending"]) != 1 || jobs.Jobs["pending"][0].ID != critID || jobs.Jobs["pending"][0].Priority != 1 {
		t.Fatalf("queue filter = %+v", jobs.Jobs["pending"])
	}

	if code, _, _ := s.do(http.MethodPost, "/api/jobs/queues/mail/pause", nil, http.Header{}); code != 403 {
		t.Errorf("pause without the CSRF token = %d, want 403", code)
	}
	s.json(http.MethodPost, "/api/jobs/queues/mail/pause", nil, 200, nil)
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if !queueNamed("mail").Paused || queueNamed("critical").Paused {
		t.Fatalf("after pause: %+v", jobs.Queues)
	}
	if n, err := a.Quiver().RunDue(ctx); err != nil || n != 1 {
		t.Errorf("RunDue with mail paused = %d, %v; want only the critical job", n, err)
	}
	s.json(http.MethodPost, "/api/jobs/queues/mail/resume", nil, 200, nil)
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if queueNamed("mail").Paused {
		t.Fatalf("after resume: %+v", jobs.Queues)
	}

	s.json(http.MethodPost, "/api/jobs/cancel", map[string]string{}, 400, nil)
	s.json(http.MethodPost, "/api/jobs/cancel", map[string]string{"id": "nope"}, 404, nil)
	s.json(http.MethodPost, "/api/jobs/cancel", map[string]string{"id": mailID}, 200, nil)
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if jobs.Counts["cancelled"] != 1 || len(jobs.Jobs["cancelled"]) != 1 || jobs.Jobs["cancelled"][0].ID != mailID {
		t.Fatalf("after cancel: %+v %+v", jobs.Counts, jobs.Jobs["cancelled"])
	}
	s.json(http.MethodPost, "/api/jobs/retry", map[string]string{"id": mailID}, 200, nil)
	s.json(http.MethodGet, "/api/jobs", nil, 200, &jobs)
	if jobs.Counts["cancelled"] != 0 || jobs.Counts["pending"] != 1 || jobs.Counts["completed"] != 1 {
		t.Fatalf("after retry of a cancelled job: %+v", jobs.Counts)
	}
	s.json(http.MethodPost, "/api/jobs/cancel", map[string]string{"id": mailID}, 200, nil)
	var purged struct{ Deleted int }
	s.json(http.MethodPost, "/api/jobs/purge", map[string]string{"state": "cancelled", "queue": "critical"}, 200, &purged)
	if purged.Deleted != 0 {
		t.Errorf("purge of another queue deleted %d", purged.Deleted)
	}
	s.json(http.MethodPost, "/api/jobs/purge", map[string]string{"state": "cancelled", "queue": "mail"}, 200, &purged)
	if purged.Deleted != 1 {
		t.Errorf("purge cancelled in mail deleted %d, want 1", purged.Deleted)
	}
	s.json(http.MethodPost, "/api/jobs/delete", map[string]string{"id": mailID}, 404, nil)
}

func TestDashboardMailAttachments(t *testing.T) {
	clearDevEnv(t)
	a := dashApp(t)
	pdf := []byte("%PDF-1.7 fake invoice")
	if err := a.Mailer().Send(context.Background(), mail.Message{From: "app@example.com", To: []string{"grace@example.com"}, Subject: "Invoice", Text: "attached",
		Attachments: []mail.Attachment{{Filename: "invoice.pdf", ContentType: "application/pdf", Data: pdf}, {Filename: "notes.bin", Data: []byte{0, 1, 2}}}}); err != nil {
		t.Fatal(err)
	}
	s := newDashServer(t, a)
	var list struct{ Messages []json.RawMessage }
	s.json(http.MethodGet, "/api/mail", nil, 200, &list)
	if len(list.Messages) == 0 || !strings.Contains(string(list.Messages[0]), `"invoice.pdf"`) || strings.Contains(string(list.Messages[0]), `"data"`) {
		t.Fatalf("the list must describe attachments without their data: %s", list.Messages)
	}
	var head struct{ ID string }
	if err := json.Unmarshal(list.Messages[0], &head); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	var detail dashMailDetail
	s.json(http.MethodGet, "/api/mail/"+head.ID, nil, 200, &detail)
	want := []dashAttachment{{"invoice.pdf", "application/pdf", len(pdf)}, {"notes.bin", "application/octet-stream", 3}}
	if !slices.Equal(detail.Attachments, want) {
		t.Errorf("attachments = %+v, want %+v", detail.Attachments, want)
	}
	if !strings.Contains(detail.Raw, "multipart/mixed") || !strings.Contains(detail.Raw, `filename=invoice.pdf`) || !strings.Contains(detail.Raw, base64.StdEncoding.EncodeToString(pdf)) {
		t.Errorf("raw source lacks the attachment: %s", detail.Raw)
	}
}

func TestDashboardMail(t *testing.T) {
	clearDevEnv(t)
	a := dashApp(t)
	_ = a.Mailer().Send(context.Background(), mail.Message{From: "app@example.com", To: []string{"grace@example.com"}, BCC: []string{"audit@example.com"}, Subject: "Invoice", Text: "Total: <$5>"})
	s := newDashServer(t, a)

	resp, err := http.Get(s.url + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sse := bufio.NewReader(resp.Body)
	_, _ = sse.ReadString('\n')

	var list struct {
		Total    int
		Messages []dashMail
	}
	s.json(http.MethodGet, "/api/mail?q=GRACE", nil, 200, &list)
	if list.Total != 2 || len(list.Messages) != 1 || list.Messages[0].Subject != "Invoice" || list.Messages[0].Attachments == nil {
		t.Fatalf("mail?q=grace = %+v", list)
	}
	id := list.Messages[0].ID
	var detail dashMailDetail
	s.json(http.MethodGet, "/api/mail/"+id, nil, 200, &detail)
	if !strings.Contains(detail.Raw, "Subject: Invoice") || strings.Contains(detail.Raw, "audit@") || detail.All["Bcc"][0] != "audit@example.com" || detail.All["Date"] == nil {
		t.Errorf("detail raw/headers = %q %v", detail.Raw, detail.All)
	}
	code, body, h := s.do(http.MethodGet, "/api/mail/"+id+"/html", nil, http.Header{})
	if code != 200 || !strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox;") || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || !strings.Contains(string(body), "Total: &lt;$5&gt;") {
		t.Errorf("text-only preview = %d %q %s", code, h.Get("Content-Security-Policy"), body)
	}

	s.json(http.MethodDelete, "/api/mail/"+id, nil, 200, nil)
	s.json(http.MethodGet, "/api/mail/"+id, nil, 404, nil)
	if !waitEvent(t, sse, "mail") {
		t.Fatal("no mail event after a delete")
	}
	s.json(http.MethodPost, "/api/mail/clear", nil, 200, nil)
	s.json(http.MethodGet, "/api/mail", nil, 200, &list)
	if list.Total != 0 {
		t.Errorf("after clear: %+v", list)
	}
}

// waitEvent reads the stream until an event named name, for up to 5s.
func waitEvent(t *testing.T, r *bufio.Reader, name string) bool {
	t.Helper()
	got := make(chan bool, 1)
	go func() {
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				got <- false
				return
			}
			if line == "event: "+name+"\n" {
				got <- true
				return
			}
		}
	}()
	select {
	case ok := <-got:
		return ok
	case <-time.After(5 * time.Second):
		return false
	}
}

// readEventData reads the stream until an event named name and returns its
// data line.
func readEventData(t *testing.T, r *bufio.Reader, name string) string {
	t.Helper()
	if !waitEvent(t, r, name) {
		t.Fatalf("no %s event", name)
	}
	line, _ := r.ReadString('\n')
	return strings.TrimPrefix(strings.TrimSuffix(line, "\n"), "data: ")
}

func sqliteApp(t *testing.T, opts ...Option) *App {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, name TEXT DEFAULT 'anon', avatar BLOB)`,
		`CREATE TABLE "odd ""name""" (x INTEGER)`,
		`CREATE TABLE "50%_off/x" (x INTEGER)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 7; i++ {
		_, _ = db.Exec(`INSERT INTO users (email, name, avatar) VALUES (?, ?, ?)`, "u"+strconv.Itoa(i)+"@example.com", "User "+strconv.Itoa(i), []byte{0xff, byte(i)})
	}
	return cliApp(append([]Option{WithDB(db.DB), WithoutQueueWorker()}, opts...)...)
}

func TestDashboardDatabase(t *testing.T) {
	clearDevEnv(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "db", "migrations"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "migrations", "001_posts.sql"), []byte(`CREATE TABLE posts (id INTEGER PRIMARY KEY, title TEXT);`), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Chdir(dir)
	s := newDashServer(t, sqliteApp(t))

	var db struct {
		Dialect           string
		Tables            []dashTable
		MigrationsPresent bool `json:"migrations_present"`
		Migrations        []map[string]string
	}
	s.json(http.MethodGet, "/api/database", nil, 200, &db)
	rows := map[string]int64{}
	for _, tb := range db.Tables {
		if tb.Rows != nil {
			rows[tb.Name] = *tb.Rows
		}
	}
	if db.Dialect != "sqlite" || rows["users"] != 7 || !db.MigrationsPresent || len(db.Migrations) != 1 || db.Migrations[0]["state"] != "pending" {
		t.Fatalf("database = %+v", db)
	}

	var tb struct {
		Columns    []dashColumn
		Indexes    []dashIndex
		Total      int64
		RowColumns []string `json:"row_columns"`
		Rows       [][]any
	}
	s.json(http.MethodGet, "/api/database/tables/users?page=2&limit=3&sort=id&dir=desc", nil, 200, &tb)
	if len(tb.Columns) != 4 || !tb.Columns[0].PK || tb.Columns[1].Nullable || *tb.Columns[2].Default != "'anon'" || tb.Total != 7 {
		t.Errorf("schema = %+v total %d", tb.Columns, tb.Total)
	}
	if len(tb.Indexes) != 1 || !tb.Indexes[0].Unique || tb.Indexes[0].Columns[0] != "email" {
		t.Errorf("indexes = %+v", tb.Indexes)
	}
	if len(tb.Rows) != 3 || tb.Rows[0][0] != float64(4) {
		t.Errorf("page 2 desc = %v", tb.Rows)
	}
	if avatar, ok := tb.Rows[0][3].(map[string]any); !ok || avatar["base64"] == nil {
		t.Errorf("binary cell = %#v", tb.Rows[0][3])
	}
	s.json(http.MethodGet, "/api/database/tables/users?filter=U7%40&limit=500", nil, 200, &tb)
	if tb.Total != 1 || len(tb.Rows) != 1 {
		t.Errorf("filter = %d rows of %d", len(tb.Rows), tb.Total)
	}
	s.json(http.MethodGet, "/api/database/tables/"+urlPath(`odd "name"`), nil, 200, nil)
	s.json(http.MethodGet, "/api/database/tables/"+url.PathEscape("50%_off/x"), nil, 200, nil)
	s.json(http.MethodGet, "/api/database/tables/"+urlPath(`users; DROP TABLE users`), nil, 404, nil)
	s.json(http.MethodGet, "/api/database/tables/users?sort="+urlPath(`id; DROP TABLE users`), nil, 400, nil)
	s.json(http.MethodGet, "/api/database/tables/users?filter=x&filter_column="+urlPath(`1=1) --`), nil, 400, nil)

	var q struct {
		Columns      []string
		Rows         [][]any
		RowsAffected *int64 `json:"rows_affected"`
		Error        *string
	}
	s.json(http.MethodPost, "/api/database/query", map[string]any{"sql": "UPDATE users SET name = ? WHERE id <= 2", "args": []any{"Renamed"}}, 200, &q)
	if q.RowsAffected == nil || *q.RowsAffected != 2 {
		t.Errorf("update = %+v", q)
	}
	s.json(http.MethodPost, "/api/database/query", map[string]any{"sql": "SELECT count(*) AS n FROM users WHERE name = 'Renamed'"}, 200, &q)
	if len(q.Columns) != 1 || q.Columns[0] != "n" || q.Rows[0][0] != float64(2) {
		t.Errorf("select = %+v", q)
	}
	s.json(http.MethodPost, "/api/database/query", map[string]any{"sql": "SELECT * FROM nope"}, 400, &q)
	if q.Error == nil {
		t.Error("bad SQL has no error")
	}
	var hist struct{ Entries []queryHistoryEntry }
	s.json(http.MethodGet, "/api/database/history", nil, 200, &hist)
	if len(hist.Entries) != 3 || hist.Entries[0].Error == "" || hist.Entries[2].SQL != "UPDATE users SET name = ? WHERE id <= 2" {
		t.Errorf("history = %+v", hist.Entries)
	}

	var mig struct{ Applied []string }
	s.json(http.MethodPost, "/api/database/migrate", nil, 200, &mig)
	if len(mig.Applied) != 1 || mig.Applied[0] != "001_posts" {
		t.Errorf("migrate = %+v", mig)
	}
	s.json(http.MethodGet, "/api/database/tables/posts", nil, 200, nil)
}

func TestDashboardDatabaseNockMigrations(t *testing.T) {
	clearDevEnv(t)
	t.Chdir(t.TempDir())
	writeNockMigrations(t)
	s := newDashServer(t, sqliteApp(t))

	var db struct {
		MigrationsDir     string `json:"migrations_dir"`
		MigrationsPresent bool   `json:"migrations_present"`
		Migrations        []map[string]string
	}
	s.json(http.MethodGet, "/api/database", nil, 200, &db)
	if db.MigrationsDir != "database/migrations" || !db.MigrationsPresent || len(db.Migrations) != 2 ||
		db.Migrations[0]["version"] != "20260101000000_create_notes" || db.Migrations[0]["state"] != "pending" {
		t.Fatalf("database = %+v", db)
	}
	var mp struct {
		MigrationsDir     string `json:"migrations_dir"`
		MigrationsPresent bool   `json:"migrations_present"`
		Migrations        []map[string]string
	}
	s.json(http.MethodGet, "/api/database/migrations", nil, 200, &mp)
	if mp.MigrationsDir != db.MigrationsDir || !mp.MigrationsPresent || len(mp.Migrations) != 2 || mp.Migrations[0]["state"] != "pending" {
		t.Fatalf("migrations = %+v", mp)
	}
	var mig struct{ Applied []string }
	s.json(http.MethodPost, "/api/database/migrate", nil, 200, &mig)
	if len(mig.Applied) != 2 || mig.Applied[1] != "20260102000000_add_title" {
		t.Fatalf("migrate = %+v", mig)
	}
	s.json(http.MethodGet, "/api/database", nil, 200, &db)
	if db.Migrations[0]["state"] != "applied" || db.Migrations[1]["state"] != "applied" {
		t.Fatalf("after migrate = %+v", db)
	}
	s.json(http.MethodGet, "/api/database/tables/notes", nil, 200, nil)
}

func urlPath(s string) string {
	return strings.NewReplacer(" ", "%20", `"`, "%22", ";", "%3B", "=", "%3D", ")", "%29").Replace(s)
}

func TestDashboardDatabaseWithoutDB(t *testing.T) {
	s := newDashServer(t, cliApp())
	s.json(http.MethodGet, "/api/database", nil, 404, nil)
	s.json(http.MethodPost, "/api/database/query", map[string]string{"sql": "SELECT 1"}, 404, nil)
}

func TestDashboardRunsCommands(t *testing.T) {
	clearDevEnv(t)
	var got []string
	a := sqliteApp(t, WithCommands(seedCommand(&got), cli.Command{
		Name: "greet", Summary: "Print a greeting",
		Flags: func(fs *flag.FlagSet) { fs.String("name", "world", "who") },
		Run: func(ctx context.Context, c *cli.Context) error {
			_, _ = io.WriteString(c.Stdout, "hello "+c.String("name")+"\n")
			_, _ = io.WriteString(c.Stderr, "warned\n")
			return cli.Exit(3)
		},
	}))
	s := newDashServer(t, a)

	var cmds []dashCommand
	s.json(http.MethodGet, "/api/commands", nil, 200, &cmds)
	runnable := map[string]dashCommand{}
	for _, c := range cmds {
		runnable[c.Name] = c
	}
	if runnable["serve"].Runnable || runnable["work"].Reason != "long-running daemon" || !runnable["greet"].Runnable || runnable["greet"].Flags[0].Type != "string" {
		t.Fatalf("commands = %+v", cmds)
	}

	code, body, h := s.do(http.MethodPost, "/api/commands/run", map[string]any{"command": "greet", "flags": map[string]any{"name": "Ada"}}, nil)
	if code != 200 || h.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("run greet = %d %s", code, body)
	}
	text := string(body)
	for _, want := range []string{"event: start\n", "event: stdout\ndata: {\"text\":\"hello Ada\\n\"}", "event: stderr\ndata: {\"text\":\"warned\\n\"}", "event: done\ndata: {\"duration_ms\":"} {
		if !strings.Contains(text, want) {
			t.Errorf("stream lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, `"exit_code":3`) {
		t.Errorf("stream lacks exit code 3:\n%s", text)
	}

	s.do(http.MethodPost, "/api/commands/run", map[string]any{"command": "seed-demo", "args": []string{"x", "y"}, "flags": map[string]any{"reset": true}}, nil)
	if strings.Join(got, "|") != "seed-demo|x,y|reset" {
		t.Errorf("seed-demo ran with %q", got)
	}
	for _, req := range []map[string]any{{"command": "serve"}, {"command": "work"}, {"command": "nope"}, {"command": "greet", "flags": map[string]any{"bogus": 1}}} {
		if code, body, _ := s.do(http.MethodPost, "/api/commands/run", req, nil); code != 400 {
			t.Errorf("run %v = %d %s", req, code, body)
		}
	}
}

func TestDashboardLogsAndDumps(t *testing.T) {
	clearDevEnv(t)
	Dump("before any dashboard")
	if devHub.dumps.len() != 0 {
		t.Fatal("Dump recorded with no dashboard running")
	}
	prev := slog.Default()
	s := newDashServer(t, cliApp())
	if slog.Default() == prev {
		t.Fatal("the dashboard installed no log handler")
	}
	resp, err := http.Get(s.url + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sse := bufio.NewReader(resp.Body)

	slog.With("user", 7).WithGroup("req").Warn("slow query", "ms", 950, "err", errors.New("timeout"))
	slog.Debug("noise")
	var ev devLog
	if err := json.Unmarshal([]byte(readEventData(t, sse, "log")), &ev); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if ev.Message != "slow query" || ev.Level != "WARN" || ev.Attrs["user"] != float64(7) || ev.Attrs["req.ms"] != float64(950) || ev.Attrs["req.err"] != "timeout" {
		t.Errorf("log event = %+v", ev)
	}
	var logs struct{ Entries []devLog }
	s.json(http.MethodGet, "/api/logs?level=warn", nil, 200, &logs)
	if len(logs.Entries) != 1 {
		t.Errorf("level=warn = %+v", logs.Entries)
	}
	s.json(http.MethodGet, "/api/logs?q=TIMEOUT", nil, 200, &logs)
	if len(logs.Entries) != 1 {
		t.Errorf("q=timeout = %+v", logs.Entries)
	}

	type order struct {
		ID    int      `json:"id"`
		Items []string `json:"items"`
	}
	ctx := context.WithValue(context.Background(), requestIDKey{}, "req-42")
	_, file, line, _ := runtime.Caller(0)
	DumpCtx(ctx, order{ID: 9, Items: []string{"tea"}}, make(chan int))
	var dump devDump
	if err := json.Unmarshal([]byte(readEventData(t, sse, "dump")), &dump); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if dump.File != file || dump.Line != line+1 || dump.RequestID != "req-42" || len(dump.Values) != 2 {
		t.Fatalf("dump = %+v, want %s:%d", dump, file, line+1)
	}
	if dump.Values[0].Type != "fletch.order" || !strings.Contains(string(dump.Values[0].JSON), `"items":["tea"]`) || dump.Values[1].JSON != nil || dump.Values[1].Text == "" {
		t.Errorf("dump values = %+v", dump.Values)
	}
	s.json(http.MethodPost, "/api/dumps/clear", nil, 200, nil)
	s.json(http.MethodPost, "/api/logs/clear", nil, 200, nil)
	var dumps struct{ Entries []devDump }
	s.json(http.MethodGet, "/api/dumps", nil, 200, &dumps)
	s.json(http.MethodGet, "/api/logs", nil, 200, &logs)
	if len(dumps.Entries) != 0 || len(logs.Entries) != 0 {
		t.Errorf("after clear: %d dumps, %d logs", len(dumps.Entries), len(logs.Entries))
	}
}

func TestDashboardDumpStopsWithTheDashboard(t *testing.T) {
	prev := slog.Default()
	release := devHub.activate()
	release()
	release()
	if slog.Default() != prev {
		t.Error("the log handler was not restored")
	}
	devHub.dumps.clear()
	Dump("after")
	if devHub.dumps.len() != 0 {
		t.Error("Dump recorded after the dashboard stopped")
	}
}

func TestDevRequestLogRedactsSensitiveQuery(t *testing.T) {
	clearDevEnv(t)
	a := cliApp()
	ring := &requestRing{}
	srv := httptest.NewServer(devRequestLog(a.Handler(), ring, nil))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/hello?page=2&q=hello&sig=abc123&Token=t0k&code=c&state=s&api_key=k&password=pw")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	s := newDashServer(t, a)
	s.ring.add(ring.list()[0])
	var list []devRequest
	_, body, _ := s.do(http.MethodGet, "/api/requests", nil, nil)
	if err := json.Unmarshal(body, &list); err != nil || len(list) != 1 {
		t.Fatalf("requests: %v %s", err, body)
	}
	q := list[0].Query
	if q["page"][0] != "2" || q["q"][0] != "hello" {
		t.Errorf("benign params changed: %v", q)
	}
	for _, k := range []string{"sig", "Token", "code", "state", "api_key", "password"} {
		if len(q[k]) != 1 || q[k][0] != "[REDACTED]" {
			t.Errorf("%s = %v, want [REDACTED]", k, q[k])
		}
	}
	for _, leak := range []string{"abc123", "t0k", "pw"} {
		if strings.Contains(string(body), leak) {
			t.Errorf("/api/requests leaks %q: %s", leak, body)
		}
	}
}

func TestDevRequestLogCapturesDetail(t *testing.T) {
	clearDevEnv(t)
	a := cliApp(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/boom", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secret-session"})
			panic("kaboom")
		}))
	}))
	ring := &requestRing{}
	srv := httptest.NewServer(devRequestLog(a.Handler(), ring, nil))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/boom?page=2", nil)
	req.Header.Set("Authorization", "Bearer s3cr3t")
	req.Header.Set("Cookie", "sid=abc; theme=dark")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	s := newDashServer(t, a)
	got := ring.list()[0]
	s.ring.add(got)
	var e devRequest
	s.json(http.MethodGet, "/api/requests/1", nil, 200, &e)
	if e.Status != 500 || e.Panic != "kaboom" || !strings.Contains(e.Stack, "devdash_api_test.go") || e.Query["page"][0] != "2" {
		t.Errorf("request detail = %+v", e)
	}
	if e.RequestHeaders["Authorization"][0] != "Bearer [redacted]" || e.RequestHeaders["Cookie"][0] != "sid=[redacted]; theme=[redacted]" {
		t.Errorf("request headers not redacted: %v", e.RequestHeaders)
	}
	if strings.Contains(strings.Join(e.ResponseHeaders["Set-Cookie"], ""), "secret-session") || e.ResponseHeaders["X-Request-Id"] == nil {
		t.Errorf("response headers = %v", e.ResponseHeaders)
	}
	s.json(http.MethodGet, "/api/requests/99", nil, 404, nil)
	s.json(http.MethodPost, "/api/requests/clear", nil, 200, nil)
	if len(s.ring.list()) != 0 {
		t.Error("requests not cleared")
	}
}
