package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
)

// Step is one model call of a run, as middleware sees it before the call.
// Middleware may replace Model or change Request (its tools, its max
// tokens) for this step only.
type Step struct {
	Index   int
	Model   Model
	Request *Request
	// Usage is the run's usage before this step.
	Usage Usage
	// History lists the run's finished steps.
	History []StepResult
	Meta    map[string]string

	redactors []Redactor
}

// StepFunc runs one step.
type StepFunc func(ctx context.Context, s *Step) (*StepResult, error)

// Middleware wraps every step of a run.
type Middleware func(next StepFunc) StepFunc

func chain(base StepFunc, mws []Middleware) StepFunc {
	for i := len(mws) - 1; i >= 0; i-- {
		base = mws[i](base)
	}
	return base
}

// Limit is one bound of a Budget. It returns a non-nil error, usually from
// Stop, when the next step must not run.
type Limit func(s *Step) error

// Budget stops a run before a step that would go past any limit.
func Budget(limits ...Limit) Middleware {
	return func(next StepFunc) StepFunc {
		return func(ctx context.Context, s *Step) (*StepResult, error) {
			for _, l := range limits {
				if err := l(s); err != nil {
					return nil, err
				}
			}
			return next(ctx, s)
		}
	}
}

// MaxSteps stops a run before its step n+1. Unlike WithMaxSteps, reaching
// it is an error.
func MaxSteps(n int) Limit {
	return func(s *Step) error {
		if s.Index >= n {
			return Stop(fmt.Sprintf("budget: %d steps", n))
		}
		return nil
	}
}

// MaxInputTokens stops a run once it has used n input tokens.
func MaxInputTokens(n int) Limit {
	return func(s *Step) error {
		if s.Usage.Input >= n {
			return Stop(fmt.Sprintf("budget: %d of %d input tokens", s.Usage.Input, n))
		}
		return nil
	}
}

// MaxTotalTokens stops a run once it has used n tokens.
func MaxTotalTokens(n int) Limit {
	return func(s *Step) error {
		if t := s.Usage.Total(); t >= n {
			return Stop(fmt.Sprintf("budget: %d of %d tokens", t, n))
		}
		return nil
	}
}

// MaxCost stops a run once its steps cost usd or more under p. A step whose
// model p does not price stops the run, so a missing price never lets a run
// spend without bound.
func MaxCost(usd float64, p Pricing) Limit {
	return func(s *Step) error {
		total := 0.0
		for _, h := range s.History {
			c, ok := p.Cost(h.Model, h.Usage)
			if !ok {
				return Stop("budget: no price for model " + h.Model)
			}
			total += c
		}
		if total >= usd {
			return Stop(fmt.Sprintf("budget: cost $%.4f of $%.4f", total, usd))
		}
		return nil
	}
}

// Price is the cost of a model in US dollars per million tokens.
type Price struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// Pricing maps model IDs to prices. The app supplies it; Fletch ships no
// price table because prices change.
type Pricing map[string]Price

// Cost returns what usage u of model costs, and false when the model has
// no price.
func (p Pricing) Cost(model string, u Usage) (float64, bool) {
	pr, ok := p[model]
	if !ok {
		return 0, false
	}
	plainIn := u.Input - u.CacheRead - u.CacheWrite
	if plainIn < 0 {
		plainIn = 0
	}
	c := float64(plainIn)*pr.Input + float64(u.Output)*pr.Output +
		float64(u.CacheRead)*pr.CacheRead + float64(u.CacheWrite)*pr.CacheWrite
	return c / 1e6, true
}

// Guardrail checks what goes into and comes out of a model. Return a
// *GuardrailError, or any error, to refuse.
type Guardrail interface {
	CheckInput(ctx context.Context, msgs []Message) error
	CheckOutput(ctx context.Context, r *StepResult) error
}

// ToolCallGuardrail is a Guardrail that also checks each tool call a model
// asks for, before it runs.
type ToolCallGuardrail interface {
	CheckToolCall(ctx context.Context, call ToolCall) error
}

// Named is a Guardrail or Redactor that names itself in errors and traces.
type Named interface{ Name() string }

