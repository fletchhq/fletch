package converse_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/conversetest"
	"github.com/fletchhq/fletch/quiver"
)

var ctx = context.Background()

type rig struct {
	fake  *conversetest.Connector
	q     quiver.Queue
	bot   *converse.Bot
	model *aitest.Model
	store *agent.Memory
	links converse.LinkStore
}

func newRig(t *testing.T, model *aitest.Model, tools []ai.Tool, opts ...converse.Option) *rig {
	t.Helper()
	return newRigOn(t, quiver.Memory(), model, tools, opts...)
}

func newRigOn(t *testing.T, q quiver.Queue, model *aitest.Model, tools []ai.Tool, opts ...converse.Option) *rig {
	t.Helper()
	r := &rig{fake: conversetest.Fake(), q: q, model: model, store: agent.MemoryStore(), links: converse.MemoryLinks()}
	a, err := agent.New("assistant", model, agent.WithStore(r.store), agent.WithTools(tools...))
	if err != nil {
		t.Fatal(err)
	}
	opts = append([]converse.Option{converse.Agent(a), converse.Connect(r.fake), converse.WithQueue(r.q), converse.WithStore(r.links)}, opts...)
	if r.bot, err = converse.New("support", opts...); err != nil {
		t.Fatal(err)
	}
	return r
}

func texts(c *conversetest.Connector) []string {
	var out []string
	for _, s := range c.Sent() {
		out = append(out, s.Text)
	}
	return out
}

func TestAnswersInTheLinkedThread(t *testing.T) {
	r := newRig(t, aitest.NewModel(aitest.Text("Hi there."), aitest.Text("Still here.")), nil)
	first := conversetest.Incoming("hello")
	conversetest.Deliver(t, r.bot, r.q, first)
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("again"))
	if got := texts(r.fake); strings.Join(got, "|") != "Hi there.|Still here." {
		t.Fatalf("sent = %q", got)
	}
	if s := r.fake.Sent()[0]; s.To != first.Address() {
		t.Errorf("reply went to %+v", s.To)
	}
	reqs := r.model.Requests()
	if len(reqs) != 2 || len(reqs[1].Messages) != 3 {
		t.Fatalf("second request has %d messages, want the thread's history", len(reqs[1].Messages))
	}
	if got := r.fake.Reactions(); len(got) != 4 || got[0] != first.ID+":seen" || got[1] != first.ID+":done" {
		t.Errorf("reactions = %v", got)
	}
	if r.fake.TypingCount() != 2 {
		t.Errorf("typing = %d", r.fake.TypingCount())
	}

	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("other thread", conversetest.In("C1", "T2")))
	if n := len(r.model.Requests()); n != 3 || len(r.model.Requests()[2].Messages) != 1 {
		t.Errorf("a new platform thread did not start a new agent thread")
	}
}

func TestRedeliveryRunsOneTurn(t *testing.T) {
	r := newRig(t, aitest.NewModel(aitest.Text("Once.")), nil)
	in := conversetest.Incoming("hi", conversetest.WithID("evt-1"))
	conversetest.Deliver(t, r.bot, r.q, in)
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi", conversetest.WithID("evt-1")))
	if len(r.model.Requests()) != 1 || len(r.fake.Sent()) != 1 {
		t.Errorf("model calls = %d, sent = %v", len(r.model.Requests()), texts(r.fake))
	}
}

type payIn struct {
	Amount int `json:"amount"`
}

func payTool(paid *atomic.Int64, who *atomic.Value) ai.Tool {
	return ai.NewTool("pay", "Pay an amount.", func(ctx context.Context, in payIn) (string, error) {
		paid.Store(int64(in.Amount))
		who.Store(converse.UserFrom(ctx))
		return "ok", nil
	}, ai.RequireApproval())
}

