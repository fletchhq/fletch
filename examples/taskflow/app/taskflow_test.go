package app_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/examples/taskflow/app"
	"github.com/fletchhq/fletch/examples/taskflow/app/api"
	"github.com/fletchhq/fletch/examples/taskflow/app/policy"
	taskdb "github.com/fletchhq/fletch/examples/taskflow/db"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/testkit"
)

// Users: 1 ada owns the board, 2 bo has tasks on it, 3 cy has no access.
// The clock starts at testkit.Epoch, Thursday 2026-01-01 00:00 UTC.
const (
	ada, bo, cy = 1, 2, 3
	secret      = "taskflow-test-secret-0123456789abcdef"
)

var template *sqlite.Template

func TestMain(m *testing.M) {
	var err error
	if template, err = testkit.NewTemplate(context.Background(), taskdb.Migrations()); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func seed(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO users (id, email, handle) VALUES (1, 'ada@example.com', 'ada'), (2, 'bo@example.com', 'bo'), (3, 'cy@example.com', 'cy')`,
		`INSERT INTO boards (id, owner_id, name) VALUES (1, 1, 'Launch week')`,
		`INSERT INTO tasks (board_id, assignee_id, title, position) VALUES
			(1, 2, 'Write ADR', 1), (1, 2, 'Ship runtime', 2), (1, 1, 'Bench router', 3)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// kit is the TaskFlow app under test with the services of its profile.
// Its testkit fields hold the services the app runs on, so the tests read
// sent mail and stored sessions the same way in every profile.
type kit struct {
	*testkit.TK
	signIn func(t *testing.T, user int64) string
}

// newKit is the TaskFlow app on testkit's fakes, the database, clock,
// sessions, queue, broker, and mailer, with p's swaps applied.
func newKit(t *testing.T, p profile, liveOpts ...live.Option) *kit {
	t.Helper()
	tk := &kit{TK: testkit.New(t, testkit.WithTemplate(template))}
	seed(t, tk.DB.DB)
	tk.signIn = func(t *testing.T, user int64) string {
		t.Helper()
		rec := httptest.NewRecorder()
		if err := tk.App.Auth().(*policy.Authenticator).Login(rec, httptest.NewRequest(http.MethodGet, "/", nil), user); err != nil {
			t.Fatal(err)
		}
		return onlyCookie(t, rec.Result())
	}
	d := app.Deps{
		DB: tk.DB.DB, Sessions: tk.Sessions, Queue: tk.Quiver, PubSub: tk.PubSub, Mailer: tk.Mail,
		Storage: tk.Storage, Cache: tk.Cache, Now: tk.Clock.Now,
		Secret: []byte(secret), InsecureCookie: true, Live: liveOpts,
	}
	if p.swap != nil {
		p.swap(t, tk, &d)
	}
	a, err := app.New(d)
	if err != nil {
		t.Fatal(err)
	}
	tk.App = a
	return tk
}

func onlyCookie(t *testing.T, res *http.Response) string {
	t.Helper()
	c := res.Cookies()
	if len(c) != 1 {
		t.Fatalf("login set %d cookies", len(c))
	}
	return c[0].Name + "=" + c[0].Value
}

// cookie signs user in the way a login page does and returns the Cookie
// header of the next request.
func cookie(t *testing.T, tk *kit, user int64) testkit.LiveOption {
	t.Helper()
	return testkit.WithHeader("Cookie", cookieValue(t, tk, user))
}

func cookieValue(t *testing.T, tk *kit, user int64) string {
	t.Helper()
	return tk.signIn(t, user)
}

// bearer makes an API token for user: a session the Authorization header
// names.
func bearer(t *testing.T, tk *kit, user int64) string {
	t.Helper()
	id, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	subject, _ := json.Marshal(user)
	err = tk.Sessions.Save(context.Background(), auth.Session{ID: id, Subject: string(subject), ExpiresAt: tk.Clock.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + id
}

func count(t *testing.T, tk *kit, query string, args ...any) (n int) {
	t.Helper()
	if err := tk.DB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBoardRendersWithIconsImagesAndAssets(t *testing.T) {
	eachProfile(t, testBoardRendersWithIconsImagesAndAssets)
}

func testBoardRendersWithIconsImagesAndAssets(t *testing.T, p profile) {
	tk := newKit(t, p)
	s := tk.Live("/boards/1", cookie(t, tk, ada))

	s.Expect().Text("Launch week")
	s.Expect().Text("0 of 3 done")
	s.Expect().Text("Write ADR")
	s.Expect().Text("Ship runtime")
	s.Expect().Text("Bench router")
	s.Expect().Text("@bo")
	s.Expect().Text("New task")

	html := s.HTML()
	for _, want := range []string{"<svg ", `aria-hidden="true"`, "<img ", `srcset="` + p.assetOrigin + `/assets/gen/logo-32.`, `alt="TaskFlow"`, "<dialog", "<form"} {
		if !strings.Contains(html, want) {
			t.Errorf("the board markup lacks %q:\n%s", want, html)
		}
	}

	dead := s.DeadRender()
	m := regexp.MustCompile(`<link rel="stylesheet" href="` + regexp.QuoteMeta(p.assetOrigin) + `(/assets/app\.[0-9a-f]+\.css)">`).FindStringSubmatch(dead)
	if m == nil {
		t.Fatalf("the page does not link the fingerprinted stylesheet:\n%s", dead)
	}
	css := tk.Get(m[1]).RequireStatus(http.StatusOK)
	if ct := css.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") || !strings.Contains(css.Text(), ".board") {
		t.Errorf("stylesheet: content type %q, body %.40q", ct, css.Text())
	}
	src := regexp.MustCompile(`src="` + regexp.QuoteMeta(p.assetOrigin) + `(/assets/gen/logo-64\.[0-9a-f]+\.png)"`).FindStringSubmatch(html)
	if src == nil {
		t.Fatalf("no 64px logo variant in:\n%s", html)
	}
	if got := tk.Get(src[1]).RequireStatus(http.StatusOK).Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("logo variant: content type %q", got)
	}
	if tk.Get("/healthz").RequireStatus(http.StatusOK).Text() == "" {
		t.Error("/healthz answered nothing")
	}
}

func TestTogglingATaskSendsATinyDiff(t *testing.T) { eachProfile(t, testTogglingATaskSendsATinyDiff) }

func testTogglingATaskSendsATinyDiff(t *testing.T, p profile) {
	tk := newKit(t, p)
	s := tk.Live("/boards/1", cookie(t, tk, ada))

	s.Click("text=Write ADR")
	s.Expect().Text("1 of 3 done")
	s.Expect().HTML(`class="done"`)
	// The last frame may be this tab's own echo of its change, an empty diff;
	// the row patch itself is measured on the other tab in TestTwoTabsFollowEachOther.
	d := s.LastDiff()
	t.Logf("last diff, %d bytes: %s", d.Len(), d.Bytes())
	d.BytesAtMost(128)

	if n := count(t, tk, `SELECT count(*) FROM tasks WHERE done = 1 AND seq = 1 AND title = 'Write ADR'`); n != 1 {
		t.Errorf("the toggle was not stored, %d rows", n)
	}
	s.Click("text=Write ADR")
	s.Expect().Text("0 of 3 done")
	s.LastDiff().BytesAtMost(128)
	if n := count(t, tk, `SELECT count(*) FROM tasks WHERE done = 0 AND seq = 2`); n != 1 {
		t.Errorf("the second toggle was not stored, %d rows", n)
	}
}

func TestOptimisticAddParsesTheQuickLine(t *testing.T) {
	eachProfile(t, testOptimisticAddParsesTheQuickLine)
}

func testOptimisticAddParsesTheQuickLine(t *testing.T, p profile) {
	tk := newKit(t, p)
	s := tk.Live("/boards/1", cookie(t, tk, ada))

	s.Fill("title", "Fix login @bo #bug due:fri")
	s.Submit("form", nil)
	s.Expect().Text("Fix login")
	s.Expect().Text("0 of 4 done")
	if e := s.LastError(); e != nil {
		t.Fatalf("add failed: %v", e)
	}
	s.LastDiff().BytesAtMost(512)
	var assignee, due string
	if err := tk.DB.QueryRow(`SELECT u.handle, t.due_on FROM tasks t JOIN users u ON u.id = t.assignee_id WHERE t.title = 'Fix login'`).Scan(&assignee, &due); err != nil {
		t.Fatalf("the new task: %v", err)
	}
	if assignee != "bo" || due != "2026-01-02" {
		t.Errorf("assignee %q, due %q; want bo, 2026-01-02", assignee, due)
	}
	s.Expect().Text("@bo")
	s.Expect().Text("2026-01-02")
	// The form is ready for the next task: saving is off, and the draft and the dialog are cleared.
	s.Expect().Signal("0", false)
	s.Expect().Signal("1", false)
	s.Expect().Signal("2", "")

	for name, title := range map[string]string{
		"an empty title":                 "",
		"only words the parser consumes": "@bo #bug due:fri",
		"a title over 200 characters":    strings.Repeat("x", 201),
	} {
		before := count(t, tk, `SELECT count(*) FROM tasks`)
		s.Submit("form", map[string]string{"title": title})
		if e := s.LastError(); e == nil || e.Code != "W6010" || e.Field != "title" {
			t.Errorf("%s: LastError = %v, want W6010 on title", name, e)
		}
		s.Expect().Signal("1", false)
		s.Expect().Text("0 of 4 done")
		if n := count(t, tk, `SELECT count(*) FROM tasks`); n != before {
			t.Errorf("%s: a task was added (%d -> %d)", name, before, n)
		}
	}
}

func TestPermissionsOfTheBoardPage(t *testing.T) { eachProfile(t, testPermissionsOfTheBoardPage) }

func testPermissionsOfTheBoardPage(t *testing.T, p profile) {
	tk := newKit(t, p)

	tk.Get("/boards/1").RequireStatus(http.StatusUnauthorized)
	tk.Get("/boards/1", "Cookie", "fletch_session=forged").RequireStatus(http.StatusUnauthorized)
	tk.Get("/boards/1", "Authorization", bearer(t, tk, cy)).RequireStatus(http.StatusForbidden)
	tk.Get("/boards/99", "Authorization", bearer(t, tk, ada)).RequireStatus(http.StatusForbidden)
	tk.Get("/boards/1", "Authorization", bearer(t, tk, ada)).RequireStatus(http.StatusOK)

	// An assignee sees the board and toggles their own task, but does not add tasks.
	s := tk.Live("/boards/1", cookie(t, tk, bo))
	s.Click("text=Write ADR")
	s.Expect().Text("1 of 3 done")
	if s.LastError() != nil {
		t.Fatalf("the assignee could not toggle: %v", s.LastError())
	}
	s.Submit("form", map[string]string{"title": "Sneaky task"})
	s.Expect().Error("W6005")
	if n := count(t, tk, `SELECT count(*) FROM tasks`); n != 3 {
		t.Errorf("an assignee added a task: %d tasks", n)
	}
	// ...and not a task that is someone else's.
	s.Click("text=Bench router")
	s.Expect().Error("W6005")
	if n := count(t, tk, `SELECT count(*) FROM tasks WHERE done = 1`); n != 1 {
		t.Errorf("%d tasks done, want only the assignee's own", n)
	}
}

func TestTwoTabsFollowEachOther(t *testing.T) { eachProfile(t, testTwoTabsFollowEachOther) }

func testTwoTabsFollowEachOther(t *testing.T, p profile) {
	tk := newKit(t, p)
	s1 := tk.Live("/boards/1", cookie(t, tk, ada))
	s2 := tk.Live("/boards/1", cookie(t, tk, bo))

	s1.Click("text=Ship runtime")
	s2.Expect().Text("1 of 3 done")
	s2.Expect().HTML(`class="done"`)
	d := s2.LastDiff()
	t.Logf("pushed toggle diff, %d bytes: %s", d.Len(), d.Bytes())
	d.BytesAtMost(128)
	if !strings.Contains(string(d.Bytes()), `"done"`) || strings.Contains(string(d.Bytes()), "Write ADR") {
		t.Errorf("the diff is not a patch of the changed row: %s", d.Bytes())
	}

	s1.Fill("title", "Review PR @ada")
	s1.Submit("form", nil)
	s2.Expect().Text("Review PR")
	s2.Expect().Text("1 of 4 done")

	s2.Click("text=Ship runtime")
	s1.Expect().Text("0 of 4 done")

	// The JSON API publishes on the same topic.
	res := tk.PostJSON("/api/v1/boards/1/tasks", map[string]string{"title": "From the API"}, "Authorization", bearer(t, tk, ada))
	res.RequireStatus(http.StatusOK)
	s1.Expect().Text("From the API")
	s2.Expect().Text("0 of 5 done")

	// Another board's changes are not shown.
	if _, err := tk.DB.Exec(`INSERT INTO boards (id, owner_id, name) VALUES (2, 1, 'Elsewhere')`); err != nil {
		t.Fatal(err)
	}
	tk.PostJSON("/api/v1/boards/2/tasks", map[string]string{"title": "Not here"}, "Authorization", bearer(t, tk, ada)).RequireStatus(http.StatusOK)
	s1.Click("text=Write ADR")
	s2.Expect().Text("1 of 5 done")
	s2.Expect().NoText("Not here")
}

func TestReconnectReplaysWhatWasMissed(t *testing.T) {
	eachProfile(t, testReconnectReplaysWhatWasMissed)
}

func testReconnectReplaysWhatWasMissed(t *testing.T, p profile) {
	tk := newKit(t, p, live.WithGrace(time.Minute), live.WithReplay(16))
	s1 := tk.Live("/boards/1", cookie(t, tk, ada))
	s2 := tk.Live("/boards/1", cookie(t, tk, bo))

	s1.Disconnect()
	s2.Click("text=Write ADR")
	s2.Expect().Text("1 of 3 done")
	time.Sleep(50 * time.Millisecond) // the detached session takes the push into its replay ring

	before := s1.Seq()
	s1.Rejoin()
	if s1.Recovery() != "replay" || s1.Seq() <= before {
		t.Fatalf("recovery = %q, seq %d -> %d", s1.Recovery(), before, s1.Seq())
	}
	s1.Expect().Text("1 of 3 done")
	s1.Expect().NoText("Reconnected")

	s1.Click("text=Ship runtime")
	s2.Expect().Text("2 of 3 done")
}

func TestExpiredSessionRemountsAndRecovers(t *testing.T) {
	eachProfile(t, testExpiredSessionRemountsAndRecovers)
}

func testExpiredSessionRemountsAndRecovers(t *testing.T, p profile) {
	tk := newKit(t, p, live.WithGrace(20*time.Millisecond))
	s1 := tk.Live("/boards/1", cookie(t, tk, ada))
	s2 := tk.Live("/boards/1", cookie(t, tk, bo))
	s1.Expect().NoText("Reconnected")

	s1.Disconnect()
	s2.Click("text=Write ADR")
	s2.Expect().Text("1 of 3 done")
	time.Sleep(200 * time.Millisecond) // past the grace

	s1.Rejoin()
	if s1.Recovery() != "remount" {
		t.Fatalf("recovery = %q, want remount", s1.Recovery())
	}
	s1.Expect().Text("Reconnected. Showing the latest tasks.")
	s1.Expect().Text("1 of 3 done")
	s1.Click("text=Ship runtime")
	s2.Expect().Text("2 of 3 done")
}

func TestDailyDigestEmailsEachAssignee(t *testing.T) {
	eachProfile(t, testDailyDigestEmailsEachAssignee)
}

func testDailyDigestEmailsEachAssignee(t *testing.T, p profile) {
	tk := newKit(t, p)
	ctx := context.Background()
	if _, err := tk.DB.Exec(`UPDATE tasks SET due_on = '2026-01-05' WHERE title = 'Write ADR'`); err != nil {
		t.Fatal(err)
	}

	tk.Jobs.RunDue(ctx)
	tk.Clock.Advance(7*time.Hour + 59*time.Minute)
	tk.Jobs.RunDue(ctx)
	if n := len(tk.Mail.Messages()); n != 0 {
		t.Fatalf("%d emails before 08:00", n)
	}

	tk.Clock.Advance(time.Minute)
	if n := tk.Jobs.RunDue(ctx); n < 3 {
		t.Errorf("RunDue ran %d jobs, want the schedule and two digests", n)
	}
	msgs := tk.Mail.Messages()
	if len(msgs) != 2 {
		t.Fatalf("%d emails, want one for bo and one for ada: %+v", len(msgs), msgs)
	}
	byTo := map[string]string{}
	for _, m := range msgs {
		if m.From != "taskflow@example.com" || len(m.To) != 1 {
			t.Errorf("message %+v", m)
		}
		byTo[m.To[0]] = m.Subject + "\n" + m.Text
	}
	if got := byTo["bo@example.com"]; !strings.Contains(got, "Your 2 open tasks") || !strings.Contains(got, "Write ADR (due 2026-01-05)") || !strings.Contains(got, "Ship runtime") {
		t.Errorf("bo's digest:\n%s", got)
	}
	if got := byTo["ada@example.com"]; !strings.Contains(got, "Your 1 open tasks") || !strings.Contains(got, "Bench router") {
		t.Errorf("ada's digest:\n%s", got)
	}

	// A done task stays out of the next digest, and one run sends one email per user.
	if _, err := tk.DB.Exec(`UPDATE tasks SET done = 1 WHERE assignee_id = 1`); err != nil {
		t.Fatal(err)
	}
	tk.Mail.Reset()
	tk.Jobs.RunDue(ctx)
	tk.Clock.Advance(24 * time.Hour)
	tk.Jobs.RunDue(ctx)
	if msgs := tk.Mail.Messages(); len(msgs) != 1 || msgs[0].To[0] != "bo@example.com" {
		t.Errorf("next day's emails: %+v", msgs)
	}
}

type taskJSON = api.TaskDTO

func TestJSONAPI(t *testing.T) { eachProfile(t, testJSONAPI) }

func testJSONAPI(t *testing.T, p profile) {
	tk := newKit(t, p)
	const path = "/api/v1/boards/1/tasks"
	owner := []string{"Authorization", bearer(t, tk, ada)}
	assignee := []string{"Authorization", bearer(t, tk, bo)}
	stranger := []string{"Authorization", bearer(t, tk, cy)}

	var list []taskJSON
	tk.Get(path, owner...).RequireStatus(http.StatusOK).JSON(&list)
	if len(list) != 3 || list[0].Title != "Write ADR" || list[0].Assignee != "bo" || list[0].BoardID != 1 || list[0].Done {
		t.Errorf("list = %+v", list)
	}
	tk.Get(path+"?status=done", owner...).RequireStatus(http.StatusOK).JSON(&list)
	if len(list) != 0 {
		t.Errorf("done tasks = %+v", list)
	}
	tk.Get(path+"?status=open", assignee...).RequireStatus(http.StatusOK).JSON(&list)
	if len(list) != 3 {
		t.Errorf("open tasks for the assignee = %+v", list)
	}

	tk.Get(path, "Cookie", cookieValue(t, tk, ada)).RequireStatus(http.StatusOK)
	tk.Get(path).RequireStatus(http.StatusUnauthorized)
	tk.Get(path, "Authorization", "Bearer nonsense").RequireStatus(http.StatusUnauthorized)
	tk.Get(path, "Authorization", "Basic abc").RequireStatus(http.StatusUnauthorized)
	tk.Get(path, stranger...).RequireStatus(http.StatusForbidden)
	tk.Get("/api/v1/boards/99/tasks", owner...).RequireStatus(http.StatusForbidden)

	// Validation answers before authorization does.
	tk.Get(path+"?status=bogus", owner...).RequireStatus(http.StatusBadRequest)
	tk.Get(path + "?status=bogus").RequireStatus(http.StatusBadRequest)
	tk.Get("/api/v1/boards/nope/tasks", owner...).RequireStatus(http.StatusBadRequest)

	var created taskJSON
	tk.PostJSON(path, map[string]string{"title": "Ship API @bo due:tomorrow"}, owner...).RequireStatus(http.StatusOK).JSON(&created)
	if created.Title != "Ship API" || created.Assignee != "bo" || created.DueOn != "2026-01-02" || created.ID == 0 || created.Done {
		t.Errorf("created = %+v", created)
	}
	tk.PostJSON(path, map[string]string{"title": "x"}).RequireStatus(http.StatusUnauthorized)
	tk.PostJSON(path, map[string]string{"title": "x"}, assignee...).RequireStatus(http.StatusForbidden)
	tk.PostJSON(path, map[string]string{"title": "x"}, stranger...).RequireStatus(http.StatusForbidden)
	tk.PostJSON(path, map[string]string{"title": ""}, owner...).RequireStatus(http.StatusBadRequest)
	tk.PostJSON(path, map[string]string{"title": strings.Repeat("x", 201)}, owner...).RequireStatus(http.StatusBadRequest)
	tk.PostJSON(path, map[string]string{"title": "@bo #tag"}, owner...).RequireStatus(http.StatusBadRequest)
	tk.PostJSON(path, "not an object", owner...).RequireStatus(http.StatusBadRequest)
	if n := count(t, tk, `SELECT count(*) FROM tasks`); n != 4 {
		t.Errorf("%d tasks, want 3 and the one created", n)
	}
	// The id in the body cannot move the task to another board.
	tk.PostJSON(path, map[string]any{"title": "Stays here", "id": 2}, owner...).RequireStatus(http.StatusOK)
	if n := count(t, tk, `SELECT count(*) FROM tasks WHERE title = 'Stays here' AND board_id = 1`); n != 1 {
		t.Error("the body changed the board of the task")
	}
}

func TestInspectReportsTheWholeApp(t *testing.T) { eachProfile(t, testInspectReportsTheWholeApp) }

func testInspectReportsTheWholeApp(t *testing.T, p profile) {
	tk := newKit(t, p)
	rep := tk.App.Inspect()

	for _, name := range []string{"assets", "images", "storage", "cache", "quiver", "sessions", "auth", "pubsub", "mailer"} {
		if rep.Subsystems[name].Provider == "" {
			t.Errorf("subsystem %q is missing: %+v", name, rep.Subsystems)
		}
	}
	if len(rep.Subsystems) != 9 {
		t.Errorf("%d subsystems, want 9", len(rep.Subsystems))
	}
	if got := rep.Subsystems["auth"]; got.Provider != p.auth || got.Settings[p.authSecret] != "[redacted]" {
		t.Errorf("auth = %+v", got)
	}
	for name, want := range p.providers {
		if got := rep.Subsystems[name].Provider; got != want {
			t.Errorf("subsystem %q: provider %q, want %q", name, got, want)
		}
	}
	if rep.Assets == nil || rep.Assets.Manifest.Entries < 4 {
		t.Errorf("assets = %+v", rep.Assets)
	}
	var presets []string
	for _, preset := range rep.Images.Presets {
		presets = append(presets, preset.Name)
	}
	if strings.Join(presets, ",") != "avatar,card,hero" {
		t.Errorf("image presets = %v", presets)
	}
	var tags []string
	for _, e := range rep.Elements {
		tags = append(tags, e.Tag)
	}
	if strings.Join(tags, ",") != "f:icon,f:img" {
		t.Errorf("elements = %v", tags)
	}

	var flag bytes.Buffer
	if !tk.App.HandleInspectFlag([]string{"--fletch-inspect"}, &flag) {
		t.Fatal("--fletch-inspect was not handled")
	}
	routes := map[string]bool{}
	for _, r := range tk.App.Registry().Routes() {
		routes[r.Method+" "+r.Pattern] = true
	}
	for _, want := range []string{"GET /healthz", "GET /api/v1/boards/{id}/tasks", "POST /api/v1/boards/{id}/tasks", "GET /boards/{id}"} {
		if !routes[want] {
			t.Errorf("route %q is not registered: %v", want, routes)
		}
	}

	all, _ := json.Marshal(rep)
	all = append(all, flag.Bytes()...)
	for _, leak := range append([]string{secret, "tok-", "Bearer"}, p.secrets...) {
		if bytes.Contains(all, []byte(leak)) {
			t.Errorf("the inspect output contains %q", leak)
		}
	}
}

func TestValidSubmitClosesTheDialogAndInvalidKeepsItOpen(t *testing.T) {
	eachProfile(t, testValidSubmitClosesTheDialogAndInvalidKeepsItOpen)
}

func testValidSubmitClosesTheDialogAndInvalidKeepsItOpen(t *testing.T, p profile) {
	tk := newKit(t, p)
	s := tk.Live("/boards/1", cookie(t, tk, ada))

	// What the page script does on "New task" and on submit.
	s.SetSignal("0", true)
	s.SetSignal("2", "@bo #bug due:fri")
	s.SetSignal("1", true)
	s.Submit("form", map[string]string{"title": "@bo #bug due:fri"})
	if e := s.LastError(); e == nil || e.Field != "title" {
		t.Fatalf("only words the parser consumes: LastError = %v, want a title error", e)
	}
	s.Expect().Signal("1", false)
	s.Expect().Signal("0", true)
	s.Expect().Signal("2", "@bo #bug due:fri")

	s.SetSignal("2", "Fix login")
	s.SetSignal("1", true)
	s.Submit("form", map[string]string{"title": "Fix login"})
	if e := s.LastError(); e != nil {
		t.Fatalf("valid submit failed: %v", e)
	}
	s.Expect().Text("Fix login")
	s.Expect().Signal("0", false)
	s.Expect().Signal("1", false)
	s.Expect().Signal("2", "")
}

// TestFirstValidSubmitClosesTheDialog: on a fresh board "New task" opens the
// dialog with a local op the server never hears of, so the first submit must
// still end with the dialog closed.
func TestFirstValidSubmitClosesTheDialog(t *testing.T) {
	eachProfile(t, testFirstValidSubmitClosesTheDialog)
}

func testFirstValidSubmitClosesTheDialog(t *testing.T, p profile) {
	tk := newKit(t, p)
	s := tk.Live("/boards/1", cookie(t, tk, ada))
	s.Expect().Signal("0", false)

	s.SetSignal("0", true)
	s.SetSignal("1", true)
	s.SetSignal("2", "Fix login")
	s.Submit("form", map[string]string{"title": "Fix login"})
	if e := s.LastError(); e != nil {
		t.Fatalf("valid submit failed: %v", e)
	}
	s.Expect().Text("Fix login")
	s.Expect().Signal("0", false)
	s.Expect().Signal("1", false)
	s.Expect().Signal("2", "")
}
