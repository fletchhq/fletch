package ailive_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	ailive "github.com/fletchhq/fletch/ai/live"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
)

const nonce = "n0nce"

type page struct {
	t   *testing.T
	srv *httptest.Server
}

func newPage(t *testing.T, a *agent.Agent, opts ...ailive.Option) *page {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/chat", live.New(ailive.New(a, opts...), live.WithNonce(func(*http.Request) string { return nonce })))
	mux.Handle(client.Path(), client.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &page{t: t, srv: srv}
}

var (
	sidRE    = regexp.MustCompile(`data-f-sid="([^"]+)"`)
	fpRE     = regexp.MustCompile(`data-f-fp="([^"]+)"`)
	submitRE = regexp.MustCompile(`<form class="(ai-[a-z]+)"[^>]*data-f-submit="([^"]+)"`)
)

type view struct {
	body, sid, fp string
	submit        map[string][]string
}

func (p *page) get(query string, header http.Header) view {
	p.t.Helper()
	req, _ := http.NewRequest("GET", p.srv.URL+"/chat"+query, nil)
	req.Header = header
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	body := string(b)
	if res.StatusCode != 200 || sidRE.FindStringSubmatch(body) == nil {
		p.t.Fatalf("dead render %d:\n%s", res.StatusCode, body)
	}
	v := view{body: body, sid: sidRE.FindStringSubmatch(body)[1], fp: fpRE.FindStringSubmatch(body)[1], submit: map[string][]string{}}
	for _, m := range submitRE.FindAllStringSubmatch(body, -1) {
		v.submit[m[1]] = append(v.submit[m[1]], m[2])
	}
	return v
}

type conn struct {
	t   *testing.T
	ws  *websocket.Conn
	ref int
}

func (p *page) join(v view, header http.Header) *conn {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(p.srv.URL, "http")+"/chat", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = ws.CloseNow() })
	c := &conn{t: p.t, ws: ws}
	c.send(map[string]any{"t": "join", "sid": v.sid, "fp": v.fp})
	c.recv()
	return c
}