func TestApprovalButtons(t *testing.T) {
	var paid atomic.Int64
	var who atomic.Value
	r := newRig(t, aitest.NewModel(aitest.Text("Paying."), aitest.CallTool("pay", `{"amount":5}`), aitest.Text("Paid.")), []ai.Tool{payTool(&paid, &who)})
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("pay 5"))
	prompts := r.fake.Prompts()
	if len(prompts) != 1 || prompts[0].Tool != "pay" || string(prompts[0].Args) != `{"amount":5}` || len(prompts[0].Ref) != 12 {
		t.Fatalf("prompts = %+v", prompts)
	}
	if paid.Load() != 0 {
		t.Fatal("paid before approval")
	}

	err := conversetest.Press(t, r.bot, r.q, &converse.Action{Approval: prompts[0].Ref, Decision: converse.Approve, User: "U2", Ref: converse.MessageRef{Address: converse.Address{Platform: "fake", Channel: "C1", Thread: "T2"}}})
	if !errors.Is(err, converse.ErrUnknownApproval) {
		t.Fatalf("decision from another thread: %v", err)
	}

	btn := converse.MessageRef{Address: converse.Address{Platform: "fake", Channel: "C1", Thread: "T1"}, ID: "sent_2"}
	if err := conversetest.Press(t, r.bot, r.q, &converse.Action{Approval: prompts[0].Ref, Decision: converse.Edit, Args: json.RawMessage(`{"amount":3}`), User: "U2", Ref: btn}); err != nil {
		t.Fatal(err)
	}
	if paid.Load() != 3 || who.Load() != "fake:U2" {
		t.Errorf("paid %d as %v, want 3 as the approver", paid.Load(), who.Load())
	}
	if got := texts(r.fake); strings.Join(got, "|") != "Paying.|Paid." {
		t.Errorf("sent = %q", got)
	}
	if e := r.fake.Edits(); len(e) != 1 || e[0].Ref != btn || !strings.Contains(e[0].Text, "Approved with edits: pay (by fake:U2)") {
		t.Errorf("edits = %+v", e)
	}
	if err := conversetest.Press(t, r.bot, r.q, &converse.Action{Approval: prompts[0].Ref, Decision: converse.Approve}); !errors.Is(err, converse.ErrUnknownApproval) {
		t.Errorf("second decision: %v", err)
	}
}

func TestTextCommandsAndPendingGuard(t *testing.T) {
	var paid atomic.Int64
	var who atomic.Value
	fake, q, model := conversetest.Fake(), quiver.Memory(), aitest.NewModel(aitest.CallTool("pay", `{"amount":9}`), aitest.Text("Not paid."))
	a, err := agent.New("assistant", model, agent.WithStore(agent.MemoryStore()), agent.WithTools(payTool(&paid, &who)))
	if err != nil {
		t.Fatal(err)
	}
	bot, err := converse.New("text", converse.Agent(a), converse.Connect(conversetest.TextOnly(fake)), converse.WithQueue(q), converse.WithStore(converse.MemoryLinks()))
	if err != nil {
		t.Fatal(err)
	}
	conversetest.Deliver(t, bot, q, conversetest.Incoming("pay 9"))
	sent := texts(fake)
	if len(sent) != 1 || !strings.Contains(sent[0], "Approval needed to run pay with {\"amount\":9}") || !strings.Contains(sent[0], "/approve ") {
		t.Fatalf("sent = %q", sent)
	}
	conversetest.Deliver(t, bot, q, conversetest.Incoming("and also this"))
	if sent := texts(fake); len(sent) != 3 || !strings.Contains(sent[1], "waiting for a decision") || !strings.Contains(sent[2], "Approval needed") {
		t.Fatalf("while pending, sent = %q", sent)
	}
	conversetest.Deliver(t, bot, q, conversetest.Incoming("/reject too much"))
	if paid.Load() != 0 {
		t.Error("rejected call ran")
	}
	last := model.Requests()[len(model.Requests())-1]
	if res := last.Messages[len(last.Messages)-1]; !strings.Contains(string(res.Parts[0].(ai.ToolResult).Output), "too much") {
		t.Errorf("model saw %+v", res)
	}
	if sent := texts(fake); sent[len(sent)-1] != "Not paid." {
		t.Errorf("sent = %q", sent)
	}
	conversetest.Deliver(t, bot, q, conversetest.Incoming("/approve"))
	if sent := texts(fake); !strings.Contains(sent[len(sent)-1], "Could not record that") {
		t.Errorf("approve with nothing pending: %q", sent[len(sent)-1])
	}
}

