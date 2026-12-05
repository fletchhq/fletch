// Package aitest tests code that uses package ai: a scripted fake Model,
// assertions on what it was asked, HTTP record and replay for drivers, and
// ModelContract, the suite every driver passes.
package aitest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"

	"github.com/fletchhq/fletch/ai"
)

// Reply is one scripted answer, or part of one: text, tool calls, or an
// error.
type Reply struct {
	Text      string
	Reasoning string
	Calls     []ai.ToolCall
	// Usage defaults to 10 input and 5 output tokens.
	Usage  ai.Usage
	Finish ai.FinishReason
	Err    error
}

// Text answers with s.
func Text(s string) Reply { return Reply{Text: s} }

// CallTool asks for one tool call with JSON arguments.
func CallTool(name, args string) Reply {
	return Reply{Calls: []ai.ToolCall{{Name: name, Args: json.RawMessage(args)}}}
}

// Object answers with v encoded as JSON.
func Object(v any) Reply {
	b, err := json.Marshal(v)
	if err != nil {
		return Reply{Err: err}
	}
	return Reply{Text: string(b)}
}

// Error fails the call with err. A sentinel such as ai.ErrRateLimited is
// wrapped in an *ai.ProviderError.
func Error(err error) Reply { return Reply{Err: err} }

// WithUsage sets the reply's token counts.
func (r Reply) WithUsage(u ai.Usage) Reply { r.Usage = u; return r }

// Model is a fake ai.Model that answers from a script and records every
// request. It is safe for concurrent use.
type Model struct {
	mu       sync.Mutex
	provider string
	id       string
	turns    []Reply
	fn       func(*ai.Request) Reply
	next     int
	ids      int
	requests []*ai.Request
	calls    []ai.ToolCall
}

// NewModel returns a Model that gives one turn per call. Replies group
// into turns: a CallTool joins the turn before it, so Text then CallTool is
// one answer that says something and calls a tool. A call past the script
// fails.
func NewModel(replies ...Reply) *Model {
	m := &Model{provider: "aitest", id: "fake"}
	for _, r := range replies {
		if n := len(m.turns); n > 0 && r.Text == "" && r.Reasoning == "" && r.Err == nil && len(r.Calls) > 0 && m.turns[n-1].Err == nil {
			last := &m.turns[n-1]
			last.Calls = append(append([]ai.ToolCall(nil), last.Calls...), r.Calls...)
			continue
		}
		m.turns = append(m.turns, r)
	}
	return m
}

// Func returns a Model that answers each request with fn.
func Func(fn func(r *ai.Request) Reply) *Model {
	return &Model{provider: "aitest", id: "fake", fn: fn}
}

// Fail returns a Model whose every call fails with err.
func Fail(err error) *Model {
	return Func(func(*ai.Request) Reply { return Reply{Err: err} })
}

// As sets the model's provider and ID, for failover and routing tests.
func (m *Model) As(provider, id string) *Model {
	m.provider, m.id = provider, id
	return m
}

// Provider returns the provider name, "aitest" by default.
func (m *Model) Provider() string { return m.provider }

// ID returns the model ID, "fake" by default.
func (m *Model) ID() string { return m.id }

// Requests returns the requests made so far.
func (m *Model) Requests() []*ai.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*ai.Request(nil), m.requests...)
}

// ToolCalls returns the tool calls the model has asked for.
func (m *Model) ToolCalls() []ai.ToolCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.ToolCall(nil), m.calls...)
}

func (m *Model) answer(req *ai.Request) (*ai.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, req.Clone())
	var r Reply
	switch {
	case m.fn != nil:
		r = m.fn(req)
	case m.next < len(m.turns):
		r = m.turns[m.next]
		m.next++
	default:
		return nil, fmt.Errorf("aitest: model %s/%s called %d times, script has %d turns", m.provider, m.id, len(m.requests), len(m.turns))
	}
	if r.Err != nil {
		return nil, m.providerError(r.Err)
	}
	msg := ai.Message{Role: ai.RoleAssistant}
	if r.Reasoning != "" {
		msg.Parts = append(msg.Parts, ai.Reasoning{Text: r.Reasoning})
	}
	if r.Text != "" {
		msg.Parts = append(msg.Parts, ai.Text{Text: r.Text})
	}
	for _, c := range r.Calls {
		if c.ID == "" {
			m.ids++
			c.ID = fmt.Sprintf("call_%d", m.ids)
		}
		if len(c.Args) == 0 {
			c.Args = json.RawMessage("{}")
		}
		m.calls = append(m.calls, c)
		msg.Parts = append(msg.Parts, c)
	}
	finish := r.Finish
	if finish == "" {
		finish = ai.FinishStop
		if len(r.Calls) > 0 {
			finish = ai.FinishToolCalls
		}
	}
	u := r.Usage
	if u == (ai.Usage{}) {
		u = ai.Usage{Input: 10, Output: 5}
	}
	return &ai.Response{Message: msg, FinishReason: finish, Usage: u}, nil
}

func (m *Model) providerError(err error) error {
	var pe *ai.ProviderError
	if errors.As(err, &pe) {
		return err
	}
	for _, s := range []error{ai.ErrRateLimited, ai.ErrOverloaded, ai.ErrInsufficientCredits, ai.ErrContextLength, ai.ErrInvalidRequest, ai.ErrContentFiltered} {
		if errors.Is(err, s) {
			status := map[error]int{ai.ErrRateLimited: 429, ai.ErrOverloaded: 529, ai.ErrInsufficientCredits: 402}[s]
			if status == 0 {
				status = 400
			}
			return &ai.ProviderError{Provider: m.provider, Model: m.id, Status: status, Err: s}
		}
	}
	return err
}

// Generate answers with the next turn.
func (m *Model) Generate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.answer(req)
}

// Stream answers with the next turn, as words of text, then each tool call
// in three events, then Finish.
func (m *Model) Stream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Event, error] {
	return func(yield func(ai.Event, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		res, err := m.answer(req)
		if err != nil {
			yield(nil, err)
			return
		}
		for _, p := range res.Message.Parts {
			switch x := p.(type) {
			case ai.Reasoning:
				if !yield(ai.ReasoningDelta{Text: x.Text}, nil) {
					return
				}
			case ai.Text:
				for _, w := range splitWords(x.Text) {
					if !yield(ai.TextDelta{Text: w}, nil) {
						return
					}
				}
			case ai.ToolCall:
				if !yield(ai.ToolCallStart{ID: x.ID, Name: x.Name}, nil) ||
					!yield(ai.ToolCallDelta{ID: x.ID, Args: string(x.Args)}, nil) ||
					!yield(ai.ToolCallEnd{Call: x}, nil) {
					return
				}
			}
		}
		yield(ai.Finish{Response: res}, nil)
	}
}

// splitWords splits s after each space, so the pieces join back to s.
func splitWords(s string) []string {
	var out []string
	for s != "" {
		i := strings.IndexByte(s, ' ')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}
