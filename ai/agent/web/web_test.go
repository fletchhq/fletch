package web_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/agent/web"
	"github.com/fletchhq/fletch/ai/aitest"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type fixture struct {
	srv   *httptest.Server
	store *agent.Memory
	logs  *syncBuffer
	paid  chan string
}

func newFixture(t *testing.T, m ai.Model, opts ...web.Option) *fixture {
	t.Helper()
	f := &fixture{store: agent.MemoryStore(), logs: &syncBuffer{}, paid: make(chan string, 4)}
	pay := ai.NewTool("pay", "", func(_ context.Context, in struct {
		Amount int `json:"amount"`
	}) (string, error) {
		f.paid <- "paid"
		return "paid", nil
	}, ai.RequireApproval())
	a, err := agent.New("assistant", m, agent.WithStore(f.store), agent.WithTools(pay))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/chat/", http.StripPrefix("/api/chat", web.Handler(a, opts...)))
	f.srv = httptest.NewUnstartedServer(mux)
	f.srv.Config.ErrorLog = log.New(f.logs, "", 0)
	f.srv.Start()
	t.Cleanup(func() {
		f.srv.Close()
		if strings.Contains(f.logs.String(), "superfluous") {
			t.Errorf("server log: %s", f.logs.String())
		}
	})
	return f
}

type sse struct {
	id   string
	data string
}

func (f *fixture) do(t *testing.T, method, path, body string, header map[string]string) (*http.Response, []sse) {
	t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+"/api/chat"+path, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(res.Body)
		return res, []sse{{data: string(b)}}
	}
	var out []sse
	var cur sse
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		case line == "" && cur.data != "":
			out = append(out, cur)
			cur = sse{}
		}
	}
	return res, out
}

func joined(evs []sse) string {
	var b strings.Builder
	for _, e := range evs {
		b.WriteString(e.id + "|" + e.data + "\n")
	}
	return b.String()
}

func TestVercelChatWithApproval(t *testing.T) {
	m := aitest.NewModel(aitest.Text("Paying."), aitest.CallTool("pay", `{"amount":3}`), aitest.Text("Done."))
	allowed := false
	f := newFixture(t, m, web.WithAuthorize(func(_ *http.Request, ap *agent.Approval) error {
		if !allowed {
			return errors.New("not yours")
		}
		return nil
	}))
	res, evs := f.do(t, "POST", "/", `{"id":"th_1","messages":[{"role":"user","parts":[{"type":"text","text":"pay 3"}]}]}`, nil)
	turn := res.Header.Get("X-Fletch-Turn")
	if turn == "" || res.Header.Get("X-Fletch-Thread") != "th_1" {
		t.Fatalf("headers %v", res.Header)
	}
	got := joined(evs)
	for _, want := range []string{
		`|{"messageId":"` + turn + `","type":"start"}`,
		`1|{"type":"start-step"}`,
		`1|{"id":"text_1","type":"text-start"}`,
		`{"data":{"input":{"amount":3},"toolCallId":"call_1","toolName":"pay"},"id":"call_1","type":"data-approval"}`,
		"|[DONE]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stream lacks %s:\n%s", want, got)
		}
	}
	res, evs = f.do(t, "POST", "/turns/"+turn+"/approvals/call_1", `{"approved":true}`, nil)
	if res.StatusCode != 403 || res.Header.Get("Content-Type") != "application/problem+json" || !strings.Contains(evs[0].data, "not yours") {
		t.Fatalf("unauthorized decision: %d %s %s", res.StatusCode, res.Header.Get("Content-Type"), evs[0].data)
	}
	allowed = true
	res, evs = f.do(t, "POST", "/turns/"+turn+"/approvals/call_1", `{"approved":true}`, nil)
	got = joined(evs)
	if res.StatusCode != 200 || !strings.Contains(got, `|{"output":"paid","toolCallId":"call_1","type":"tool-output-available"}`) || !strings.Contains(got, `"delta":"Done."`) {
		t.Fatalf("resumed stream %d:\n%s", res.StatusCode, got)
	}
	if <-f.paid != "paid" {
		t.Fatal("pay did not run")
	}
	res, evs = f.do(t, "POST", "/turns/"+turn+"/approvals/call_1", `{"approved":true}`, nil)
	if res.StatusCode != 409 {
		t.Fatalf("second decision: %d %s", res.StatusCode, evs[0].data)
	}
}

