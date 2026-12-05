package obs_test

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/obs"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func aiRun(t *testing.T, opts ...ai.Option) (spans, string) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	p := obs.New(obs.WithTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))))
	lookup := ai.NewTool("find_patient", "", func(_ context.Context, in struct {
		Email string `json:"email"`
	}) (string, error) {
		return "found " + in.Email, nil
	})
	primary := aitest.Fail(ai.ErrOverloaded).As("p", "big")
	m := aitest.NewModel(aitest.CallTool("find_patient", `{"email":"ann@example.com"}`), aitest.Text("Call 555-123-4567.")).As("p", "small")
	approve := ai.ApproverFunc(func(context.Context, ai.ApprovalRequest) (ai.ApprovalDecision, error) {
		return ai.ApprovalDecision{Approved: true}, nil
	})
	gated := ai.NewTool("noop", "", func(context.Context, struct{}) (string, error) { return "", nil }, ai.RequireApproval())
	opts = append([]ai.Option{ai.WithTools(lookup, gated), ai.WithMaxSteps(2), ai.WithObserver(p.AIObserver()), ai.WithApprover(approve)}, opts...)
	if _, err := ai.GenerateText(context.Background(), ai.Failover(primary, m), ai.User("Find ann@example.com, SSN 123-45-6789"), opts...); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	p.MetricsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(w.Body)
	return spans(rec.Ended()), string(b)
}

func TestAIObserverSpansAndMetrics(t *testing.T) {
	ss, metrics := aiRun(t)
	run := ss.one(t, "ai.generate_text", nil)
	step := ss.one(t, "chat big", withAttr("fletch.ai.step", "0"))
	if step.Parent().SpanID() != run.SpanContext().SpanID() {
		t.Error("step span is not a child of the run span")
	}
	if attr(step, "gen_ai.provider.name") != "p" || attr(step, "gen_ai.request.model") != "big" || attr(step, "gen_ai.response.model") != "small" || attr(step, "gen_ai.usage.input_tokens") != "10" {
		t.Errorf("step attributes = %v", step.Attributes())
	}
	tool := ss.child(t, run, "execute_tool find_patient")
	if attr(tool, "gen_ai.operation.name") != "execute_tool" || attr(tool, "gen_ai.tool.call.id") == "" {
		t.Errorf("tool attributes = %v", tool.Attributes())
	}
	for _, s := range ss {
		for _, kv := range s.Attributes() {
			if strings.Contains(kv.Value.String(), "ann@example.com") || strings.Contains(kv.Value.String(), "Call 555") {
				t.Errorf("span %s records content without capture: %s", s.Name(), kv.Key)
			}
		}
	}
	var events []string
	for _, e := range step.Events() {
		events = append(events, e.Name)
	}
	if !strings.Contains(strings.Join(events, ","), "fletch.ai.failover") {
		t.Errorf("step events = %v", events)
	}
	for _, want := range []string{
		`fletch_ai_tokens_total{provider="p",model="small",kind="input"} 20`,
		`fletch_ai_steps_total{provider="p",model="small",status="ok"} 2`,
		`fletch_ai_failovers_total{from="p/big",to="p/small"} 2`,
		`fletch_ai_tool_calls_total{tool="find_patient",status="ok"} 1`,
		`fletch_ai_step_duration_seconds_count{provider="p",model="small"} 2`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestAIObserverRedactsCapturedContent(t *testing.T) {
	ss, _ := aiRun(t, ai.WithContentCapture())
	step := ss.one(t, "chat big", withAttr("fletch.ai.step", "0"))
	in := attr(step, "gen_ai.input.messages")
	if in == "" || strings.Contains(in, "ann@example.com") || strings.Contains(in, "123-45-6789") || !strings.Contains(in, obs.RedactedText) {
		t.Errorf("input messages = %s", in)
	}
	tool := ss.one(t, "execute_tool find_patient", nil)
	if a := attr(tool, "gen_ai.tool.call.arguments"); a == "" || strings.Contains(a, "ann@") {
		t.Errorf("tool arguments = %s", a)
	}
	final := ss.one(t, "chat big", withAttr("fletch.ai.step", "1"))
	if out := attr(final, "gen_ai.output.messages"); strings.Contains(out, "555-123-4567") || !strings.Contains(out, "Call") {
		t.Errorf("output messages = %s", out)
	}
}

func TestPHIRedactor(t *testing.T) {
	r := obs.PHIRedactor()
	var _ ai.Redactor = r
	got := r.Redact(context.Background(), "Ann (ann.lee@clinic.org, 555-867-5309, SSN 123-45-6789, DOB 4/12/1980, card 4111 1111 1111 1111, ip 10.0.0.12) has diabetes")
	for _, leak := range []string{"ann.lee@", "867-5309", "123-45-6789", "4/12/1980", "4111", "10.0.0.12"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q leaks %q", got, leak)
		}
	}
	if !strings.HasPrefix(got, "Ann (") || !strings.HasSuffix(got, "has diabetes") {
		t.Errorf("redacted too much: %q", got)
	}
}

func TestAIContentRedactorNilDoesNotPanic(t *testing.T) {
	p := obs.New()
	o := p.AIObserver(obs.WithAIContentRedactor(nil))
	m := aitest.NewModel(aitest.Text("ok"))
	if _, err := ai.GenerateText(context.Background(), m, ai.User("hi"), ai.WithObserver(o), ai.WithContentCapture()); err != nil {
		t.Fatal(err)
	}
}
