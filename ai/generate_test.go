package ai_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
)

var ctx = context.Background()

type orderIn struct {
	ID string `json:"id" validate:"required,min=1"`
}

type orderOut struct {
	Status string `json:"status"`
}

func findOrder(calls *int) ai.Tool {
	return ai.NewTool("find_order", "Find an order by ID.", func(_ context.Context, in orderIn) (orderOut, error) {
		*calls++
		return orderOut{Status: "shipped " + in.ID}, nil
	}, ai.ReadOnly())
}

func TestFakeModelPassesContract(t *testing.T) {
	aitest.ModelContract(t, func(_ *testing.T, scenario string) ai.Model { return aitest.ContractModel(scenario) })
}

func TestToolLoop(t *testing.T) {
	calls := 0
	m := aitest.NewModel(
		aitest.Text("Looking that up."),
		aitest.CallTool("find_order", `{"id":"A-17"}`),
		aitest.Text("Order A-17 shipped."),
	)
	res, err := ai.GenerateText(ctx, m, ai.User("where is A-17?"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(4))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() != "Order A-17 shipped." || len(res.Steps) != 2 || calls != 1 {
		t.Fatalf("text %q, steps %d, calls %d", res.Text(), len(res.Steps), calls)
	}
	aitest.AssertToolCalled(t, m, "find_order", aitest.ArgsEqual(`{"id":"A-17"}`))
	aitest.AssertPrompted(t, m, aitest.Contains("A-17"))
	if got := string(res.Steps[0].ToolResults[0].Output); got != `{"status":"shipped A-17"}` {
		t.Errorf("tool output = %s", got)
	}
	second := m.Requests()[1]
	last := second.Messages[len(second.Messages)-1]
	if last.Role != ai.RoleTool {
		t.Errorf("second request ends with %s, want the tool results", last.Role)
	}
	if res.Usage.Input != 20 || res.Usage.Output != 10 {
		t.Errorf("usage = %+v, want two steps summed", res.Usage)
	}
}

func TestDefaultMaxStepsRunsToolsOnce(t *testing.T) {
	calls := 0
	m := aitest.NewModel(aitest.CallTool("find_order", `{"id":"A"}`))
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(findOrder(&calls)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(m.Requests()) != 1 || res.FinishReason != ai.FinishToolCalls {
		t.Errorf("calls %d, requests %d, finish %s", calls, len(m.Requests()), res.FinishReason)
	}
}

func TestDuplicateToolNames(t *testing.T) {
	calls := 0
	if _, err := ai.Tools(findOrder(&calls), findOrder(&calls)); err == nil {
		t.Fatal("Tools accepted a duplicate name")
	}
	_, err := ai.GenerateText(ctx, aitest.NewModel(aitest.Text("x")), ai.User("x"), ai.WithTools(findOrder(&calls), findOrder(&calls)))
	if !errors.Is(err, ai.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}

func TestToolCallRepair(t *testing.T) {
	calls := 0
	m := aitest.NewModel(
		aitest.CallTool("find_order", `{"id":`),
		aitest.CallTool("find_order", `{"id":"A"}`),
		aitest.Text("done"),
	)
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(5))
	if err != nil {
		t.Fatal(err)
	}
	r := res.Steps[0].ToolResults[0]
	if !r.IsError || !strings.Contains(string(r.Output), "invalid arguments") || calls != 1 {
		t.Errorf("first result = %+v, calls %d", r, calls)
	}

	m = aitest.NewModel(
		aitest.CallTool("find_order", `{"id":`),
		aitest.CallTool("find_order", `{"id":""}`),
		aitest.Text("done"),
	)
	_, err = ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(5))
	var tce *ai.ToolCallError
	if !errors.As(err, &tce) || tce.Tool != "find_order" {
		t.Fatalf("err = %v, want *ToolCallError after the one repair", err)
	}
}

func TestToolErrorsGoBackToModel(t *testing.T) {
	boom := ai.NewTool("boom", "fails", func(context.Context, struct{}) (string, error) { return "", errors.New("disk full") })
	// The two calls group into one turn.
	m := aitest.NewModel(aitest.CallTool("boom", `{}`), aitest.CallTool("nope", `{}`), aitest.Text("sorry"))
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(boom), ai.WithMaxSteps(3))
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Steps[0].ToolResults[0]; !r.IsError || !strings.Contains(string(r.Output), "disk full") {
		t.Errorf("tool error result = %+v", r)
	}
	if r := res.Steps[0].ToolResults[1]; !r.IsError || !strings.Contains(string(r.Output), "unknown tool nope") {
		t.Errorf("unknown tool result = %+v", r)
	}
}