func TestEventsResumeFromLastEventID(t *testing.T) {
	f := newFixture(t, aitest.NewModel(aitest.Text("one two three")))
	res, evs := f.do(t, "POST", "/", `{"threadId":"th","message":"count"}`, nil)
	turn := res.Header.Get("X-Fletch-Turn")
	var last string
	for _, e := range evs {
		if e.id != "" {
			last = e.id
		}
	}
	if last == "" {
		t.Fatalf("no event IDs:\n%s", joined(evs))
	}
	_, evs = f.do(t, "GET", "/turns/"+turn+"/events", "", map[string]string{"Last-Event-ID": "2"})
	got := joined(evs)
	if strings.Contains(got, `"delta":"two "`) || !strings.Contains(got, `3|{"delta":"three","id":"text_1","type":"text-delta"}`) || !strings.Contains(got, `5|{"messageMetadata"`) {
		t.Fatalf("replay after 2:\n%s", got)
	}
	res, evs = f.do(t, "GET", "/turns/turn_nope/events", "", nil)
	if res.StatusCode != 404 || !strings.Contains(evs[0].data, `"status":404`) {
		t.Fatalf("unknown turn: %d %s", res.StatusCode, evs[0].data)
	}
	res, evs = f.do(t, "POST", "/", `{"threadId":"th"}`, nil)
	if res.StatusCode != 400 {
		t.Fatalf("no message: %d %s", res.StatusCode, evs[0].data)
	}
}

func TestAGUIResumeInterrupt(t *testing.T) {
	m := aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`), aitest.Text("Paid."))
	f := newFixture(t, m, web.AGUI, web.WithAuthorize(func(*http.Request, *agent.Approval) error { return nil }))
	res, evs := f.do(t, "POST", "/", `{"threadId":"th_ag","runId":"r1","messages":[{"id":"m1","role":"user","content":"pay 1"}]}`, nil)
	turn := res.Header.Get("X-Fletch-Turn")
	got := joined(evs)
	if !strings.Contains(got, `|{"runId":"`+turn+`","threadId":"th_ag","type":"RUN_STARTED"}`) || !strings.Contains(got, `"outcome":{"interrupts":[{"id":"call_1"`) {
		t.Fatalf("first run:\n%s", got)
	}
	_, evs = f.do(t, "POST", "/", `{"threadId":"th_ag","runId":"r2","resume":[{"interruptId":"call_1","status":"resolved","payload":{"approved":false,"reason":"nope"}}]}`, nil)
	got = joined(evs)
	if !strings.Contains(got, `"content":"{\"reason\":\"nope\",\"rejected\":true}"`) || !strings.Contains(got, `"outcome":{"type":"success"}`) {
		t.Fatalf("resumed run:\n%s", got)
	}
	select {
	case <-f.paid:
		t.Fatal("a rejected call ran")
	default:
	}
}

func TestThreadAccess(t *testing.T) {
	f := newFixture(t, aitest.NewModel(), web.WithThreadAccess(func(_ *http.Request, thread string) error {
		return errors.New("thread " + thread + " is not yours")
	}))
	res, evs := f.do(t, "POST", "/", `{"threadId":"th_x","message":"hi"}`, nil)
	if res.StatusCode != 403 || !strings.Contains(evs[0].data, "thread th_x is not yours") {
		t.Fatalf("got %d %s", res.StatusCode, evs[0].data)
	}
}

func TestAGUIResumeNullEditedArgsApproves(t *testing.T) {
	m := aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`), aitest.Text("Paid."))
	f := newFixture(t, m, web.AGUI, web.WithAuthorize(func(*http.Request, *agent.Approval) error { return nil }))
	f.do(t, "POST", "/", `{"threadId":"th_n","runId":"r1","messages":[{"id":"m1","role":"user","content":"pay 1"}]}`, nil)
	_, evs := f.do(t, "POST", "/", `{"threadId":"th_n","runId":"r2","resume":[{"interruptId":"call_1","status":"resolved","payload":{"approved":true,"editedArgs": null }}]}`, nil)
	got := joined(evs)
	if !strings.Contains(got, `"outcome":{"type":"success"}`) {
		t.Fatalf("resumed run:\n%s", got)
	}
	select {
	case <-f.paid:
	default:
		t.Fatal("approved call did not run")
	}
}
