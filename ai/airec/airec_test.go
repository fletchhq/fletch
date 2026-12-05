package airec_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/airec"
	"github.com/fletchhq/fletch/ai/aitest"
)

type panel struct {
	Totals struct {
		Runs, Steps int
		ToolCalls   int     `json:"tool_calls"`
		Input       int     `json:"input_tokens"`
		Cost        float64 `json:"cost"`
		Failovers   int
	}
	Runs []struct {
		ID, Status, Model string
		Cost              *float64
		Steps             []struct {
			Model  string
			Output string
			Prompt []json.RawMessage
		}
		Tools []struct {
			Name string
			Args json.RawMessage
		}
		Notices []struct{ Kind string }
	}
	Pending []struct {
		ID         string
		Tool       string
		Resolvable bool
	}
}

func read(t *testing.T, rec *airec.Recorder) panel {
	t.Helper()
	v, err := rec.Panel(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var p panel
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRecordsRuns(t *testing.T) {
	rec := airec.New(2, airec.WithPricing(ai.Pricing{"two": {Input: 1, Output: 1}}))
	tool := ai.NewTool("lookup", "", func(context.Context, struct{}) (string, error) { return "x", nil })
	m := aitest.NewModel(aitest.CallTool("lookup", `{}`), aitest.Text("done")).As("p", "two")
	primary := aitest.Fail(ai.ErrRateLimited).As("p", "one")
	if _, err := ai.GenerateText(context.Background(), ai.Failover(primary, m), ai.User("hi"), ai.WithTools(tool), ai.WithMaxSteps(2), ai.WithObserver(rec)); err != nil {
		t.Fatal(err)
	}
	p := read(t, rec)
	if p.Totals.Runs != 1 || p.Totals.Steps != 2 || p.Totals.ToolCalls != 1 || p.Totals.Input != 20 || p.Totals.Failovers != 2 {
		t.Errorf("totals = %+v", p.Totals)
	}
	r := p.Runs[0]
	if r.Status != "ok" || len(r.Steps) != 2 || r.Steps[0].Model != "two" || r.Cost == nil || *r.Cost != 30.0/1e6 {
		t.Errorf("run = %+v", r)
	}
	if r.Steps[0].Prompt != nil || r.Tools[0].Args != nil {
		t.Error("content recorded without content capture")
	}
	for range 3 {
		_, _ = ai.GenerateText(context.Background(), aitest.NewModel(aitest.Text("x")), ai.User("hi"), ai.WithObserver(rec), ai.WithContentCapture())
	}
	p = read(t, rec)
	if len(p.Runs) != 2 || p.Totals.Runs != 4 {
		t.Errorf("ring kept %d runs of %d", len(p.Runs), p.Totals.Runs)
	}
	if p.Runs[0].Steps[0].Output != "x" || len(p.Runs[0].Steps[0].Prompt) != 1 {
		t.Errorf("captured step = %+v", p.Runs[0].Steps[0])
	}
}

func TestDashboardApproval(t *testing.T) {
	rec := airec.New(10)
	ran := false
	tool := ai.NewTool("pay", "", func(context.Context, struct{}) (string, error) { ran = true; return "paid", nil }, ai.RequireApproval())
	m := aitest.NewModel(aitest.CallTool("pay", `{}`))
	done := make(chan error, 1)
	go func() {
		_, err := ai.GenerateText(context.Background(), m, ai.User("pay"), ai.WithTools(tool), ai.WithObserver(rec), ai.WithApprover(rec.Approver()))
		done <- err
	}()
	var id string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if p := read(t, rec); len(p.Pending) == 1 && p.Pending[0].Resolvable {
			id = p.Pending[0].ID
			break
		}
	}
	if id == "" {
		t.Fatal("no resolvable pending approval")
	}
	if _, err := rec.Action(httptest.NewRequest("POST", "/", strings.NewReader(`{"op":"launch","id":"`+id+`"}`))); err == nil {
		t.Error("unknown op accepted")
	}
	if _, err := rec.Action(httptest.NewRequest("POST", "/", strings.NewReader(`{"op":"approve","id":"nope"}`))); !errors.Is(err, airec.ErrNotPending) {
		t.Errorf("unknown id: %v", err)
	}
	if _, err := rec.Action(httptest.NewRequest("POST", "/", strings.NewReader(`{"op":"approve","id":"`+id+`"}`))); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !ran {
		t.Fatalf("run err %v, tool ran %v", err, ran)
	}
	if p := read(t, rec); len(p.Pending) != 0 {
		t.Errorf("pending after approval = %+v", p.Pending)
	}
}