type deny struct{}

func (deny) Name() string                    { return "secret" }
func (deny) Description() string             { return "" }
func (deny) InputSchema() json.RawMessage    { return json.RawMessage(`{"type":"object"}`) }
func (deny) Authorize(context.Context) error { return errors.New("not your account") }
func (deny) Call(context.Context, json.RawMessage) (json.RawMessage, error) {
	panic("an unauthorized tool ran")
}

func TestToolAuthorizer(t *testing.T) {
	m := aitest.NewModel(aitest.CallTool("secret", `{}`))
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(deny{}))
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Steps[0].ToolResults[0]; !r.IsError || !strings.Contains(string(r.Output), "not your account") {
		t.Errorf("result = %+v", r)
	}
}

type refundIn struct {
	Amount int `json:"amount"`
}

func refundTool(calls *int, opts ...ai.ToolOption) ai.Tool {
	return ai.NewTool("refund", "Refund money.", func(_ context.Context, i refundIn) (string, error) {
		*calls++
		return fmt.Sprintf("refunded %d", i.Amount), nil
	}, opts...)
}

func TestApprovalWithoutApproverStops(t *testing.T) {
	calls := 0
	m := aitest.NewModel(aitest.CallTool("refund", `{"amount":5}`))
	var events []ai.Event
	for e, err := range ai.StreamText(ctx, m, ai.User("refund"), ai.WithTools(refundTool(&calls, ai.RequireApproval())), ai.WithMaxSteps(3)) {
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	fin := events[len(events)-1].(ai.Finish).Response
	if fin.FinishReason != ai.FinishApproval || len(fin.Approvals) != 1 || fin.Approvals[0].Tool != "refund" || calls != 0 {
		t.Fatalf("finish %s, approvals %+v, calls %d", fin.FinishReason, fin.Approvals, calls)
	}
	found := false
	for _, e := range events {
		if a, ok := e.(ai.ApprovalRequested); ok && a.Request.ID == fin.Approvals[0].ID {
			found = true
		}
	}
	if !found {
		t.Error("no ApprovalRequested event")
	}
}

func TestApprovalPredicate(t *testing.T) {
	calls := 0
	big := func(_ context.Context, in any) bool {
		return in.(refundIn).Amount > 100
	}
	tool := refundTool(&calls, ai.RequireApproval(big))
	m := aitest.NewModel(aitest.CallTool("refund", `{"amount":5}`))
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tool))
	if err != nil || res.FinishReason == ai.FinishApproval || calls != 1 {
		t.Fatalf("small refund: %v, %s, calls %d", err, res.FinishReason, calls)
	}
	m = aitest.NewModel(aitest.CallTool("refund", `{"amount":500}`))
	res, _ = ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tool))
	if res.FinishReason != ai.FinishApproval {
		t.Fatalf("big refund finish = %s, want approval", res.FinishReason)
	}
}

func TestApproverDecides(t *testing.T) {
	calls := 0
	tool := refundTool(&calls, ai.RequireApproval())
	reject := ai.ApproverFunc(func(context.Context, ai.ApprovalRequest) (ai.ApprovalDecision, error) {
		return ai.ApprovalDecision{Reason: "too much"}, nil
	})
	m := aitest.NewModel(aitest.CallTool("refund", `{"amount":5}`), aitest.Text("ok"))
	res, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tool), ai.WithApprover(reject), ai.WithMaxSteps(2))
	if err != nil {
		t.Fatal(err)
	}
	if out := string(res.Steps[0].ToolResults[0].Output); calls != 0 || !aitest.JSONEqual(out, `{"rejected":true,"reason":"too much"}`) {
		t.Errorf("rejected: calls %d, output %s", calls, out)
	}
	edit := ai.ApproverFunc(func(context.Context, ai.ApprovalRequest) (ai.ApprovalDecision, error) {
		return ai.ApprovalDecision{Approved: true, Args: json.RawMessage(`{"amount":3}`)}, nil
	})
	m = aitest.NewModel(aitest.CallTool("refund", `{"amount":5}`))
	res, _ = ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tool), ai.WithApprover(edit))
	if out := string(res.Steps[0].ToolResults[0].Output); out != `"refunded 3"` {
		t.Errorf("edited call output = %s", out)
	}
}

