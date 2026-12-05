package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/conversetest"
	"github.com/fletchhq/fletch/ai/converse/web"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

func TestWebChatWithApproval(t *testing.T) {
	ran := ""
	tool := ai.NewTool("delete_note", "Delete a note.", func(ctx context.Context, in struct {
		ID string `json:"id"`
	}) (string, error) {
		ran = in.ID + " by " + converse.UserFrom(ctx)
		return "deleted", nil
	}, ai.RequireApproval())
	a, err := agent.New("notes", aitest.NewModel(aitest.CallTool("delete_note", `{"id":"n1"}`), aitest.Text("Deleted n1.")), agent.WithStore(agent.MemoryStore()), agent.WithTools(tool))
	if err != nil {
		t.Fatal(err)
	}
	conn := web.New(func(r *http.Request) string { return r.Header.Get("X-User") })
	q := quiver.Memory()
	bot, err := converse.New("notes", converse.Agent(a), converse.Connect(conn), converse.WithQueue(q), converse.WithStore(converse.MemoryLinks()))
	if err != nil {
		t.Fatal(err)
	}
	r := router.New()
	bot.Mount(r)

	do := func(method, target, user, ct, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if user != "" {
			req.Header.Set("X-User", user)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := do("POST", "/converse/web", "", "application/json", `{"thread":"t1","text":"hi"}`); w.Code != 401 {
		t.Errorf("anonymous = %d", w.Code)
	}
	if w := do("POST", "/converse/web", "u1", "text/plain", `{"thread":"t1","text":"hi"}`); w.Code != 415 {
		t.Errorf("form post = %d", w.Code)
	}
	if w := do("POST", "/converse/web", "u1", "application/json", `{"thread":"../x","text":"hi"}`); w.Code != 400 {
		t.Errorf("bad thread = %d", w.Code)
	}
	if w := do("POST", "/converse/web", "u1", "application/json; charset=utf-8", `{"thread":"t1","id":"m1","text":"delete n1"}`); w.Code != 202 {
		t.Fatalf("post = %d %s", w.Code, w.Body)
	}
	conversetest.Drain(t, q)

	var got struct{ Messages []web.Message }
	w := do("GET", "/converse/web?thread=t1", "u1", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Messages) != 1 || got.Messages[0].Approval == nil || got.Messages[0].Approval.Tool != "delete_note" {
		t.Fatalf("messages = %s", w.Body)
	}
	ref := got.Messages[0].Approval.Ref
	if w := do("GET", "/converse/web?thread=t1", "u2", "", ""); !strings.Contains(w.Body.String(), `"messages":[]`) {
		t.Errorf("another user sees %s", w.Body)
	}

	if w := do("POST", "/converse/web", "u1", "application/json", `{"thread":"t1","approval":"`+ref+`","decision":"approve"}`); w.Code != 200 {
		t.Fatalf("decide = %d %s", w.Code, w.Body)
	}
	conversetest.Drain(t, q)
	if ran != "n1 by u1" {
		t.Errorf("tool ran %q", ran)
	}
	w = do("GET", "/converse/web?thread=t1&after=1", "u1", "", "")
	if !strings.Contains(w.Body.String(), "Deleted n1.") {
		t.Errorf("after approval: %s", w.Body)
	}
	if w := do("POST", "/converse/web", "u1", "application/json", `{"thread":"t1","approval":"`+ref+`","decision":"approve"}`); w.Code != 409 {
		t.Errorf("second decision = %d", w.Code)
	}
}

func TestOutboxIsBounded(t *testing.T) {
	c := web.New(func(*http.Request) string { return "u" }, web.OutboxSize(2))
	to := converse.Address{Platform: web.Platform, Channel: "u", Thread: "t"}
	for _, s := range []string{"a", "b", "c"} {
		if _, err := c.Send(context.Background(), to, converse.Outgoing{Text: s}); err != nil {
			t.Fatal(err)
		}
	}
	if m := c.Messages("u", "t", 0); len(m) != 2 || m[0].Text != "b" || m[1].Seq != 3 {
		t.Errorf("outbox = %+v", m)
	}
}
