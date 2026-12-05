package obs

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/fletchhq/fletch/ai"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// AIOption configures AIObserver.
type AIOption func(*aiObserver)

// WithAIContentRedactor sets the redactor applied to prompts, answers, and
// tool input and output before they become span attributes. Default
// PHIRedactor. Content reaches the observer only from runs with
// ai.WithContentCapture.
func WithAIContentRedactor(r ai.Redactor) AIOption {
	return func(o *aiObserver) {
		if r != nil {
			o.redact = r
		}
	}
}

// AIObserver traces AI runs with the OpenTelemetry GenAI semantic
// conventions: a span per run, a "chat <model>" client span per model call,
// and an "execute_tool <name>" span per tool call, children of the request
// or job span in the context. It also counts tokens, steps, tool calls,
// failovers, guardrail trips, and approvals in the Prometheus metrics.
//
// Prompts and answers are recorded only for runs with
// ai.WithContentCapture, and then only after redaction.
func (p *Provider) AIObserver(opts ...AIOption) ai.Observer {
	o := &aiObserver{p: p, redact: PHIRedactor()}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

type aiObserver struct {
	p      *Provider
	redact ai.Redactor
}

func (o *aiObserver) text(ctx context.Context, s string) string { return o.redact.Redact(ctx, s) }

// messagesJSON encodes messages in the GenAI semconv shape: role plus
// parts, with every text redacted.
func (o *aiObserver) messagesJSON(ctx context.Context, msgs []ai.Message) string {
	type part struct {
		Type      string `json:"type"`
		Content   string `json:"content,omitempty"`
		ID        string `json:"id,omitempty"`
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
		Response  string `json:"response,omitempty"`
	}
	type message struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	out := make([]message, 0, len(msgs))
	for _, m := range msgs {
		mm := message{Role: string(m.Role), Parts: []part{}}
		for _, p := range m.Parts {
			switch x := p.(type) {
			case ai.Text:
				mm.Parts = append(mm.Parts, part{Type: "text", Content: o.text(ctx, x.Text)})
			case ai.Reasoning:
				mm.Parts = append(mm.Parts, part{Type: "reasoning", Content: o.text(ctx, x.Text)})
			case ai.ToolCall:
				mm.Parts = append(mm.Parts, part{Type: "tool_call", ID: x.ID, Name: x.Name, Arguments: o.text(ctx, string(x.Args))})
			case ai.ToolResult:
				mm.Parts = append(mm.Parts, part{Type: "tool_call_response", ID: x.CallID, Response: o.text(ctx, string(x.Output))})
			default:
				mm.Parts = append(mm.Parts, part{Type: "blob"})
			}
		}
		out = append(out, mm)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (o *aiObserver) StartRun(ctx context.Context, r ai.RunInfo) (context.Context, func(ai.RunEnd)) {
	ctx, span := o.p.tracer.Start(ctx, "ai."+r.Operation, trace.WithAttributes(
		attribute.String("gen_ai.operation.name", r.Operation),
		attribute.String("gen_ai.provider.name", r.Provider),
		attribute.String("gen_ai.request.model", r.Model),
		attribute.String("fletch.ai.run_id", r.RunID)))
	return ctx, func(e ai.RunEnd) {
		span.SetAttributes(
			attribute.Int("gen_ai.usage.input_tokens", e.Usage.Input),
			attribute.Int("gen_ai.usage.output_tokens", e.Usage.Output),
			attribute.Int("fletch.ai.steps", e.Steps))
		if e.FinishReason != "" {
			span.SetAttributes(attribute.StringSlice("gen_ai.response.finish_reasons", []string{string(e.FinishReason)}))
		}
		if e.Output != "" {
			span.SetAttributes(attribute.String("fletch.ai.output", o.text(ctx, e.Output)))
		}
		o.p.endSpan(span, e.Err)
	}
}

func (o *aiObserver) StartStep(ctx context.Context, s ai.StepInfo) (context.Context, func(ai.StepEnd)) {
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.provider.name", s.Provider),
		attribute.String("gen_ai.request.model", s.Model),
		attribute.Int("fletch.ai.step", s.Index),
	}
	if s.MaxTokens > 0 {
		attrs = append(attrs, attribute.Int("gen_ai.request.max_tokens", s.MaxTokens))
	}
	if s.Temperature != nil {
		attrs = append(attrs, attribute.Float64("gen_ai.request.temperature", *s.Temperature))
	}
	if s.System != "" {
		attrs = append(attrs, attribute.String("gen_ai.system_instructions", o.text(ctx, s.System)))
	}
	if s.Messages != nil {
		attrs = append(attrs, attribute.String("gen_ai.input.messages", o.messagesJSON(ctx, s.Messages)))
	}
	ctx, span := o.p.tracer.Start(ctx, "chat "+s.Model, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	start := time.Now()
	return ctx, func(e ai.StepEnd) {
		m := o.p.metrics
		m.aiStepDur.observe(time.Since(start).Seconds(), e.Provider, e.Model)
		m.aiSteps.add(1, e.Provider, e.Model, status(e.Err))
		for kind, n := range map[string]int{"input": e.Usage.Input, "output": e.Usage.Output, "cache_read": e.Usage.CacheRead, "cache_write": e.Usage.CacheWrite, "reasoning": e.Usage.Reasoning} {
			if n > 0 {
				m.aiTokens.add(float64(n), e.Provider, e.Model, kind)
			}
		}
		span.SetAttributes(
			attribute.String("gen_ai.response.model", e.Model),
			attribute.Int("gen_ai.usage.input_tokens", e.Usage.Input),
			attribute.Int("gen_ai.usage.output_tokens", e.Usage.Output))
		if e.Usage.CacheRead > 0 {
			span.SetAttributes(attribute.Int("gen_ai.usage.cache_read.input_tokens", e.Usage.CacheRead))
		}
		if e.FinishReason != "" {
			span.SetAttributes(attribute.StringSlice("gen_ai.response.finish_reasons", []string{string(e.FinishReason)}))
		}
		if e.Output != nil {
			span.SetAttributes(attribute.String("gen_ai.output.messages", o.messagesJSON(ctx, []ai.Message{*e.Output})))
		}
		if e.Err != nil {
			var pe *ai.ProviderError
			if errors.As(e.Err, &pe) {
				span.SetAttributes(attribute.String("error.type", pe.Code), attribute.Int("http.response.status_code", pe.Status))
			}
		}
		o.p.endSpan(span, e.Err)
	}
}

func (o *aiObserver) StartTool(ctx context.Context, t ai.ToolInfo) (context.Context, func(ai.ToolEnd)) {
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", t.Name),
		attribute.String("gen_ai.tool.call.id", t.CallID),
	}
	if t.Args != nil {
		attrs = append(attrs, attribute.String("gen_ai.tool.call.arguments", o.text(ctx, string(t.Args))))
	}
	ctx, span := o.p.tracer.Start(ctx, "execute_tool "+t.Name, trace.WithAttributes(attrs...))
	return ctx, func(e ai.ToolEnd) {
		outcome := "ok"
		switch {
		case e.Err != nil:
			outcome = "error"
		case e.IsError:
			outcome = "tool_error"
			span.SetStatus(codes.Error, "tool returned an error")
		}
		o.p.metrics.aiToolCalls.add(1, t.Name, outcome)
		if e.Output != nil {
			span.SetAttributes(attribute.String("gen_ai.tool.call.result", o.text(ctx, string(e.Output))))
		}
		o.p.endSpan(span, e.Err)
	}
}

func (o *aiObserver) Notice(ctx context.Context, n ai.Notice) {
	m := o.p.metrics
	attrs := []attribute.KeyValue{attribute.Int("fletch.ai.step", n.Step)}
	switch n.Kind {
	case ai.NoticeFailover:
		m.aiFailovers.add(1, n.From, n.To)
		attrs = append(attrs, attribute.String("fletch.ai.failover.from", n.From), attribute.String("fletch.ai.failover.to", n.To))
	case ai.NoticeGuardrail:
		m.aiGuardrails.add(1)
	case ai.NoticeApproval:
		m.aiApprovals.add(1, "requested")
	case ai.NoticeApprovalResolved:
		outcome := "rejected"
		if n.Approved {
			outcome = "approved"
		}
		m.aiApprovals.add(1, outcome)
		attrs = append(attrs, attribute.Bool("fletch.ai.approved", n.Approved))
	case ai.NoticeStopped:
		m.aiStops.add(1)
	}
	if n.Approval != nil {
		attrs = append(attrs, attribute.String("gen_ai.tool.name", n.Approval.Tool), attribute.String("gen_ai.tool.call.id", n.Approval.ID))
	}
	if n.Err != nil {
		msg := n.Err.Error()
		if o.p.cfg.redactErr != nil {
			msg = o.p.cfg.redactErr(n.Err)
		}
		attrs = append(attrs, attribute.String("error.message", o.text(ctx, msg)))
	}
	trace.SpanFromContext(ctx).AddEvent("fletch.ai."+string(n.Kind), trace.WithAttributes(attrs...))
}

// phiPatterns match values that identify a person in free text.
var phiPatterns = []*regexp.Regexp{
	regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`),
	regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`),
	regexp.MustCompile(`\b(?:\d[ -]?){12,18}\d\b`),
	regexp.MustCompile(`(?:\+?1[ .\-]?)?\(?\b\d{3}\)?[ .\-]?\d{3}[ .\-]?\d{4}\b`),
	regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
	regexp.MustCompile(`\b(?:0?[1-9]|1[0-2])/(?:0?[1-9]|[12]\d|3[01])/(?:19|20)\d{2}\b`),
}

// PHIRedactor returns an ai.Redactor that replaces email addresses, US
// Social Security numbers, card and account numbers, phone numbers, IPv4
// addresses, and m/d/yyyy dates with RedactedText. It catches common
// identifiers in free text; it is not a full de-identification under
// HIPAA, so keep structured PHI in obs.Sensitive values as well.
func PHIRedactor() ai.Redactor { return phiRedactor{} }

type phiRedactor struct{}

func (phiRedactor) Name() string { return "phi" }

func (phiRedactor) Redact(_ context.Context, s string) string {
	for _, re := range phiPatterns {
		s = re.ReplaceAllString(s, RedactedText)
	}
	return s
}