type recorder struct {
	mu      sync.Mutex
	runs    []ai.RunInfo
	ends    []ai.RunEnd
	steps   []ai.StepInfo
	stepEnd []ai.StepEnd
	tools   []ai.ToolInfo
	toolEnd []ai.ToolEnd
	notices []ai.Notice
}

func (r *recorder) StartRun(ctx context.Context, i ai.RunInfo) (context.Context, func(ai.RunEnd)) {
	r.mu.Lock()
	r.runs = append(r.runs, i)
	r.mu.Unlock()
	return ctx, func(e ai.RunEnd) { r.mu.Lock(); r.ends = append(r.ends, e); r.mu.Unlock() }
}

func (r *recorder) StartStep(ctx context.Context, i ai.StepInfo) (context.Context, func(ai.StepEnd)) {
	r.mu.Lock()
	r.steps = append(r.steps, i)
	r.mu.Unlock()
	return ctx, func(e ai.StepEnd) { r.mu.Lock(); r.stepEnd = append(r.stepEnd, e); r.mu.Unlock() }
}

func (r *recorder) StartTool(ctx context.Context, i ai.ToolInfo) (context.Context, func(ai.ToolEnd)) {
	r.mu.Lock()
	r.tools = append(r.tools, i)
	r.mu.Unlock()
	return ctx, func(e ai.ToolEnd) { r.mu.Lock(); r.toolEnd = append(r.toolEnd, e); r.mu.Unlock() }
}

func (r *recorder) Notice(_ context.Context, n ai.Notice) {
	r.mu.Lock()
	r.notices = append(r.notices, n)
	r.mu.Unlock()
}

func TestFailoverGenerate(t *testing.T) {
	primary := aitest.Fail(ai.ErrRateLimited).As("a", "one")
	backup := aitest.NewModel(aitest.Text("from backup")).As("b", "two")
	rec := &recorder{}
	res, err := ai.GenerateText(ctx, ai.Failover(primary, backup), ai.User("x"), ai.WithObserver(rec))
	if err != nil || res.Text() != "from backup" {
		t.Fatalf("res %v, err %v", res, err)
	}
	if res.Steps[0].Provider != "b" || res.Steps[0].Model != "two" {
		t.Errorf("step answered by %s/%s, want b/two", res.Steps[0].Provider, res.Steps[0].Model)
	}
	if len(rec.notices) != 1 || rec.notices[0].Kind != ai.NoticeFailover || rec.notices[0].From != "a/one" || rec.notices[0].To != "b/two" {
		t.Errorf("notices = %+v", rec.notices)
	}

	for _, err := range []error{ai.ErrInvalidRequest, ai.ErrContextLength} {
		backup := aitest.NewModel(aitest.Text("never")).As("b", "two")
		_, got := ai.GenerateText(ctx, ai.Failover(aitest.Fail(err), backup), ai.User("x"))
		if !errors.Is(got, err) || len(backup.Requests()) != 0 {
			t.Errorf("%v: err %v, backup called %d times", err, got, len(backup.Requests()))
		}
	}
}

// flaky streams some text, then fails.
type flaky struct {
	before []ai.Event
	err    error
}

func (f flaky) Provider() string { return "flaky" }
func (f flaky) ID() string       { return "f" }
func (f flaky) Generate(context.Context, *ai.Request) (*ai.Response, error) {
	return nil, f.err
}
func (f flaky) Stream(context.Context, *ai.Request) iter.Seq2[ai.Event, error] {
	return func(yield func(ai.Event, error) bool) {
		for _, e := range f.before {
			if !yield(e, nil) {
				return
			}
		}
		yield(nil, f.err)
	}
}