func TestIdentityLinking(t *testing.T) {
	l, err := converse.NewLinker([]byte(strings.Repeat("k", 32)), "https://app.test/link")
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	r := newRig(t, aitest.NewModel(aitest.Text("Welcome.")), nil, converse.Link(l), converse.WithIdentity(func(ctx context.Context, u string) context.Context {
		seen = append(seen, u)
		return ctx
	}))
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi"))
	sent := texts(r.fake)
	if len(sent) != 1 || !strings.Contains(sent[0], "https://app.test/link?") || len(r.model.Requests()) != 0 {
		t.Fatalf("unlinked: sent %q, model calls %d", sent, len(r.model.Requests()))
	}
	if err := r.links.LinkUser(ctx, "fake", "U1", "user_7"); err != nil {
		t.Fatal(err)
	}
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi"))
	if sent := texts(r.fake); sent[len(sent)-1] != "Welcome." || len(seen) != 1 || seen[0] != "user_7" {
		t.Errorf("linked: sent %q, identities %v", sent, seen)
	}
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("I am logged in", conversetest.From("U9"), conversetest.AsAppUser("user_9")))
	if len(seen) != 2 || seen[1] != "user_9" {
		t.Errorf("authenticated sender ran as %v", seen)
	}
	if err := conversetest.Press(t, r.bot, r.q, &converse.Action{Approval: "abc", Decision: converse.Approve, User: "U3"}); !errors.Is(err, converse.ErrNotLinked) {
		t.Errorf("unlinked decision: %v", err)
	}
}

func TestPlatformRateLimitResendsWithoutRerunning(t *testing.T) {
	r := newRig(t, aitest.NewModel(aitest.Text("Answer.")), nil)
	r.fake.FailSends(&converse.RateLimitError{Platform: "fake"})
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi"))
	if got := texts(r.fake); len(got) != 1 || got[0] != "Answer." || len(r.model.Requests()) != 1 {
		t.Errorf("sent %q after %d model calls", got, len(r.model.Requests()))
	}
}

func TestModelRateLimitRetriesTheSameTurn(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	q := quiver.Memory(quiver.WithClock(func() time.Time { return time.Unix(0, now.Load()) }))
	limited := &ai.ProviderError{Provider: "aitest", Status: 429, RetryAfter: time.Minute, Err: ai.ErrRateLimited}
	r := newRigOn(t, q, aitest.NewModel(aitest.Error(limited), aitest.Text("Later.")), nil)
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi"))
	if got := texts(r.fake); len(got) != 0 {
		t.Fatalf("sent %q before the snooze ended", got)
	}
	now.Add(int64(2 * time.Minute))
	conversetest.Drain(t, q)
	if got := texts(r.fake); len(got) != 1 || got[0] != "Later." {
		t.Fatalf("sent %q", got)
	}
	if reqs := r.model.Requests(); len(reqs) != 2 || len(reqs[1].Messages) != 1 {
		t.Errorf("retry saw %d messages, want the one user message", len(reqs[1].Messages))
	}
}

func TestGuardrailTripSendsFailure(t *testing.T) {
	r := newRig(t, aitest.NewModel(aitest.Error(&ai.GuardrailError{Name: "pii", Stage: "input"})), nil)
	conversetest.Deliver(t, r.bot, r.q, conversetest.Incoming("hi"))
	if got := texts(r.fake); len(got) != 1 || got[0] != converse.FailureText {
		t.Errorf("sent %q", got)
	}
}

func TestNewValidates(t *testing.T) {
	a, _ := agent.New("a", aitest.NewModel(), agent.WithStore(agent.MemoryStore()))
	stateless, _ := agent.New("s", aitest.NewModel())
	fake := conversetest.Fake()
	q, links := quiver.Memory(), converse.MemoryLinks()
	for name, opts := range map[string][]converse.Option{
		"no agent":        {converse.Connect(fake), converse.WithQueue(q), converse.WithStore(links)},
		"no connector":    {converse.Agent(a), converse.WithQueue(q), converse.WithStore(links)},
		"no queue":        {converse.Agent(a), converse.Connect(fake), converse.WithStore(links)},
		"no store":        {converse.Agent(a), converse.Connect(fake), converse.WithQueue(q)},
		"stateless agent": {converse.Agent(stateless), converse.Connect(fake), converse.WithQueue(q), converse.WithStore(links)},
		"dup connector":   {converse.Agent(a), converse.Connect(fake, conversetest.Fake()), converse.WithQueue(q), converse.WithStore(links)},
	} {
		if _, err := converse.New("b", opts...); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func TestShortRef(t *testing.T) {
	a, b := converse.ShortRef("turn_1:call_1"), converse.ShortRef("turn_1:call_2")
	if len(a) != 12 || a == b || a != converse.ShortRef("turn_1:call_1") {
		t.Errorf("refs %q %q", a, b)
	}
}
