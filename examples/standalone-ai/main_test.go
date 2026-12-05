package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/aitest"
)

var fixed = func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) }

func TestChatRunsTheToolAndAnswers(t *testing.T) {
	m := aitest.NewModel(
		aitest.CallTool("current_time", `{"zone":"Europe/Paris"}`),
		aitest.Text("It is 13:00 in Paris."),
	)
	mux, err := newMux(m, "tok", fixed)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"text":"What time is it in Paris?"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /chat = %d %s", rec.Code, rec.Body)
	}
	var out chatOut
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Text != "It is 13:00 in Paris." || out.Thread == "" {
		t.Errorf("answer = %+v", out)
	}
	aitest.AssertToolCalled(t, m, "current_time", aitest.ArgsEqual(`{"zone":"Europe/Paris"}`))
	reqs := m.Requests()
	last := reqs[len(reqs)-1]
	b, _ := json.Marshal(last.Messages)
	if !strings.Contains(string(b), "2026-12-05T13:00:00+01:00") {
		t.Errorf("the tool result did not reach the model: %s", b)
	}
}

func TestMCPServesToolsWithToken(t *testing.T) {
	mux, err := newMux(aitest.NewModel(), "tok", fixed)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	call := func(token, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, _ := call("", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != http.StatusUnauthorized {
		t.Errorf("no token: %d", code)
	}
	if code, _ := call("nope", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", code)
	}
	code, body := call("tok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"current_time","arguments":{"zone":"Asia/Tokyo"}}}`)
	if code != http.StatusOK || !strings.Contains(body, `2026-12-05T21:00:00+09:00`) {
		t.Errorf("tools/call = %d %s", code, body)
	}
}