func TestFailoverStreamOnlyBeforeContent(t *testing.T) {
	overloaded := &ai.ProviderError{Provider: "flaky", Status: 529, Err: ai.ErrOverloaded}
	backup := aitest.NewModel(aitest.Text("backup answer")).As("b", "two")
	res, err := ai.Collect(ai.StreamText(ctx, ai.Failover(flaky{err: overloaded}, backup), ai.User("x")))
	if err != nil || res.Text() != "backup answer" {
		t.Fatalf("pre-content failure: res %v, err %v", res, err)
	}
	var sawFailover bool
	for e, err := range ai.StreamText(ctx, ai.Failover(flaky{err: overloaded}, aitest.NewModel(aitest.Text("y"))), ai.User("x")) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := e.(ai.FailoverEvent); ok {
			sawFailover = true
		}
	}
	if !sawFailover {
		t.Error("no FailoverEvent in the stream")
	}

	backup = aitest.NewModel(aitest.Text("never")).As("b", "two")
	_, err = ai.Collect(ai.StreamText(ctx, ai.Failover(flaky{before: []ai.Event{ai.TextDelta{Text: "partial"}}, err: overloaded}, backup), ai.User("x")))
	if !errors.Is(err, ai.ErrOverloaded) || len(backup.Requests()) != 0 {
		t.Fatalf("post-content failure: err %v, backup called %d times", err, len(backup.Requests()))
	}
}

type hosted struct{ by string }

func (h hosted) Name() string                 { return "web_search" }
func (h hosted) Description() string          { return "" }
func (h hosted) InputSchema() json.RawMessage { return nil }
func (h hosted) HostedBy() string             { return h.by }
func (h hosted) Call(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("hosted tools run at the provider")
}

func TestHostedToolsStayWithTheirProvider(t *testing.T) {
	_, err := ai.GenerateText(ctx, aitest.NewModel(aitest.Text("x")).As("openai", "m"), ai.User("x"), ai.WithTools(hosted{by: "anthropic"}))
	if !errors.Is(err, ai.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	other := aitest.NewModel(aitest.Text("wrong")).As("openai", "m")
	same := aitest.NewModel(aitest.Text("right")).As("anthropic", "c")
	primary := aitest.Fail(ai.ErrRateLimited).As("anthropic", "a")
	res, err := ai.GenerateText(ctx, ai.Failover(primary, other, same), ai.User("x"), ai.WithTools(hosted{by: "anthropic"}))
	if err != nil || res.Text() != "right" || len(other.Requests()) != 0 {
		t.Fatalf("res %v, err %v, other provider called %d times", res, err, len(other.Requests()))
	}
}

func TestBudget(t *testing.T) {
	calls := 0
	loop := func() *aitest.Model {
		return aitest.Func(func(*ai.Request) aitest.Reply { return aitest.CallTool("find_order", `{"id":"A"}`) })
	}
	res, err := ai.GenerateText(ctx, loop(), ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(10),
		ai.WithMiddleware(ai.Budget(ai.MaxSteps(3))))
	if !errors.Is(err, ai.ErrStopped) || res == nil || len(res.Steps) != 3 {
		t.Fatalf("MaxSteps: err %v, res %v", err, res)
	}
	_, err = ai.GenerateText(ctx, loop(), ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(10),
		ai.WithMiddleware(ai.Budget(ai.MaxTotalTokens(30))))
	if !errors.Is(err, ai.ErrStopped) || !strings.Contains(err.Error(), "30 of 30 tokens") {
		t.Fatalf("MaxTotalTokens: err %v", err)
	}
	prices := ai.Pricing{"fake": {Input: 1_000_000, Output: 1_000_000}}
	res, err = ai.GenerateText(ctx, loop(), ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(10),
		ai.WithMiddleware(ai.Budget(ai.MaxCost(40, prices))))
	if !errors.Is(err, ai.ErrStopped) || len(res.Steps) != 3 {
		t.Fatalf("MaxCost: err %v, steps %d", err, len(res.Steps))
	}
	_, err = ai.GenerateText(ctx, loop(), ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(10),
		ai.WithMiddleware(ai.Budget(ai.MaxCost(40, ai.Pricing{}))))
	if !errors.Is(err, ai.ErrStopped) || !strings.Contains(err.Error(), "no price") {
		t.Fatalf("unpriced model: err %v", err)
	}
}

type noSSN struct{}

func (noSSN) CheckInput(_ context.Context, msgs []ai.Message) error {
	for _, m := range msgs {
		if strings.Contains(m.Text(), "123-45-6789") {
			return errors.New("prompt has an SSN")
		}
	}
	return nil
}

func (noSSN) CheckOutput(context.Context, *ai.StepResult) error { return nil }

func (noSSN) CheckToolCall(_ context.Context, c ai.ToolCall) error {
	if c.Name == "refund" {
		return &ai.GuardrailError{Reason: "refunds are off"}
	}
	return nil
}

func TestGuard(t *testing.T) {
	rec := &recorder{}
	m := aitest.NewModel(aitest.Text("x"))
	_, err := ai.GenerateText(ctx, ai.Failover(m, aitest.NewModel(aitest.Text("y"))), ai.User("my SSN is 123-45-6789"),
		ai.WithMiddleware(ai.Guard(noSSN{})), ai.WithObserver(rec))
	var ge *ai.GuardrailError
	if !errors.As(err, &ge) || ge.Stage != "input" || ge.Name != "ai_test.noSSN" || ai.Failoverable(err) {
		t.Fatalf("err = %#v", err)
	}
	if len(m.Requests()) != 0 || len(rec.notices) != 1 || rec.notices[0].Kind != ai.NoticeGuardrail {
		t.Errorf("model called %d times, notices %+v", len(m.Requests()), rec.notices)
	}
	calls := 0
	m = aitest.NewModel(aitest.CallTool("refund", `{"amount":1}`))
	_, err = ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(refundTool(&calls)), ai.WithMiddleware(ai.Guard(noSSN{})))
	if !errors.As(err, &ge) || ge.Stage != "tool" || calls != 0 {
		t.Fatalf("tool stage: err %v, calls %d", err, calls)
	}
}

