package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
)

type payIn struct {
	Amount int `json:"amount"`
}

// payTool needs approval and counts its runs and the amounts it got.
func payTool(calls *atomic.Int64, got *[]int, mu *sync.Mutex) ai.Tool {
	return ai.NewTool("pay", "Pays an amount.", func(_ context.Context, in payIn) (string, error) {
		calls.Add(1)
		mu.Lock()
		*got = append(*got, in.Amount)
		mu.Unlock()
		return "paid", nil
	}, ai.RequireApproval())
}

type payFixture struct {
	calls atomic.Int64
	mu    sync.Mutex
	got   []int
}

func (f *payFixture) tool() ai.Tool { return payTool(&f.calls, &f.got, &f.mu) }

func newAgent(t *testing.T, m ai.Model, opts ...agent.Option) *agent.Agent {
	t.Helper()
	a, err := agent.New("assistant", m, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func toolOutputs(t *testing.T, msgs []agent.StoredMessage) []string {
	t.Helper()
	var out []string
	for _, sm := range msgs {
		for _, p := range sm.Message.Parts {
			if r, ok := p.(ai.ToolResult); ok {
				out = append(out, string(r.Output))
			}
		}
	}
	return out
}

func TestNewRejectsApprovalsWithoutStore(t *testing.T) {
	_, err := agent.New("a", aitest.NewModel(), agent.WithApprovals(agent.RequireApprovalFor("pay")))
	if err == nil || !strings.Contains(err.Error(), "WithApprovals needs WithStore") {
		t.Fatalf("err = %v", err)
	}
	if _, err := agent.New("a", aitest.NewModel(), agent.WithApprovals(agent.RequireApprovalFor("pay")), agent.WithStore(agent.MemoryStore())); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.New("a", aitest.NewModel(), agent.WithTools(ai.NewTool("x", "", func(context.Context, struct{}) (int, error) { return 1, nil }), ai.NewTool("x", "", func(context.Context, struct{}) (int, error) { return 1, nil }))); err == nil {
		t.Fatal("duplicate tool names accepted")
	}
}

func TestRunKeepsThread(t *testing.T) {
	m := aitest.NewModel(aitest.Text("Hi Ana."), aitest.Text("You are Ana."))
	store := agent.MemoryStore()
	a := newAgent(t, m, agent.WithStore(store), agent.WithInstructions("Be brief."))
	ctx := context.Background()
	res, err := a.Run(ctx, "th1", ai.User("I am Ana"))
	if err != nil || res.Status != agent.StatusCompleted || res.Response.Text() != "Hi Ana." {
		t.Fatalf("first run = %+v, %v", res, err)
	}
	res, err = a.Run(ctx, "th1", ai.User("Who am I?"))
	if err != nil || res.Response.Text() != "You are Ana." {
		t.Fatalf("second run = %+v, %v", res, err)
	}
	reqs := m.Requests()
	if len(reqs[1].Messages) != 3 || reqs[1].System != "Be brief." {
		t.Fatalf("second request saw %d messages, system %q", len(reqs[1].Messages), reqs[1].System)
	}
	msgs, _ := store.Messages(ctx, "th1", agent.Page{})
	if len(msgs) != 4 || msgs[3].Seq != 4 || msgs[3].Turn != res.Turn {
		t.Fatalf("stored = %+v", msgs)
	}
}

func TestApprovalRoundTripSync(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	rec := &audit.MemoryRecorder{}
	a := newAgent(t, aitest.NewModel(aitest.CallTool("pay", `{"amount":5}`), aitest.Text("Paid.")), agent.WithStore(store), agent.WithTools(f.tool()), agent.WithAudit(rec))
	ctx := context.Background()
	res, err := a.Run(ctx, "th", ai.User("pay 5"))
	if err != nil || res.Status != agent.StatusAwaitingApproval || len(res.Approvals) != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	ap := res.Approvals[0]
	if ap.ID != agent.ApprovalID(res.Turn, "call_1") || ap.Tool != "pay" || string(ap.Args) != `{"amount":5}` || f.calls.Load() != 0 {
		t.Fatalf("approval = %+v, calls %d", ap, f.calls.Load())
	}
	if _, err := a.Resume(ctx, res.Turn); !errors.Is(err, agent.ErrPendingApprovals) {
		t.Fatalf("resume before decision: %v", err)
	}
	if _, err := a.Run(ctx, "th", ai.User("hello?")); !errors.Is(err, agent.ErrPendingApprovals) {
		t.Fatalf("new turn while waiting: %v", err)
	}
	if _, err := a.Resolve(audit.WithActor(ctx, "user_7"), ap.ID, agent.Approve()); err != nil {
		t.Fatal(err)
	}
	res, err = a.Resume(ctx, res.Turn)
	if err != nil || res.Status != agent.StatusCompleted || res.Response.Text() != "Paid." || f.calls.Load() != 1 {
		t.Fatalf("resume = %+v, %v, calls %d", res, err, f.calls.Load())
	}
	if _, err := a.Resume(ctx, res.Turn); !errors.Is(err, agent.ErrNotResumable) {
		t.Fatalf("second resume: %v", err)
	}
	var actions []string
	for _, e := range rec.Events() {
		actions = append(actions, e.Action)
		if e.Action == "approval.resolved" && (e.Actor != "user_7" || e.Metadata["decision"] != "approved") {
			t.Errorf("resolved event = %+v", e)
		}
	}
	if got := strings.Join(actions, ","); got != "approval.requested,approval.resolved,tool.called" {
		t.Errorf("audit = %s", got)
	}
}

func TestApprovalRoundTripStream(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	a := newAgent(t, aitest.NewModel(aitest.Text("Sure."), aitest.CallTool("pay", `{"amount":9}`), aitest.Text("Done.")), agent.WithStore(store), agent.WithTools(f.tool()))
	ctx := context.Background()
	var kinds []string
	var approval ai.ApprovalRequest
	var fin *ai.Response
	for e, err := range a.Stream(ctx, "th", ai.User("pay 9")) {
		if err != nil {
			t.Fatal(err)
		}
		switch x := e.(type) {
		case ai.ApprovalRequested:
			approval = x.Request
			kinds = append(kinds, "approval")
		case ai.StepFinish:
			kinds = append(kinds, "step")
		case ai.Finish:
			fin = x.Response
			kinds = append(kinds, "finish")
		}
	}
	if got := strings.Join(kinds, ","); got != "step,approval,finish" || fin.FinishReason != ai.FinishApproval {
		t.Fatalf("events = %s, finish %+v", got, fin)
	}
	pending, _ := store.PendingApprovals(ctx, "th")
	if len(pending) != 1 || pending[0].CallID != approval.ID {
		t.Fatalf("pending = %+v", pending)
	}
	if _, err := agent.Resolve(ctx, store, pending[0].ID, agent.Approve()); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var results []string
	for e, err := range a.ResumeStream(ctx, pending[0].Turn) {
		if err != nil {
			t.Fatal(err)
		}
		switch x := e.(type) {
		case ai.TextDelta:
			text.WriteString(x.Text)
		case ai.ToolResult:
			results = append(results, string(x.Output))
		}
	}
	if text.String() != "Done." || len(results) != 1 || results[0] != `"paid"` || f.calls.Load() != 1 {
		t.Fatalf("resume text %q results %v calls %d", text.String(), results, f.calls.Load())
	}
}

// TestApprovalSurvivesRestart: a second agent, built like the first on the
// same store with a new model, resumes the turn the first one paused.
func TestApprovalSurvivesRestart(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	ctx := context.Background()
	first := newAgent(t, aitest.NewModel(aitest.CallTool("pay", `{"amount":3}`)), agent.WithStore(store), agent.WithTools(f.tool()))
	res, err := first.Run(ctx, "th", ai.User("pay 3"))
	if err != nil || res.Status != agent.StatusAwaitingApproval {
		t.Fatalf("run = %+v, %v", res, err)
	}
	m2 := aitest.NewModel(aitest.Text("Paid 3."))
	second := newAgent(t, m2, agent.WithStore(store), agent.WithTools(f.tool()))
	if _, err := second.Resolve(ctx, res.Approvals[0].ID, agent.Edit(json.RawMessage(`{"amount":2}`)).By("ops")); err != nil {
		t.Fatal(err)
	}
	out, err := second.Resume(ctx, res.Turn)
	if err != nil || out.Status != agent.StatusCompleted || out.Response.Text() != "Paid 3." {
		t.Fatalf("resume = %+v, %v", out, err)
	}
	if len(f.got) != 1 || f.got[0] != 2 {
		t.Fatalf("pay ran with %v, want the edited amount 2", f.got)
	}
	msgs := m2.Requests()[0].Messages
	last := msgs[len(msgs)-1]
	if last.Role != ai.RoleTool || len(last.Parts) != 1 {
		t.Fatalf("model saw %+v last", last)
	}
	ap, _ := store.Approval(ctx, res.Approvals[0].ID)
	if ap.Actor != "ops" || ap.Status != agent.ApprovalApproved {
		t.Fatalf("approval = %+v", ap)
	}
}

func TestRejectionFeedsBackToModel(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	m := aitest.NewModel(aitest.CallTool("pay", `{"amount":100}`), aitest.Text("Okay, not paying."))
	a := newAgent(t, m, agent.WithStore(store), agent.WithTools(f.tool()))
	ctx := context.Background()
	res, _ := a.Run(ctx, "th", ai.User("pay 100"))
	if _, err := a.Resolve(ctx, res.Approvals[0].ID, agent.Reject("too much")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Resume(ctx, res.Turn); err != nil {
		t.Fatal(err)
	}
	msgs, _ := store.Messages(ctx, "th", agent.Page{})
	if outs := toolOutputs(t, msgs); len(outs) != 1 || outs[0] != `{"reason":"too much","rejected":true}` || f.calls.Load() != 0 {
		t.Fatalf("tool outputs %v, pay ran %d times", outs, f.calls.Load())
	}
}

func TestApprovalPolicy(t *testing.T) {
	ran := 0
	lookup := ai.NewTool("lookup", "", func(context.Context, struct{}) (string, error) { ran++; return "ok", nil }, ai.ReadOnly())
	a := newAgent(t, aitest.NewModel(aitest.CallTool("lookup", `{}`), aitest.Text("done")), agent.WithStore(agent.MemoryStore()), agent.WithTools(lookup), agent.WithApprovals(agent.RequireApprovalFor("lookup")))
	res, err := a.Run(context.Background(), "", ai.User("look"))
	if err != nil || res.Status != agent.StatusAwaitingApproval || ran != 0 {
		t.Fatalf("run = %+v, %v, ran %d", res, err, ran)
	}
}

// TestConcurrentResolversOneWins: two resolvers race on one approval; the
// store lets exactly one decide.
func TestConcurrentResolversOneWins(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	a := newAgent(t, aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`), aitest.Text("ok")), agent.WithStore(store), agent.WithTools(f.tool()))
	ctx := context.Background()
	res, _ := a.Run(ctx, "th", ai.User("pay"))
	id := res.Approvals[0].ID
	for range 50 {
		var wins, lost atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				d := agent.Approve()
				if i == 1 {
					d = agent.Reject("no")
				}
				_, err := a.Resolve(ctx, id, d)
				switch {
				case err == nil:
					wins.Add(1)
				case errors.Is(err, agent.ErrAlreadyResolved):
					lost.Add(1)
				default:
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d resolvers won, %d lost", wins.Load(), lost.Load())
		}
		store = agent.MemoryStore()
		a = newAgent(t, aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`)), agent.WithStore(store), agent.WithTools(f.tool()))
		res, _ = a.Run(ctx, "th", ai.User("pay"))
		id = res.Approvals[0].ID
	}
}

