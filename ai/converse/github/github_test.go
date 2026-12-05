package github_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/github"
)

const secret = "gh-webhook-secret"

func sign(body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

type sink struct{ in []*converse.Incoming }

func (s *sink) Receive(_ context.Context, in *converse.Incoming) error {
	s.in = append(s.in, in)
	return nil
}
func (s *sink) Decide(context.Context, *converse.Action) error { return nil }

type req struct {
	Method, Path, Auth string
	Body               map[string]string
}

func setup(t *testing.T, status int, hdr map[string]string) (*github.Connector, *[]req) {
	t.Helper()
	var mu sync.Mutex
	var got []req
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		got = append(got, req{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"id":555}`))
	}))
	t.Cleanup(srv.Close)
	return github.New(github.Config{WebhookSecret: secret, Token: "ghs_x", BotLogin: "acme-bot[bot]", APIBase: srv.URL, HTTPClient: srv.Client()}), &got
}

func deliver(h http.Handler, event, body, sig string) int {
	r := httptest.NewRequest("POST", "/converse/github", strings.NewReader(body))
	r.Header.Set("X-GitHub-Event", event)
	if sig != "" {
		r.Header.Set("X-Hub-Signature-256", sig)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func comment(body, login, typ string) string {
	return `{"action":"created","comment":{"id":42,"body":` + quote(body) + `,"user":{"login":"` + login + `","type":"` + typ + `"}},"issue":{"id":9,"number":7},"repository":{"full_name":"acme/app"}}`
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestWebhook(t *testing.T) {
	c, _ := setup(t, 201, nil)
	s := &sink{}
	h := c.Webhook(s)
	body := comment("@acme-bot why did CI fail?", "alice", "User")
	if code := deliver(h, "issue_comment", body, ""); code != 401 {
		t.Errorf("unsigned = %d", code)
	}
	if code := deliver(h, "issue_comment", body, sign(body+"x")); code != 401 {
		t.Errorf("bad signature = %d", code)
	}
	if code := deliver(h, "issue_comment", body, sign(body)); code != 204 {
		t.Fatalf("comment = %d", code)
	}
	for _, b := range []string{
		comment("no mention here", "alice", "User"),
		comment("email me at x@acme-bot.dev", "alice", "User"),
		comment("@acme-bot loop", "acme-bot[bot]", "Bot"),
		comment("@acme-bot from another bot", "ci", "Bot"),
	} {
		deliver(h, "issue_comment", b, sign(b))
	}
	issue := `{"action":"opened","issue":{"id":10,"number":8,"body":"Hey @Acme-Bot[bot], triage this","user":{"login":"bob","type":"User"}},"repository":{"full_name":"acme/app"}}`
	deliver(h, "issues", issue, sign(issue))
	if code := deliver(h, "ping", `{"zen":"x"}`, sign(`{"zen":"x"}`)); code != 204 {
		t.Errorf("ping = %d", code)
	}
	if len(s.in) != 2 {
		t.Fatalf("incoming = %+v", s.in)
	}
	in := s.in[0]
	if in.ID != "comment:42" || in.Ref.Channel != "acme/app" || in.Ref.Thread != "7" || in.Ref.ID != "c42" || in.User != "alice" || in.Text != "why did CI fail?" {
		t.Errorf("comment = %+v", in)
	}
	if in := s.in[1]; in.ID != "issue:10" || in.Ref.ID != "i8" || in.Text != "Hey , triage this" {
		t.Errorf("issue = %+v", in)
	}
}

func TestRESTCalls(t *testing.T) {
	c, got := setup(t, 201, nil)
	ctx := context.Background()
	to := converse.Address{Platform: "github", Channel: "acme/app", Thread: "7"}
	ref, err := c.Send(ctx, to, converse.Outgoing{Text: "It failed on lint."})
	if err != nil || ref.ID != "c555" {
		t.Fatalf("send = %+v %v", ref, err)
	}
	_ = c.Edit(ctx, ref, converse.Outgoing{Text: "edited"})
	_ = c.React(ctx, converse.MessageRef{Address: to, ID: "c42"}, converse.ReactSeen)
	_ = c.React(ctx, converse.MessageRef{Address: to, ID: "i8"}, converse.ReactDone)
	want := []req{
		{"POST", "/repos/acme/app/issues/7/comments", "Bearer ghs_x", map[string]string{"body": "It failed on lint."}},
		{"PATCH", "/repos/acme/app/issues/comments/555", "Bearer ghs_x", map[string]string{"body": "edited"}},
		{"POST", "/repos/acme/app/issues/comments/42/reactions", "Bearer ghs_x", map[string]string{"content": "eyes"}},
		{"POST", "/repos/acme/app/issues/8/reactions", "Bearer ghs_x", map[string]string{"content": "rocket"}},
	}
	if len(*got) != len(want) {
		t.Fatalf("requests = %+v", *got)
	}
	for i, w := range want {
		g := (*got)[i]
		if g.Method != w.Method || g.Path != w.Path || g.Auth != w.Auth || g.Body[firstKey(w.Body)] != w.Body[firstKey(w.Body)] {
			t.Errorf("request %d = %+v, want %+v", i, g, w)
		}
	}
	for _, bad := range []converse.Address{{Channel: "../etc", Thread: "1"}, {Channel: "acme/app/x", Thread: "1"}, {Channel: "acme/app", Thread: "x"}} {
		if _, err := c.Send(ctx, bad, converse.Outgoing{Text: "x"}); err == nil {
			t.Errorf("send to %+v accepted", bad)
		}
	}
}

func firstKey(m map[string]string) string {
	for k := range m {
		return k
	}
	return ""
}

func TestRateLimit(t *testing.T) {
	c, _ := setup(t, 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "0"})
	_, err := c.Send(context.Background(), converse.Address{Channel: "acme/app", Thread: "1"}, converse.Outgoing{Text: "x"})
	var rl *converse.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter < time.Second {
		t.Errorf("err = %v", err)
	}
}