var maskDigits = ai.RedactorFunc(func(_ context.Context, s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return '#'
		}
		return r
	}, s)
})

func TestRedactAndContentCapture(t *testing.T) {
	calls := 0
	script := func() *aitest.Model {
		return aitest.NewModel(aitest.CallTool("find_order", `{"id":"A-17"}`), aitest.Text("order 17 shipped"))
	}
	rec := &recorder{}
	m := script()
	_, err := ai.GenerateText(ctx, m, ai.User("where is 17?"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(2), ai.WithObserver(rec))
	if err != nil {
		t.Fatal(err)
	}
	if rec.steps[0].Messages != nil || rec.stepEnd[0].Output != nil || rec.tools[0].Args != nil || rec.toolEnd[0].Output != nil || rec.ends[0].Output != "" {
		t.Error("observer saw content without WithContentCapture")
	}

	rec = &recorder{}
	m = script()
	_, err = ai.GenerateText(ctx, m, ai.User("where is 17?"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(2), ai.WithObserver(rec),
		ai.WithContentCapture(), ai.WithMiddleware(ai.Redact(maskDigits, ai.RedactObserver)))
	if err != nil {
		t.Fatal(err)
	}
	aitest.AssertPrompted(t, m, aitest.Contains("where is 17?"))
	if got := rec.steps[0].Messages[0].Text(); got != "where is ##?" {
		t.Errorf("observed prompt = %q", got)
	}
	if got := string(rec.tools[0].Args); got != `{"id":"A-##"}` {
		t.Errorf("observed tool args = %s", got)
	}
	if got := string(rec.toolEnd[0].Output); got != `{"status":"shipped A-##"}` {
		t.Errorf("observed tool output = %s", got)
	}
	if rec.ends[0].Output != "order ## shipped" {
		t.Errorf("observed answer = %q", rec.ends[0].Output)
	}

	m = script()
	_, err = ai.GenerateText(ctx, m, ai.User("where is 17?"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(2),
		ai.WithMiddleware(ai.Redact(maskDigits, ai.RedactPrompt)))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Requests()[0].Messages[0].Text(); got != "where is ##?" {
		t.Errorf("model saw %q, want the redacted prompt", got)
	}
}

func TestRouteModel(t *testing.T) {
	cheap := aitest.NewModel(aitest.Text("cheap")).As("x", "cheap")
	smart := aitest.NewModel(aitest.Text("smart")).As("x", "smart")
	res, err := ai.GenerateText(ctx, smart, ai.User("x"), ai.WithMiddleware(ai.RouteModel(func(*ai.Step) ai.Model { return cheap })))
	if err != nil || res.Text() != "cheap" || res.Steps[0].Model != "cheap" {
		t.Fatalf("res %v, err %v", res, err)
	}
}

func TestStreamTextEvents(t *testing.T) {
	calls := 0
	m := aitest.NewModel(aitest.Text("Looking."), aitest.CallTool("find_order", `{"id":"A"}`), aitest.Text("Shipped now."))
	var kinds []string
	for e, err := range ai.StreamText(ctx, m, ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(3)) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, strings.TrimPrefix(fmt.Sprintf("%T", e), "ai."))
	}
	want := "TextDelta ToolCallStart ToolCallDelta ToolCallEnd ToolResult StepFinish TextDelta TextDelta StepFinish Finish"
	if got := strings.Join(kinds, " "); got != want {
		t.Errorf("events:\n got %s\nwant %s", got, want)
	}
}

func TestStreamTextStopsWhenConsumerBreaks(t *testing.T) {
	m := aitest.Func(func(*ai.Request) aitest.Reply { return aitest.CallTool("find_order", `{"id":"A"}`) })
	calls := 0
	n := 0
	for _, err := range ai.StreamText(ctx, m, ai.User("x"), ai.WithTools(findOrder(&calls)), ai.WithMaxSteps(50)) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		if n == 2 {
			break
		}
	}
	if len(m.Requests()) != 1 {
		t.Errorf("model called %d times after the consumer stopped", len(m.Requests()))
	}
}