// TestConcurrentResumersOneRuns: two resumers race on a decided turn; the
// turn's version lets one run it and the other gets ErrConflict.
func TestConcurrentResumersOneRuns(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	m := aitest.Func(func(r *ai.Request) aitest.Reply {
		if r.Messages[len(r.Messages)-1].Role == ai.RoleTool {
			return aitest.Text("ok")
		}
		return aitest.CallTool("pay", `{"amount":1}`)
	})
	a := newAgent(t, m, agent.WithStore(store), agent.WithTools(f.tool()))
	ctx := context.Background()
	res, _ := a.Run(ctx, "th", ai.User("pay"))
	if _, err := a.Resolve(ctx, res.Approvals[0].ID, agent.Approve()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = a.Resume(ctx, res.Turn)
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, agent.ErrConflict), errors.Is(err, agent.ErrNotResumable):
		default:
			t.Fatal(err)
		}
	}
	if ok != 1 || f.calls.Load() != 1 {
		t.Fatalf("%d resumers ran, pay ran %d times", ok, f.calls.Load())
	}
}

func TestBackgroundTurnViaQuiver(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	broker := pubsub.Memory()
	q := quiver.Memory()
	m := aitest.NewModel(aitest.CallTool("pay", `{"amount":4}`), aitest.Text("Paid in the background."))
	a := newAgent(t, m, agent.WithStore(store), agent.WithTools(f.tool()), agent.WithEvents(broker))
	if err := agent.Register(q, a); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	turn, err := a.Enqueue(ctx, q, "th", ai.User("pay 4"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []agent.TurnEvent
	cancel, err := a.Watch(ctx, turn, func(e agent.TurnEvent) { mu.Lock(); seen = append(seen, e); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	tr, _ := store.Turn(ctx, turn)
	if tr.Status != agent.StatusAwaitingApproval || len(tr.Approvals) != 1 {
		t.Fatalf("turn after first job = %+v", tr)
	}
	if _, err := a.Resolve(ctx, tr.Approvals[0].ID, agent.Approve()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := agent.Ready(ctx, store, turn); !ok {
		t.Fatal("turn not ready after its only approval")
	}
	if err := a.EnqueueResume(ctx, q, turn); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	tr, _ = store.Turn(ctx, turn)
	if tr.Status != agent.StatusCompleted || f.calls.Load() != 1 {
		t.Fatalf("turn = %+v, pay ran %d", tr, f.calls.Load())
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) > 0 && seen[len(seen)-1].Status == agent.StatusCompleted
	})
	mu.Lock()
	defer mu.Unlock()
	var statuses []string
	var logged int64
	for _, e := range seen {
		if e.Event == nil {
			statuses = append(statuses, string(e.Status))
			continue
		}
		if e.Seq != logged+1 {
			t.Fatalf("event seq %d after %d", e.Seq, logged)
		}
		logged = e.Seq
	}
	if got := strings.Join(statuses, ","); got != "awaiting_approval,completed" {
		t.Fatalf("status events = %s", got)
	}
	var replayed int64
	for e, err := range store.Events(ctx, turn, 0) {
		if err != nil {
			t.Fatal(err)
		}
		replayed = e.Seq
	}
	if replayed != logged {
		t.Fatalf("event log ends at %d, pubsub at %d", replayed, logged)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type tripwire struct{}

func (tripwire) CheckInput(context.Context, []ai.Message) error { return nil }
func (tripwire) CheckOutput(_ context.Context, r *ai.StepResult) error {
	if strings.Contains(r.Message.Text(), "secret") {
		return errors.New("leaks a secret")
	}
	return nil
}

func TestJobErrorMapping(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		model  ai.Model
		opts   []agent.Option
		status agent.Status
		state  quiver.JobState
	}{
		{"rate limit snoozes", aitest.Fail(&ai.ProviderError{Provider: "p", Err: ai.ErrRateLimited, RetryAfter: time.Hour}), nil, agent.StatusQueued, quiver.JobPending},
		{"guardrail discards", aitest.NewModel(aitest.Text("the secret is 42")), []agent.Option{agent.WithGuardrails(tripwire{})}, agent.StatusFailed, quiver.JobFailed},
		{"invalid request discards", aitest.Fail(ai.ErrInvalidRequest), nil, agent.StatusFailed, quiver.JobFailed},
		{"overload retries", aitest.Fail(ai.ErrOverloaded), nil, agent.StatusQueued, quiver.JobPending},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := agent.MemoryStore()
			rec := &audit.MemoryRecorder{}
			q := quiver.Memory()
			a := newAgent(t, c.model, append([]agent.Option{agent.WithStore(store), agent.WithAudit(rec)}, c.opts...)...)
			if err := agent.Register(q, a); err != nil {
				t.Fatal(err)
			}
			turn, err := a.Enqueue(ctx, q, "th", ai.User("hi"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := q.RunDue(ctx); err != nil {
				t.Fatal(err)
			}
			tr, _ := store.Turn(ctx, turn)
			if tr.Status != c.status {
				t.Errorf("turn status = %s (%s), want %s", tr.Status, tr.Error, c.status)
			}
			mgr := q.(quiver.Manager)
			jobs, err := mgr.Jobs(ctx, quiver.JobFilter{})
			if err != nil || len(jobs) != 1 || jobs[0].State != c.state {
				t.Fatalf("jobs = %+v, %v; want state %s", jobs, err, c.state)
			}
			snoozed := jobs[0].Attempt == 0 && time.Until(jobs[0].ScheduledAt) > 30*time.Minute
			if want := c.name == "rate limit snoozes"; snoozed != want {
				t.Errorf("job %+v: snoozed = %v, want %v", jobs[0], snoozed, want)
			}
			if c.status == agent.StatusFailed && c.opts != nil {
				evs := rec.Events()
				if len(evs) != 1 || evs[0].Action != "guardrail.tripped" || evs[0].Outcome != audit.Denied {
					t.Fatalf("audit = %+v", evs)
				}
			}
		})
	}
}

func TestBudgetCountsWholeTurnAcrossApprovals(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	rec := &audit.MemoryRecorder{}
	m := aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`), aitest.Text("never"))
	a := newAgent(t, m, agent.WithStore(store), agent.WithTools(f.tool()), agent.WithBudget(ai.MaxSteps(1)), agent.WithAudit(rec))
	ctx := context.Background()
	res, err := a.Run(ctx, "th", ai.User("pay"))
	if err != nil || res.Status != agent.StatusAwaitingApproval {
		t.Fatalf("run = %+v, %v", res, err)
	}
	_, _ = a.Resolve(ctx, res.Approvals[0].ID, agent.Approve())
	res, err = a.Resume(ctx, res.Turn)
	if !errors.Is(err, ai.ErrStopped) || res.Status != agent.StatusStopped || len(m.Requests()) != 1 {
		t.Fatalf("resume = %+v, %v after %d model calls", res, err, len(m.Requests()))
	}
	evs := rec.Events()
	if last := evs[len(evs)-1]; last.Action != "budget.stopped" {
		t.Fatalf("last audit event = %+v", last)
	}
}

func TestSubAgentsAreTools(t *testing.T) {
	sub, err := agent.New("researcher", aitest.NewModel(aitest.Text("Paris.")))
	if err != nil {
		t.Fatal(err)
	}
	parent := newAgent(t, aitest.NewModel(aitest.CallTool("researcher", `{"prompt":"capital of France?"}`), aitest.Text("It is Paris.")), agent.WithSubAgents(sub), agent.WithMaxSteps(3))
	res, err := parent.Run(context.Background(), "", ai.User("capital of France?"))
	if err != nil || res.Response.Text() != "It is Paris." {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if got := string(res.Response.Steps[0].ToolResults[0].Output); got != `"Paris."` {
		t.Fatalf("sub-agent result = %s", got)
	}
}

func TestCodecRoundTrip(t *testing.T) {
	events := []ai.Event{
		ai.TextDelta{Text: "hi"},
		ai.ReasoningDelta{Text: "hmm"},
		ai.ToolCallStart{ID: "c1", Name: "pay"},
		ai.ToolCallDelta{ID: "c1", Args: `{"a"`},
		ai.ToolCallEnd{Call: ai.ToolCall{ID: "c1", Name: "pay", Args: json.RawMessage(`{"a":1}`)}},
		ai.ToolResult{CallID: "c1", Name: "pay", Output: json.RawMessage(`"ok"`), IsError: true},
		ai.StepFinish{Step: ai.StepResult{Index: 2, Model: "m", Message: ai.Assistant("x", ai.Image{URL: "u"}), Usage: ai.Usage{Input: 3}, ToolResults: []ai.ToolResult{{CallID: "c1", Output: json.RawMessage(`1`)}}}},
		ai.ApprovalRequested{Request: ai.ApprovalRequest{ID: "c1", Tool: "pay", Args: json.RawMessage(`{}`)}},
		ai.FailoverEvent{From: "a/b", To: "c/d", Err: errors.New("boom")},
		ai.Finish{Response: &ai.Response{Message: ai.Assistant("done"), FinishReason: ai.FinishApproval, Usage: ai.Usage{Output: 2}, Approvals: []ai.ApprovalRequest{{ID: "c1", Tool: "pay"}}}},
	}
	for _, e := range events {
		b, err := json.Marshal(agent.TurnEvent{Turn: "t", Seq: 1, Event: e})
		if err != nil {
			t.Fatal(err)
		}
		var back agent.TurnEvent
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		b2, _ := json.Marshal(back)
		if string(b) != string(b2) {
			t.Errorf("%T: %s != %s", e, b, b2)
		}
	}
	m := ai.Message{Role: ai.RoleUser, Parts: []ai.Part{ai.Text{Text: "a"}, ai.File{Name: "f.pdf", Data: []byte{1, 2}}, ai.Audio{MIMEType: "audio/wav"}, ai.Reasoning{Signature: "s"}}}
	b, _ := agent.MarshalMessage(m)
	back, err := agent.UnmarshalMessage(b)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := agent.MarshalMessage(back)
	if string(b) != string(b2) {
		t.Fatalf("message %s != %s", b, b2)
	}
}

func TestFollowReplaysThenEnds(t *testing.T) {
	store := agent.MemoryStore()
	a := newAgent(t, aitest.NewModel(aitest.Text("one two")), agent.WithStore(store))
	ctx := context.Background()
	res, err := a.Run(ctx, "th", ai.User("hi"))
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var last agent.TurnEvent
	for e, err := range a.Follow(ctx, res.Turn, 1) {
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := e.Event.(ai.TextDelta); ok {
			text.WriteString(d.Text)
		}
		last = e
	}
	if text.String() != "two" || last.Status != agent.StatusCompleted {
		t.Fatalf("followed %q, last %+v", text.String(), last)
	}
}

func TestStatelessAgent(t *testing.T) {
	a := newAgent(t, aitest.NewModel(aitest.Text("hi")))
	res, err := a.Run(context.Background(), "ignored", ai.User("hello"))
	if err != nil || res.Response.Text() != "hi" {
		t.Fatalf("run = %+v, %v", res, err)
	}
	var f payFixture
	a = newAgent(t, aitest.NewModel(aitest.CallTool("pay", `{"amount":1}`)), agent.WithTools(f.tool()))
	if _, err := a.Run(context.Background(), "", ai.User("pay")); !errors.Is(err, agent.ErrNoStore) {
		t.Fatalf("approval without a store: %v", err)
	}
}

// TestCrashedTurnNeverRunsUnapprovedCalls: a worker died after the model
// asked for a call that needs approval but before the turn was paused. The
// next job asks for approval instead of running the call.
func TestCrashedTurnNeverRunsUnapprovedCalls(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	ctx := context.Background()
	q := quiver.Memory()
	a := newAgent(t, aitest.NewModel(aitest.Text("Paid.")), agent.WithStore(store), agent.WithTools(f.tool()))
	if err := agent.Register(q, a); err != nil {
		t.Fatal(err)
	}
	turn, err := a.Begin(ctx, "th", ai.User("pay 8"))
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := store.Turn(ctx, turn)
	tr.Status = agent.StatusRunning
	if err := store.SaveTurn(ctx, tr); err != nil {
		t.Fatal(err)
	}
	call := ai.Assistant("", ai.ToolCall{ID: "call_9", Name: "pay", Args: json.RawMessage(`{"amount":8}`)})
	if err := store.AppendMessages(ctx, "th", turn, agent.StoredMessage{Message: call}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Resume(ctx, turn); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("direct resume of a running turn: %v", err)
	}
	if err := a.EnqueueResume(ctx, q, turn); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	tr, _ = store.Turn(ctx, turn)
	if tr.Status != agent.StatusAwaitingApproval || len(tr.Approvals) != 1 || tr.Approvals[0].CallID != "call_9" || f.calls.Load() != 0 {
		t.Fatalf("turn = %+v, pay ran %d", tr, f.calls.Load())
	}
	if _, err := a.Resolve(ctx, tr.Approvals[0].ID, agent.Approve()); err != nil {
		t.Fatal(err)
	}
	res, err := a.Resume(ctx, turn)
	if err != nil || res.Status != agent.StatusCompleted || f.calls.Load() != 1 {
		t.Fatalf("resume = %+v, %v, pay ran %d", res, err, f.calls.Load())
	}
}

func TestSummarizeCompactsOldMessages(t *testing.T) {
	summarizer := aitest.NewModel(aitest.Text("Ana likes tea."))
	m := aitest.NewModel(aitest.Text("a1"), aitest.Text("a2"), aitest.Text("a3"))
	store := agent.MemoryStore()
	a := newAgent(t, m, agent.WithStore(store), agent.WithMiddleware(agent.Summarize(4, summarizer)))
	ctx := context.Background()
	for _, q := range []string{"I am Ana", "I like tea", "What do I like?"} {
		if _, err := a.Run(ctx, "th", ai.User(q)); err != nil {
			t.Fatal(err)
		}
	}
	last := m.Requests()[2].Messages
	if len(last) != 3 || last[0].Role != ai.RoleUser || !strings.HasPrefix(last[0].Text(), "Summary of the earlier conversation:\nAna likes tea.") || !strings.HasSuffix(last[0].Text(), "I like tea") {
		t.Fatalf("third request = %+v", last)
	}
	if got := summarizer.Requests()[0].Messages[0].Text(); got != "user: I am Ana\nassistant: a1\n" {
		t.Fatalf("transcript = %q", got)
	}
	if msgs, _ := store.Messages(ctx, "th", agent.Page{}); len(msgs) != 6 {
		t.Fatalf("store has %d messages, want all 6", len(msgs))
	}
}

func TestChatCommand(t *testing.T) {
	var f payFixture
	store := agent.MemoryStore()
	m := aitest.NewModel(aitest.Text("Paying."), aitest.CallTool("pay", `{"amount":5}`), aitest.Text("Paid 4."), aitest.Text("You paid 4."))
	a := newAgent(t, m, agent.WithStore(store), agent.WithTools(f.tool()))
	other := newAgent(t, aitest.NewModel())
	r := &cli.Runner{Program: "app", Stdin: strings.NewReader("pay 5\nx\ne\n{bad\n{\"amount\":4}\n/exit\n"), Stdout: &strings.Builder{}, Stderr: &strings.Builder{}}
	r.Add(agent.Commands(a, other)...)
	if err := r.Run(context.Background(), []string{"ai", "chat", "assistant", "--thread", "th_cli"}); err != nil {
		t.Fatal(err)
	}
	out := r.Stdout.(*strings.Builder).String()
	for _, want := range []string{
		"assistant · thread th_cli (continue with --thread th_cli)",
		"> Paying.\n→ pay({\"amount\":5})\n",
		"Allow pay({\"amount\":5})? [y]es [n]o [e]dit: Allow pay",
		"New arguments (JSON, empty to go back): not valid JSON\nNew arguments",
		"← pay: \"paid\"\nPaid 4.\n> ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if len(f.got) != 1 || f.got[0] != 4 {
		t.Fatalf("pay ran with %v", f.got)
	}
	r.Stdin = strings.NewReader("what did I pay?\n")
	r.Stdout = &strings.Builder{}
	if err := r.Run(context.Background(), []string{"ai", "chat", "--thread", "th_cli", "assistant"}); err != nil {
		t.Fatal(err)
	}
	if out := r.Stdout.(*strings.Builder).String(); !strings.Contains(out, "You paid 4.") {
		t.Fatalf("resumed thread output:\n%s", out)
	}
	if msgs, _ := store.Messages(context.Background(), "th_cli", agent.Page{}); len(msgs) != 6 {
		t.Fatalf("thread has %d messages, want 6", len(msgs))
	}
	if err := r.Run(context.Background(), []string{"ai", "chat"}); !errors.Is(err, cli.ErrUsage) {
		t.Fatalf("two agents, none named: %v", err)
	}
}

func TestResumeJobKeepsTransientFailuresQueued(t *testing.T) {
	ctx := context.Background()
	store := agent.MemoryStore()
	m := aitest.NewModel(aitest.Error(&ai.ProviderError{Provider: "fake", Status: 429, RetryAfter: 3 * time.Second, Err: ai.ErrRateLimited}), aitest.Text("done"))
	a, err := agent.New("a", m, agent.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := a.Begin(ctx, "th", ai.User("hi"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.ResumeJob(ctx, turn)
	if out := agent.JobError(err); !quiver.IsSnooze(out) {
		t.Fatalf("JobError(%v) = %v, want a snooze", err, out)
	}
	if tt, _ := store.Turn(ctx, turn); tt.Status != agent.StatusQueued {
		t.Fatalf("status after a rate limit = %s, want queued", tt.Status)
	}
	res, err := a.ResumeJob(ctx, turn)
	if err != nil || res.Status != agent.StatusCompleted || res.Response.Text() != "done" {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	_, err = a.ResumeJob(ctx, turn)
	if !errors.Is(err, agent.ErrNotResumable) || agent.JobError(err) != nil {
		t.Errorf("finished turn: %v -> %v", err, agent.JobError(err))
	}
}
