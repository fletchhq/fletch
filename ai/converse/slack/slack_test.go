package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/conversetest"
	"github.com/fletchhq/fletch/ai/converse/slack"
	"github.com/fletchhq/fletch/quiver"
)

const secret = "8f742231b10e8888abcd99yyyzzz85a5"

var now = time.Unix(1_800_000_000, 0)

// fakeSlack is the Web API: it records each call and answers ok.
type fakeSlack struct {
	mu    sync.Mutex
	calls []call
	fail  map[string]int
}

type call struct {
	Method string
	Auth   string
	Body   map[string]any
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	f.mu.Lock()
	f.calls = append(f.calls, call{method, r.Header.Get("Authorization"), body})
	status := f.fail[method]
	delete(f.fail, method)
	n := len(f.calls)
	f.mu.Unlock()
	if status != 0 {
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(status)
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"ts":"200.` + strconv.Itoa(n) + `"}`))
}

func (f *fakeSlack) of(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func setup(t *testing.T) (*slack.Connector, *fakeSlack) {
	t.Helper()
	api := &fakeSlack{fail: map[string]int{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return slack.New(slack.Config{SigningSecret: secret, BotToken: "xoxb-test", BotUserID: "UBOT", APIBase: srv.URL + "/api", HTTPClient: srv.Client(), Now: func() time.Time { return now }}), api
}

func signed(body, contentType string, at time.Time) *http.Request {
	r := httptest.NewRequest("POST", "/converse/slack", strings.NewReader(body))
	ts := strconv.FormatInt(at.Unix(), 10)
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("X-Slack-Request-Timestamp", ts)
	r.Header.Set("X-Slack-Signature", slack.Sign(secret, ts, []byte(body)))
	return r
}

type sink struct {
	in  []*converse.Incoming
	act []*converse.Action
	err error
}

func (s *sink) Receive(_ context.Context, in *converse.Incoming) error {
	s.in = append(s.in, in)
	return nil
}

func (s *sink) Decide(_ context.Context, a *converse.Action) error {
	s.act = append(s.act, a)
	return s.err
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestVerify(t *testing.T) {
	c, _ := setup(t)
	h := c.Webhook(&sink{})
	body := `{"type":"url_verification","challenge":"abc"}`
	if w := serve(h, signed(body, "application/json", now)); w.Code != 200 || w.Body.String() != "abc" {
		t.Fatalf("url_verification = %d %q", w.Code, w.Body)
	}
	if w := serve(h, signed(body, "application/json", now.Add(-6*time.Minute))); w.Code != 401 {
		t.Errorf("stale = %d", w.Code)
	}
	r := signed(body, "application/json", now)
	r.Header.Set("X-Slack-Signature", "v0="+strings.Repeat("0", 64))
	if w := serve(h, r); w.Code != 401 {
		t.Errorf("bad signature = %d", w.Code)
	}
	r = signed(body, "application/json", now)
	r.Body = io.NopCloser(strings.NewReader(body + " "))
	if w := serve(h, r); w.Code != 401 {
		t.Errorf("changed body = %d", w.Code)
	}
	r = signed(body, "application/json", now)
	r.Header.Del("X-Slack-Signature")
	if w := serve(h, r); w.Code != 401 {
		t.Errorf("unsigned = %d", w.Code)
	}
}

func TestEvents(t *testing.T) {
	c, _ := setup(t)
	s := &sink{}
	h := c.Webhook(s)
	for _, ev := range []string{
		`{"type":"app_mention","user":"U1","text":"<@UBOT> refund <@U2>","channel":"C1","ts":"100.1"}`,
		`{"type":"message","channel_type":"im","user":"U1","text":"hi","channel":"D1","ts":"100.2","thread_ts":"99.0"}`,
		`{"type":"message","channel_type":"channel","user":"U1","text":"chatter","channel":"C1","ts":"100.3"}`,
		`{"type":"message","channel_type":"im","bot_id":"B1","text":"echo","channel":"D1","ts":"100.4"}`,
		`{"type":"message","channel_type":"im","subtype":"message_changed","user":"U1","channel":"D1","ts":"100.5"}`,
		`{"type":"message","channel_type":"im","user":"UBOT","text":"self","channel":"D1","ts":"100.6"}`,
	} {
		if w := serve(h, signed(`{"type":"event_callback","event":`+ev+`}`, "application/json", now)); w.Code != 200 {
			t.Fatalf("event = %d", w.Code)
		}
	}
	if len(s.in) != 2 {
		t.Fatalf("incoming = %+v", s.in)
	}
	m := s.in[0]
	if m.ID != "C1:100.1" || m.Text != "refund <@U2>" || m.Ref.Thread != "100.1" || m.Ref.ID != "100.1" || m.User != "U1" || m.Ref.Platform != "slack" {
		t.Errorf("mention = %+v", m)
	}
	if dm := s.in[1]; dm.Ref.Thread != "99.0" || dm.Text != "hi" {
		t.Errorf("dm = %+v", dm)
	}
}

func payload(action, value, edited string) string {
	p := map[string]any{
		"type": "block_actions", "user": map[string]any{"id": "U9"}, "channel": map[string]any{"id": "C1"},
		"message":      map[string]any{"ts": "200.2", "thread_ts": "100.1"},
		"response_url": "https://hooks.slack.com/actions/T/1/x",
		"actions":      []any{map[string]any{"action_id": action, "value": value}},
	}
	if edited != "" {
		p["state"] = map[string]any{"values": map[string]any{"converse_args_block": map[string]any{"converse_args": map[string]any{"value": edited}}}}
	}
	b, _ := json.Marshal(p)
	return url.Values{"payload": {string(b)}}.Encode()
}

func TestBlockActions(t *testing.T) {
	c, _ := setup(t)
	s := &sink{}
	h := c.Webhook(s)
	form := "application/x-www-form-urlencoded"
	for _, p := range []string{
		payload("converse_approve", "abc123abc123\n{\"amount\":5}", `{ "amount": 5 }`),
		payload("converse_approve", "abc123abc123\n{\"amount\":5}", `{"amount":7}`),
		payload("converse_reject", "abc123abc123", ""),
		payload("other", "x", ""),
	} {
		if w := serve(h, signed(p, form, now)); w.Code != 200 {
			t.Fatalf("action = %d", w.Code)
		}
	}
	if len(s.act) != 3 {
		t.Fatalf("actions = %+v", s.act)
	}
	if a := s.act[0]; a.Decision != converse.Approve || a.Approval != "abc123abc123" || a.User != "U9" || a.Ref.Channel != "C1" || a.Ref.Thread != "100.1" || a.Ref.ID != "200.2" {
		t.Errorf("approve = %+v", a)
	}
	if a := s.act[1]; a.Decision != converse.Edit || string(a.Args) != `{"amount":7}` {
		t.Errorf("edit = %+v", a)
	}
	if a := s.act[2]; a.Decision != converse.Reject {
		t.Errorf("reject = %+v", a)
	}
}

func TestWebAPI(t *testing.T) {
	c, api := setup(t)
	ctx := context.Background()
	to := converse.Address{Platform: "slack", Channel: "C1", Thread: "100.1"}
	ref, err := c.Send(ctx, to, converse.Outgoing{Text: "hello"})
	if err != nil || ref.ID == "" {
		t.Fatalf("send = %+v %v", ref, err)
	}
	if p := api.of("chat.postMessage"); len(p) != 1 || p[0].Auth != "Bearer xoxb-test" || p[0].Body["thread_ts"] != "100.1" || p[0].Body["text"] != "hello" {
		t.Errorf("postMessage = %+v", p)
	}
	if _, err := c.SendApproval(ctx, to, converse.ApprovalPrompt{Ref: "abc123abc123", Tool: "pay", Args: json.RawMessage(`{"amount":5}`)}); err != nil {
		t.Fatal(err)
	}
	blocks, _ := json.Marshal(api.of("chat.postMessage")[1].Body["blocks"])
	for _, want := range []string{`"action_id":"converse_approve"`, `"value":"abc123abc123\n{\"amount\":5}"`, `"initial_value":"{\"amount\":5}"`, `"action_id":"converse_reject"`} {
		if !strings.Contains(string(blocks), want) {
			t.Errorf("blocks lack %s: %s", want, blocks)
		}
	}
	if err := c.Edit(ctx, converse.MessageRef{Address: to, ID: "200.2"}, converse.Outgoing{Text: "Approved"}); err != nil {
		t.Fatal(err)
	}
	if u := api.of("chat.update"); len(u) != 1 || u[0].Body["ts"] != "200.2" {
		t.Errorf("update = %+v", u)
	}
	if err := c.React(ctx, converse.MessageRef{Address: to, ID: "100.1"}, converse.ReactSeen); err != nil {
		t.Fatal(err)
	}
	if r := api.of("reactions.add"); len(r) != 1 || r[0].Body["name"] != "eyes" {
		t.Errorf("react = %+v", r)
	}
	api.fail["chat.postMessage"] = 429
	_, err = c.Send(ctx, to, converse.Outgoing{Text: "x"})
	var rl *converse.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 4*time.Second {
		t.Errorf("rate limit = %v", err)
	}
	if _, _, err := c.Download(ctx, converse.File{URL: "https://evil.test/f"}); err == nil {
		t.Error("downloaded from another host")
	}
}

func TestSlackBotApprovalRoundTrip(t *testing.T) {
	c, api := setup(t)
	paid := 0
	pay := ai.NewTool("pay", "Pay.", func(_ context.Context, in struct {
		Amount int `json:"amount"`
	}) (string, error) {
		paid = in.Amount
		return "ok", nil
	}, ai.RequireApproval())
	a, _ := agent.New("assistant", aitest.NewModel(aitest.CallTool("pay", `{"amount":5}`), aitest.Text("Paid.")), agent.WithStore(agent.MemoryStore()), agent.WithTools(pay))
	q := quiver.Memory()
	bot, err := converse.New("support", converse.Agent(a), converse.Connect(c), converse.WithQueue(q), converse.WithStore(converse.MemoryLinks()))
	if err != nil {
		t.Fatal(err)
	}
	h := bot.Handler("slack")
	ev := `{"type":"event_callback","event":{"type":"app_mention","user":"U1","text":"<@UBOT> pay 5","channel":"C1","ts":"100.1"}}`
	if w := serve(h, signed(ev, "application/json", now)); w.Code != 200 {
		t.Fatalf("event = %d", w.Code)
	}
	conversetest.Drain(t, q)
	posts := api.of("chat.postMessage")
	if len(posts) != 1 || posts[0].Body["blocks"] == nil {
		t.Fatalf("posts = %+v", posts)
	}
	value := posts[0].Body["blocks"].([]any)[2].(map[string]any)["elements"].([]any)[0].(map[string]any)["value"].(string)

	p := map[string]any{"type": "block_actions", "user": map[string]any{"id": "U1"}, "channel": map[string]any{"id": "C1"},
		"message": map[string]any{"ts": "200.1", "thread_ts": "100.1"}, "actions": []any{map[string]any{"action_id": "converse_approve", "value": value}}}
	b, _ := json.Marshal(p)
	if w := serve(h, signed(url.Values{"payload": {string(b)}}.Encode(), "application/x-www-form-urlencoded", now)); w.Code != 200 {
		t.Fatalf("action = %d", w.Code)
	}
	conversetest.Drain(t, q)
	if paid != 5 {
		t.Errorf("paid = %d", paid)
	}
	if u := api.of("chat.update"); len(u) != 1 || !strings.Contains(u[0].Body["text"].(string), "Approved: pay") {
		t.Errorf("update = %+v", u)
	}
	if posts := api.of("chat.postMessage"); len(posts) != 2 || posts[1].Body["text"] != "Paid." || posts[1].Body["thread_ts"] != "100.1" {
		t.Errorf("reply = %+v", posts)
	}
}