func deferredTool(name, desc string) ai.Tool {
	return ai.NewTool(name, desc, func(context.Context, struct{}) (string, error) { return name + " ok", nil }, ai.Deferred())
}

func TestToolSearchEmulation(t *testing.T) {
	var tools []ai.Tool
	for i := range 25 {
		tools = append(tools, deferredTool(fmt.Sprintf("tool_%d", i), fmt.Sprintf("Does thing number %d.", i)))
	}
	tools = append(tools, deferredTool("cancel_subscription", "Cancel a customer's subscription and stop billing."))
	calls := 0
	tools = append(tools, findOrder(&calls))
	m := aitest.NewModel(
		aitest.CallTool("search_tools", `{"query":"cancel subscription billing","limit":3}`),
		aitest.CallTool("cancel_subscription", `{}`),
		aitest.Text("cancelled"),
	)
	res, err := ai.GenerateText(ctx, m, ai.User("cancel me"), ai.WithTools(tools...), ai.WithMaxSteps(4))
	if err != nil {
		t.Fatal(err)
	}
	names := func(r *ai.Request) []string {
		var out []string
		for _, t := range r.Tools {
			out = append(out, t.Name())
		}
		return out
	}
	first := names(m.Requests()[0])
	if strings.Join(first, ",") != "search_tools,find_order" {
		t.Errorf("first step tools = %v, want search_tools and the eager tool", first)
	}
	if out := string(res.Steps[0].ToolResults[0].Output); !strings.Contains(out, `"name":"cancel_subscription"`) {
		t.Errorf("search result = %s", out)
	}
	second := names(m.Requests()[1])
	if len(second) != 3 || !slices.Contains(second, "cancel_subscription") {
		t.Errorf("second step tools = %v, want the found tool loaded", second)
	}
	if res.Text() != "cancelled" {
		t.Errorf("text = %q", res.Text())
	}
}

type city struct {
	Name       string `json:"name" validate:"required,min=1"`
	Population int    `json:"population" validate:"required,min=1"`
}