// Guard runs guardrails on each step's input, output, and tool calls. On a
// streamed run the output check runs after the step's text has streamed.
func Guard(gs ...Guardrail) Middleware {
	return func(next StepFunc) StepFunc {
		return func(ctx context.Context, s *Step) (*StepResult, error) {
			for _, g := range gs {
				if err := g.CheckInput(ctx, s.Request.Messages); err != nil {
					return nil, guardrailError(g, "input", err)
				}
			}
			res, err := next(ctx, s)
			if err != nil {
				return res, err
			}
			for _, g := range gs {
				if err := g.CheckOutput(ctx, res); err != nil {
					return res, guardrailError(g, "output", err)
				}
				tg, ok := g.(ToolCallGuardrail)
				if !ok {
					continue
				}
				for _, c := range res.Message.ToolCalls() {
					if err := tg.CheckToolCall(ctx, c); err != nil {
						return res, guardrailError(g, "tool", err)
					}
				}
			}
			return res, nil
		}
	}
}

func guardrailError(g Guardrail, stage string, err error) error {
	var ge *GuardrailError
	if errors.As(err, &ge) {
		if ge.Stage == "" {
			ge.Stage = stage
		}
		if ge.Name == "" {
			ge.Name = nameOf(g)
		}
		return ge
	}
	return &GuardrailError{Name: nameOf(g), Reason: err.Error(), Stage: stage}
}

func nameOf(v any) string {
	if n, ok := v.(Named); ok {
		return n.Name()
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.String()
}

// Redactor rewrites text to hide sensitive values.
type Redactor interface {
	Redact(ctx context.Context, s string) string
}

// RedactorFunc adapts a function to Redactor.
type RedactorFunc func(ctx context.Context, s string) string

// Redact calls f.
func (f RedactorFunc) Redact(ctx context.Context, s string) string { return f(ctx, s) }

// RedactScope says what a Redact middleware rewrites.
type RedactScope uint8

// The redaction scopes.
const (
	// RedactPrompt rewrites the prompt sent to the model, and what
	// observers see.
	RedactPrompt RedactScope = iota
	// RedactObserver rewrites only what observers see with content
	// capture on.
	RedactObserver
)

// Redact rewrites text with r. With RedactPrompt the model never sees the
// original text; with RedactObserver only traces and the dev dashboard are
// spared it.
func Redact(r Redactor, scope RedactScope) Middleware {
	return func(next StepFunc) StepFunc {
		return func(ctx context.Context, s *Step) (*StepResult, error) {
			s.redactors = append(s.redactors, r)
			if scope == RedactPrompt {
				req := s.Request.Clone()
				req.System = r.Redact(ctx, req.System)
				for i, m := range req.Messages {
					req.Messages[i] = redactMessage(ctx, []Redactor{r}, m)
				}
				s.Request = req
			}
			return next(ctx, s)
		}
	}
}

func redactString(ctx context.Context, rs []Redactor, s string) string {
	for _, r := range rs {
		s = r.Redact(ctx, s)
	}
	return s
}

func redactMessage(ctx context.Context, rs []Redactor, m Message) Message {
	if len(rs) == 0 {
		return m
	}
	parts := make([]Part, len(m.Parts))
	for i, p := range m.Parts {
		switch x := p.(type) {
		case Text:
			x.Text = redactString(ctx, rs, x.Text)
			parts[i] = x
		case Reasoning:
			x.Text = redactString(ctx, rs, x.Text)
			parts[i] = x
		case ToolCall:
			x.Args = redactJSON(ctx, rs, x.Args)
			parts[i] = x
		case ToolResult:
			x.Output = redactJSON(ctx, rs, x.Output)
			parts[i] = x
		default:
			parts[i] = p
		}
	}
	return Message{Role: m.Role, Parts: parts}
}

// redactJSON redacts the string values of a JSON document, keeping it
// valid JSON. A document that does not parse is redacted as one string.
func redactJSON(ctx context.Context, rs []Redactor, raw json.RawMessage) json.RawMessage {
	if len(rs) == 0 || len(raw) == 0 {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		b, _ := json.Marshal(redactString(ctx, rs, string(raw)))
		return b
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return redactString(ctx, rs, x)
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = walk(x[k])
			}
		}
		return v
	}
	b, err := json.Marshal(walk(v))
	if err != nil {
		return raw
	}
	return b
}

// RouteModel picks each step's model. Returning nil keeps the step's
// model.
func RouteModel(fn func(s *Step) Model) Middleware {
	return func(next StepFunc) StepFunc {
		return func(ctx context.Context, s *Step) (*StepResult, error) {
			if m := fn(s); m != nil {
				s.Model = m
			}
			return next(ctx, s)
		}
	}
}