func (c *conn) send(v any) {
	c.t.Helper()
	b, _ := json.Marshal(v)
	if err := c.ws.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

func (c *conn) submit(handler string, form map[string]any) {
	c.t.Helper()
	c.ref++
	c.send(map[string]any{"t": "evt", "ref": c.ref, "h": handler, "form": form})
}

func (c *conn) recv() string {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.ws.Read(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

// until reads frames until one contains want, and returns them all.
func (c *conn) until(want string) []string {
	c.t.Helper()
	var frames []string
	for {
		f := c.recv()
		frames = append(frames, f)
		if strings.Contains(f, want) {
			return frames
		}
		if len(frames) > 200 {
			c.t.Fatalf("no frame with %q in:\n%s", want, strings.Join(frames, "\n"))
		}
	}
}

func deltaFrames(frames []string) (n int, text string) {
	for _, f := range frames {
		var fr struct {
			E [][]json.RawMessage `json:"e"`
		}
		_ = json.Unmarshal([]byte(f), &fr)
		for _, e := range fr.E {
			var name string
			_ = json.Unmarshal(e[0], &name)
			if name != "ai:delta" {
				continue
			}
			var p struct{ Text string }
			_ = json.Unmarshal(e[1], &p)
			n++
			text += p.Text
		}
	}
	return n, text
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWorkerTurnStreamsIntoAnotherNodesSession: node A only serves the
// page and enqueues turns; node B, a separate agent instance sharing the
// tables, queue, and PubSub broker, runs the turn. Its deltas reach the
// session on node A over PubSub, batched into frames.
func TestWorkerTurnStreamsIntoAnotherNodesSession(t *testing.T) {
	ctx := context.Background()
	store := agent.MemoryStore()
	broker := pubsub.Memory()
	q := quiver.Memory()
	answer := "Hello from the worker node, streamed one word at a time."

	worker, err := agent.New("assistant", aitest.NewModel(aitest.Text(answer)), agent.WithStore(store), agent.WithEvents(broker))
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.Register(q, worker); err != nil {
		t.Fatal(err)
	}
	webModel := aitest.Fail(errors.New("the web node must not call the model"))
	// The web node sees the shared tables but not the event log, so the
	// answer can reach it only over PubSub.
	web, err := agent.New("assistant", webModel, agent.WithStore(struct{ agent.ThreadStore }{store}), agent.WithEvents(broker))
	if err != nil {
		t.Fatal(err)
	}
	p := newPage(t, web, ailive.WithStart(func(ctx context.Context, thread string, in ai.Message) (agent.TurnID, error) {
		return web.Enqueue(ctx, q, thread, in)
	}))

	v := p.get("?thread=th_x", nil)
	c := p.join(v, nil)
	c.submit(v.submit["ai-compose"][0], map[string]any{"thread": "th_x", "message": "say hello"})
	c.until(`ai-streaming`)

	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	frames := c.until(`"0":"` + answer + `"`)
	n, text := deltaFrames(frames)
	words := len(strings.Fields(answer))
	if text != answer || n == 0 || n >= words {
		t.Fatalf("%d ai:delta pushes for %d words carried %q", n, words, text)
	}
	if len(webModel.Requests()) != 0 {
		t.Fatal("the web node called the model")
	}
	if msgs, _ := store.Messages(ctx, "th_x", agent.Page{}); len(msgs) != 2 || msgs[1].Message.Text() != answer {
		t.Fatalf("thread = %+v", msgs)
	}
}

// TestApproveAfterReload: the turn pauses for approval, the page reloads
// and shows the card from the store, an unauthorized session is refused,
// and an authorized one approves and sees the answer.
func TestApproveAfterReload(t *testing.T) {
	var paid atomic.Int64
	pay := ai.NewTool("pay", "", func(context.Context, struct {
		Amount int `json:"amount"`
	}) (string, error) {
		paid.Add(1)
		return "paid", nil
	}, ai.RequireApproval())
	store := agent.MemoryStore()
	a, err := agent.New("assistant", aitest.NewModel(aitest.CallTool("pay", `{"amount":5}`), aitest.Text("Paid five.")), agent.WithStore(store), agent.WithTools(pay))
	if err != nil {
		t.Fatal(err)
	}
	p := newPage(t, a,
		ailive.WithAuthorize(func(r *http.Request, _ *agent.Approval) error {
			if r.Header.Get("X-User") != "boss" {
				return errors.New("only the boss approves")
			}
			return nil
		}),
		ailive.WithActor(func(r *http.Request) string { return r.Header.Get("X-User") }))

	v := p.get("?thread=th_a", nil)
	c := p.join(v, nil)
	c.submit(v.submit["ai-compose"][0], map[string]any{"thread": "th_a", "message": "pay 5"})
	c.until(`ai-approval`)
	waitFor(t, "a pending approval", func() bool {
		pending, _ := store.PendingApprovals(context.Background(), "th_a")
		return len(pending) == 1
	})

	v = p.get("?thread=th_a", nil)
	if !strings.Contains(v.body, `aria-label="Approve pay"`) || !strings.Contains(v.body, `<pre class="ai-approval-args"><!--f2-->{&#34;amount&#34;:5}`) || len(v.submit["ai-decide"]) != 2 {
		t.Fatalf("reloaded page lacks the approval card:\n%s", v.body)
	}
	pending, _ := store.PendingApprovals(context.Background(), "th_a")
	id := pending[0].ID

	c = p.join(v, nil)
	c.submit(v.submit["ai-decide"][0], map[string]any{"id": id})
	if f := c.recv(); !strings.Contains(f, `"err"`) {
		t.Fatalf("unauthorized approve answered %s", f)
	}
	if pending, _ := store.PendingApprovals(context.Background(), "th_a"); len(pending) != 1 || paid.Load() != 0 {
		t.Fatal("an unauthorized session decided the approval")
	}

	boss := http.Header{"X-User": {"boss"}}
	v = p.get("?thread=th_a", boss)
	c = p.join(v, boss)
	c.submit(v.submit["ai-decide"][0], map[string]any{"id": id})
	c.until(`Paid five.`)
	ap, _ := store.Approval(context.Background(), id)
	if paid.Load() != 1 || ap.Status != agent.ApprovalApproved || ap.Actor != "boss" {
		t.Fatalf("pay ran %d times; approval %+v", paid.Load(), ap)
	}
}

// TestReloadMidStreamRecoversFromEventLog: a page opened while a turn is
// still streaming shows the text so far from the event log, then follows
// the rest.
func TestReloadMidStreamRecoversFromEventLog(t *testing.T) {
	ctx := context.Background()
	store := agent.MemoryStore()
	a, err := agent.New("assistant", aitest.NewModel(), agent.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := a.Begin(ctx, "th_r", ai.User("greet me"))
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := store.Turn(ctx, turn)
	tr.Status = agent.StatusRunning
	if err := store.SaveTurn(ctx, tr); err != nil {
		t.Fatal(err)
	}
	_ = store.AppendEvent(ctx, turn, 1, ai.TextDelta{Text: "Hello "})
	_ = store.AppendEvent(ctx, turn, 2, ai.TextDelta{Text: "wor"})

	p := newPage(t, a)
	v := p.get("?thread=th_r", nil)
	if !strings.Contains(v.body, `<li class="ai-streaming">`) || !strings.Contains(v.body, `Hello wor`) {
		t.Fatalf("page does not show the partial answer:\n%s", v.body)
	}
	c := p.join(v, nil)

	_ = store.AppendEvent(ctx, turn, 3, ai.TextDelta{Text: "ld"})
	c.until(`"ai:delta",{"seq":3,"text":"ld"`)
	msg := ai.Assistant("Hello world")
	_ = store.AppendMessages(ctx, "th_r", turn, agent.StoredMessage{Message: msg})
	_ = store.AppendEvent(ctx, turn, 4, ai.StepFinish{Step: ai.StepResult{Message: msg}})
	tr, _ = store.Turn(ctx, turn)
	tr.Status = agent.StatusCompleted
	_ = store.SaveTurn(ctx, tr)
	frames := c.until(`Hello world`)
	if last := frames[len(frames)-1]; strings.Contains(last, "ai-streaming\"") {
		t.Fatalf("still streaming after the turn completed: %s", last)
	}
}

var (
	scriptRE  = regexp.MustCompile(`<script[^>]*>`)
	tagRE     = regexp.MustCompile(`<[a-zA-Z][^>]*>`)
	inlineRE  = regexp.MustCompile(`\s(on[a-z]+|style)=`)
	jsSchemes = regexp.MustCompile(`(?i)javascript:`)
)

// TestStrictCSP: the page needs neither 'unsafe-inline' nor 'unsafe-eval':
// every script carries the nonce, no element has an inline handler or
// style, and the package ships no code that injects HTML or evaluates
// strings.
func TestStrictCSP(t *testing.T) {
	store := agent.MemoryStore()
	a, _ := agent.New("assistant", aitest.NewModel(), agent.WithStore(store))
	ctx := context.Background()
	turn, _ := a.Begin(ctx, "th_c", ai.User(`<img src=x onerror="alert(1)"> "quoted" <script>alert(2)</script>`))
	tr, _ := store.Turn(ctx, turn)
	tr.Status = agent.StatusAwaitingApproval
	tr.Approvals = []agent.Approval{{ID: agent.ApprovalID(turn, "c1"), Turn: turn, ThreadID: "th_c", CallID: "c1", Tool: "pay", Args: json.RawMessage(`{"note":"<b onmouseover=x>"}`)}}
	_ = store.SaveTurn(ctx, tr)
	p := newPage(t, a, ailive.WithAuthorize(func(*http.Request, *agent.Approval) error { return nil }))
	v := p.get("?thread=th_c", nil)
	for _, tag := range scriptRE.FindAllString(v.body, -1) {
		if !strings.Contains(tag, `nonce="`+nonce+`"`) {
			t.Errorf("script without the nonce: %s", tag)
		}
	}
	for _, tag := range tagRE.FindAllString(v.body, -1) {
		if m := inlineRE.FindString(tag); m != "" {
			t.Errorf("inline handler or style %q in %s", m, tag)
		}
	}
	if jsSchemes.MatchString(v.body) {
		t.Errorf("javascript: URL in:\n%s", v.body)
	}
	if !strings.Contains(v.body, `&lt;script&gt;alert(2)&lt;/script&gt;`) || !strings.Contains(v.body, `&lt;b onmouseover=x&gt;`) {
		t.Errorf("user and tool text is not escaped:\n%s", v.body)
	}
	files, _ := filepath.Glob("*")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || !(strings.HasSuffix(f, ".go") || strings.HasSuffix(f, ".crest")) {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, bad := range []string{"innerHTML", "outerHTML", "eval(", "new Function", "<script", " style="} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s contains %q", f, bad)
			}
		}
	}
}

func recoverFrame(t *testing.T, p *page, user, thread string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := http.Header{"X-User": {user}}
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(p.srv.URL, "http")+"/chat", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	c := &conn{t: t, ws: ws}
	c.send(map[string]any{"t": "join", "sid": "expired-sid", "fp": "x", "form": map[string]any{"thread": thread}})
	return c.recv()
}

func secretAgent(t *testing.T) *agent.Agent {
	t.Helper()
	ctx := context.Background()
	store := agent.MemoryStore()
	a, err := agent.New("assistant", aitest.NewModel(), agent.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Begin(ctx, "alice_secret_thread", ai.User("ALICE-SECRET-TEXT")); err != nil {
		t.Fatal(err)
	}
	return a
}

// TestRecoverRefusesUnauthorizedThread: a client-supplied thread in a
// recovery join must not bypass WithThread.
func TestRecoverRefusesUnauthorizedThread(t *testing.T) {
	p := newPage(t, secretAgent(t), ailive.WithThread(func(r *http.Request) string {
		if r.Header.Get("X-User") == "alice" {
			return "alice_secret_thread"
		}
		return ""
	}))
	if f := recoverFrame(t, p, "bob", "alice_secret_thread"); strings.Contains(f, "ALICE-SECRET-TEXT") || strings.Contains(f, "alice_secret_thread") {
		t.Fatalf("bob recovered alice's thread:\n%s", f)
	}
	if f := recoverFrame(t, p, "alice", "alice_secret_thread"); !strings.Contains(f, "ALICE-SECRET-TEXT") {
		t.Fatalf("alice lost her thread:\n%s", f)
	}
}

func TestRecoverWithThreadAccess(t *testing.T) {
	p := newPage(t, secretAgent(t),
		ailive.WithThread(func(*http.Request) string { return "" }),
		ailive.WithThreadAccess(func(r *http.Request, thread string) error {
			if r.Header.Get("X-User") == "alice" {
				return nil
			}
			return errors.New("denied")
		}))
	if f := recoverFrame(t, p, "bob", "alice_secret_thread"); strings.Contains(f, "ALICE-SECRET-TEXT") || strings.Contains(f, "alice_secret_thread") {
		t.Fatalf("bob recovered alice's thread:\n%s", f)
	}
	if f := recoverFrame(t, p, "alice", "alice_secret_thread"); !strings.Contains(f, "ALICE-SECRET-TEXT") {
		t.Fatalf("alice cannot recover her thread:\n%s", f)
	}
}