func TestGenerateObjectRepair(t *testing.T) {
	m := aitest.NewModel(aitest.Text(`{"name":"Paris","population":0}`), aitest.Text("```json\n{\"name\":\"Paris\",\"population\":2100000}\n```"))
	v, res, err := ai.GenerateObject[city](ctx, m, ai.User("capital of France"))
	if err != nil || v.Population != 2100000 {
		t.Fatalf("v %+v, err %v", v, err)
	}
	if m.Requests()[0].Output == nil || m.Requests()[0].Output.Name != "city" {
		t.Errorf("request output schema = %+v", m.Requests()[0].Output)
	}
	if len(res.Steps) != 2 {
		t.Errorf("steps = %d, want the repair step counted", len(res.Steps))
	}
	aitest.AssertPrompted(t, m, aitest.Contains("did not match the required JSON schema"), aitest.Contains("/population"))

	m = aitest.NewModel(aitest.Text(`{"name":""}`), aitest.Text(`nope`))
	_, _, err = ai.GenerateObject[city](ctx, ai.Failover(m, aitest.NewModel(aitest.Text("{}"))), ai.User("x"))
	var se *ai.SchemaError
	if !errors.As(err, &se) || ai.Failoverable(err) || se.Text != "nope" {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
	m = aitest.NewModel(aitest.Text(`{"name":""}`))
	_, _, err = ai.GenerateObject[city](ctx, m, ai.User("x"), ai.WithRepair(0))
	if !errors.As(err, &se) || len(se.Problems) == 0 {
		t.Fatalf("WithRepair(0): err = %v", err)
	}
}

func TestStreamObject(t *testing.T) {
	m := aitest.NewModel(aitest.Text(`{"name": "Paris", "population": 2100000}`))
	var snaps []ai.Partial[city]
	for p, err := range ai.StreamObject[city](ctx, m, ai.User("x")) {
		if err != nil {
			t.Fatal(err)
		}
		snaps = append(snaps, p)
	}
	last := snaps[len(snaps)-1]
	if !last.Done || last.Value.Population != 2100000 || last.Response == nil {
		t.Fatalf("last = %+v", last)
	}
	if len(snaps) < 3 || snaps[1].Value.Name != "Paris" || snaps[1].Value.Population != 0 || snaps[1].Done {
		t.Errorf("snapshots = %+v, want partial values before the end", snaps)
	}
}

func TestStreamObjectApprovalPause(t *testing.T) {
	calls := 0
	m := aitest.NewModel(aitest.CallTool("refund", `{"amount":5}`))
	var last ai.Partial[city]
	for p, err := range ai.StreamObject[city](ctx, m, ai.User("x"), ai.WithTools(refundTool(&calls, ai.RequireApproval())), ai.WithMaxSteps(3)) {
		if err != nil {
			t.Fatalf("approval pause must end cleanly: %v", err)
		}
		last = p
	}
	if !last.Done || last.Response == nil || last.Response.FinishReason != ai.FinishApproval || calls != 0 || len(m.Requests()) != 1 {
		t.Fatalf("last = %+v, calls %d, requests %d", last, calls, len(m.Requests()))
	}
}

type nativeSearch struct{ *aitest.Model }

func (nativeSearch) NativeToolSearch() bool { return true }

func TestNativeToolSearchGetsEveryTool(t *testing.T) {
	var tools []ai.Tool
	for i := range 21 {
		tools = append(tools, deferredTool(fmt.Sprintf("tool_%d", i), "x"))
	}
	m := nativeSearch{aitest.NewModel(aitest.Text("ok"))}
	if _, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tools...)); err != nil {
		t.Fatal(err)
	}
	req := m.Requests()[0]
	if !req.DeferTools || len(req.Tools) != 21 {
		t.Errorf("DeferTools %v, %d tools; want the provider to search all 21", req.DeferTools, len(req.Tools))
	}
	m = nativeSearch{aitest.NewModel(aitest.Text("ok"))}
	_, _ = ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(tools[:20]...))
	if m.Requests()[0].DeferTools {
		t.Error("DeferTools set at the threshold")
	}
}
