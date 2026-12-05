// Package airec records recent AI runs in memory for the dev dashboard. A
// Recorder is an ai.Observer; its Panel method serves the AI panel:
//
//	rec := airec.New(100)
//	fletch.WithDevDashboard(fletch.DevDashboard{Panels: []fletch.DevPanel{
//		{ID: "ai", Title: "AI", Data: rec.Panel, Action: rec.Action},
//	}})
//
// It holds prompt and tool content only when runs use ai.WithContentCapture,
// and then only after redaction.
package airec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ai"
)

// Recorder keeps the last n runs. It is safe for concurrent use.
type Recorder struct {
	mu      sync.Mutex
	n       int
	runs    []*run
	byID    map[string]*run
	pending map[string]*pending
	pricing ai.Pricing
	totals  totals
}

// Option configures New.
type Option func(*Recorder)

// WithPricing prices each run's steps for the panel's cost column.
func WithPricing(p ai.Pricing) Option { return func(r *Recorder) { r.pricing = p } }

// New returns a Recorder that keeps the last n runs (100 if n < 1).
func New(n int, opts ...Option) *Recorder {
	if n < 1 {
		n = 100
	}
	r := &Recorder{n: n, byID: map[string]*run{}, pending: map[string]*pending{}}
	for _, o := range opts {
		o(r)
	}
	return r
}

type usage struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
	Reasoning  int `json:"reasoning"`
}

func usageOf(u ai.Usage) usage {
	return usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning}
}

type step struct {
	Index        int               `json:"index"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	OffsetMS     float64           `json:"offset_ms"`
	DurationMS   float64           `json:"duration_ms"`
	Usage        usage             `json:"usage"`
	Cost         *float64          `json:"cost,omitempty"`
	FinishReason string            `json:"finish_reason,omitempty"`
	Tools        []string          `json:"tools,omitempty"`
	Error        string            `json:"error,omitempty"`
	Prompt       []json.RawMessage `json:"prompt,omitempty"`
	Output       string            `json:"output,omitempty"`
	running      bool
	start        time.Time
}

type toolCall struct {
	Step       int             `json:"step"`
	CallID     string          `json:"call_id"`
	Name       string          `json:"name"`
	Args       json.RawMessage `json:"args,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
	IsError    bool            `json:"is_error"`
	Error      string          `json:"error,omitempty"`
	DurationMS float64         `json:"duration_ms"`
	Running    bool            `json:"running"`
}

type notice struct {
	Kind     string `json:"kind"`
	Step     int    `json:"step"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Approved *bool  `json:"approved,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type run struct {
	ID           string            `json:"id"`
	Operation    string            `json:"operation"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	Start        time.Time         `json:"start"`
	DurationMS   float64           `json:"duration_ms"`
	Status       string            `json:"status"`
	FinishReason string            `json:"finish_reason,omitempty"`
	Error        string            `json:"error,omitempty"`
	Usage        usage             `json:"usage"`
	Cost         *float64          `json:"cost,omitempty"`
	Meta         map[string]string `json:"meta,omitempty"`
	Output       string            `json:"output,omitempty"`
	Steps        []*step           `json:"steps"`
	Tools        []*toolCall       `json:"tools"`
	Notices      []notice          `json:"notices"`
}

type pending struct {
	ID          string          `json:"id"`
	RunID       string          `json:"run_id"`
	Tool        string          `json:"tool"`
	Args        json.RawMessage `json:"args,omitempty"`
	RequestedAt time.Time       `json:"requested_at"`
	// Resolvable is true while a Recorder.Approver waits on the call, so
	// the panel can approve or reject it.
	Resolvable bool `json:"resolvable"`
	decide     chan ai.ApprovalDecision
}

type totals struct {
	Runs       int     `json:"runs"`
	Steps      int     `json:"steps"`
	ToolCalls  int     `json:"tool_calls"`
	Input      int     `json:"input_tokens"`
	Output     int     `json:"output_tokens"`
	Cost       float64 `json:"cost"`
	Failovers  int     `json:"failovers"`
	Guardrails int     `json:"guardrail_trips"`
	Errors     int     `json:"errors"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// StartRun records a run.
func (r *Recorder) StartRun(ctx context.Context, i ai.RunInfo) (context.Context, func(ai.RunEnd)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn := &run{ID: i.RunID, Operation: i.Operation, Provider: i.Provider, Model: i.Model, Start: i.Start, Status: "running", Meta: i.Meta, Steps: []*step{}, Tools: []*toolCall{}, Notices: []notice{}}
	r.runs = append(r.runs, rn)
	r.byID[rn.ID] = rn
	r.totals.Runs++
	if len(r.runs) > r.n {
		old := r.runs[0]
		r.runs = r.runs[1:]
		delete(r.byID, old.ID)
	}
	return ctx, func(e ai.RunEnd) {
		r.mu.Lock()
		defer r.mu.Unlock()
		rn.DurationMS = ms(e.Duration)
		rn.FinishReason = string(e.FinishReason)
		rn.Usage = usageOf(e.Usage)
		rn.Output = e.Output
		switch {
		case e.Err != nil:
			rn.Status = "error"
			rn.Error = e.Err.Error()
			r.totals.Errors++
		case e.FinishReason == ai.FinishApproval:
			rn.Status = "awaiting_approval"
		default:
			rn.Status = "ok"
		}
		if r.pricing != nil && len(rn.Steps) > 0 {
			total, ok := 0.0, true
			for _, s := range rn.Steps {
				if s.Cost == nil {
					ok = false
					continue
				}
				total += *s.Cost
			}
			if ok {
				rn.Cost = &total
			}
		}
	}
}

// StartStep records a model call.
func (r *Recorder) StartStep(ctx context.Context, i ai.StepInfo) (context.Context, func(ai.StepEnd)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &step{Index: i.Index, Provider: i.Provider, Model: i.Model, Tools: i.Tools, running: true, start: time.Now()}
	for _, m := range i.Messages {
		s.Prompt = append(s.Prompt, encodeMessage(m))
	}
	rn := r.byID[i.RunID]
	if rn != nil {
		s.OffsetMS = ms(s.start.Sub(rn.Start))
		rn.Steps = append(rn.Steps, s)
	}
	r.totals.Steps++
	return ctx, func(e ai.StepEnd) {
		r.mu.Lock()
		defer r.mu.Unlock()
		s.running = false
		s.Provider, s.Model = e.Provider, e.Model
		s.DurationMS = ms(e.Duration)
		s.Usage = usageOf(e.Usage)
		s.FinishReason = string(e.FinishReason)
		if e.Err != nil {
			s.Error = e.Err.Error()
		}
		if e.Output != nil {
			s.Output = e.Output.Text()
		}
		r.totals.Input += e.Usage.Input
		r.totals.Output += e.Usage.Output
		if r.pricing != nil {
			if c, ok := r.pricing.Cost(e.Model, e.Usage); ok {
				s.Cost = &c
				r.totals.Cost += c
			}
		}
	}
}

// StartTool records a tool call.
func (r *Recorder) StartTool(ctx context.Context, i ai.ToolInfo) (context.Context, func(ai.ToolEnd)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tc := &toolCall{Step: i.Step, CallID: i.CallID, Name: i.Name, Args: i.Args, Running: true}
	if rn := r.byID[i.RunID]; rn != nil {
		rn.Tools = append(rn.Tools, tc)
	}
	r.totals.ToolCalls++
	return ctx, func(e ai.ToolEnd) {
		r.mu.Lock()
		defer r.mu.Unlock()
		tc.Running = false
		tc.Output, tc.IsError, tc.DurationMS = e.Output, e.IsError, ms(e.Duration)
		if e.Err != nil {
			tc.Error = e.Err.Error()
		}
	}
}

// Notice records failovers, guardrail trips, approvals, stops, and repairs.
func (r *Recorder) Notice(_ context.Context, n ai.Notice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nt := notice{Kind: string(n.Kind), Step: n.Step, From: n.From, To: n.To, Reason: n.Reason}
	if n.Approval != nil {
		nt.Tool = n.Approval.Tool
	}
	switch n.Kind {
	case ai.NoticeFailover:
		r.totals.Failovers++
	case ai.NoticeGuardrail:
		r.totals.Guardrails++
	case ai.NoticeApproval:
		p := r.pending[n.Approval.ID]
		if p == nil {
			p = &pending{ID: n.Approval.ID}
			r.pending[p.ID] = p
		}
		p.RunID, p.Tool, p.Args, p.RequestedAt = n.RunID, n.Approval.Tool, n.Approval.Args, time.Now()
	case ai.NoticeApprovalResolved:
		approved := n.Approved
		nt.Approved = &approved
		if n.Approval != nil {
			delete(r.pending, n.Approval.ID)
		}
	}
	if rn := r.byID[n.RunID]; rn != nil {
		rn.Notices = append(rn.Notices, nt)
	}
}

func encodeMessage(m ai.Message) json.RawMessage {
	type part struct {
		Type   string          `json:"type"`
		Text   string          `json:"text,omitempty"`
		Name   string          `json:"name,omitempty"`
		ID     string          `json:"id,omitempty"`
		Args   json.RawMessage `json:"args,omitempty"`
		Output json.RawMessage `json:"output,omitempty"`
	}
	out := struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}{Role: string(m.Role)}
	for _, p := range m.Parts {
		switch x := p.(type) {
		case ai.Text:
			out.Parts = append(out.Parts, part{Type: "text", Text: x.Text})
		case ai.Reasoning:
			out.Parts = append(out.Parts, part{Type: "reasoning", Text: x.Text})
		case ai.ToolCall:
			out.Parts = append(out.Parts, part{Type: "tool_call", Name: x.Name, ID: x.ID, Args: x.Args})
		case ai.ToolResult:
			out.Parts = append(out.Parts, part{Type: "tool_result", Name: x.Name, ID: x.CallID, Output: x.Output})
		case ai.Image:
			out.Parts = append(out.Parts, part{Type: "image"})
		case ai.File:
			out.Parts = append(out.Parts, part{Type: "file", Name: x.Name})
		case ai.Audio:
			out.Parts = append(out.Parts, part{Type: "audio"})
		}
	}
	b, _ := json.Marshal(out)
	return b
}

// panelData is what Panel serves: runs newest first, pending approvals,
// and totals since the Recorder started.
type panelData struct {
	Kind    string     `json:"kind"`
	Totals  totals     `json:"totals"`
	Runs    []*run     `json:"runs"`
	Pending []*pending `json:"pending"`
}

// Panel returns the dev dashboard panel data. Its signature matches
// fletch.DevPanel.Data.
func (r *Recorder) Panel(*http.Request) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := json.Marshal(r.snapshot())
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func (r *Recorder) snapshot() panelData {
	d := panelData{Kind: "ai", Totals: r.totals, Runs: make([]*run, 0, len(r.runs)), Pending: []*pending{}}
	for i := len(r.runs) - 1; i >= 0; i-- {
		rn := r.runs[i]
		if rn.Status == "running" {
			rn.DurationMS = ms(time.Since(rn.Start))
			var u usage
			for _, s := range rn.Steps {
				u.Input, u.Output = u.Input+s.Usage.Input, u.Output+s.Usage.Output
				u.CacheRead, u.CacheWrite, u.Reasoning = u.CacheRead+s.Usage.CacheRead, u.CacheWrite+s.Usage.CacheWrite, u.Reasoning+s.Usage.Reasoning
			}
			rn.Usage = u
		}
		for _, s := range rn.Steps {
			if s.running {
				s.DurationMS = ms(time.Since(s.start))
			}
		}
		d.Runs = append(d.Runs, rn)
	}
	for _, p := range r.pending {
		d.Pending = append(d.Pending, p)
	}
	slices.SortFunc(d.Pending, func(a, b *pending) int { return a.RequestedAt.Compare(b.RequestedAt) })
	return d
}

// Approver returns an ai.Approver for development that waits until the
// dashboard (or Resolve) decides the call, or ctx ends.
func (r *Recorder) Approver() ai.Approver {
	return ai.ApproverFunc(func(ctx context.Context, req ai.ApprovalRequest) (ai.ApprovalDecision, error) {
		ch := make(chan ai.ApprovalDecision, 1)
		r.mu.Lock()
		p := r.pending[req.ID]
		if p == nil {
			p = &pending{ID: req.ID, Tool: req.Tool, RequestedAt: time.Now()}
			r.pending[req.ID] = p
		}
		p.Resolvable, p.decide = true, ch
		r.mu.Unlock()
		select {
		case d := <-ch:
			return d, nil
		case <-ctx.Done():
			r.mu.Lock()
			delete(r.pending, req.ID)
			r.mu.Unlock()
			return ai.ApprovalDecision{}, ctx.Err()
		}
	})
}

// ErrNotPending is returned by Resolve for a call no Approver waits on.
var ErrNotPending = errors.New("airec: no approval is waiting with that ID")

// Resolve decides a call a Recorder.Approver waits on.
func (r *Recorder) Resolve(id string, d ai.ApprovalDecision) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pending[id]
	if p == nil || p.decide == nil {
		return ErrNotPending
	}
	p.decide <- d
	p.decide = nil
	p.Resolvable = false
	return nil
}

// Action handles the panel's Approve and Reject buttons: a JSON body
// {"op": "approve"|"reject", "id": "...", "reason": "..."}. Its signature
// matches fletch.DevPanel.Action.
func (r *Recorder) Action(req *http.Request) (any, error) {
	var in struct {
		Op     string `json:"op"`
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&in); err != nil {
		return nil, fmt.Errorf("airec: bad action: %w", err)
	}
	var d ai.ApprovalDecision
	switch in.Op {
	case "approve":
		d.Approved = true
	case "reject":
		d.Reason = in.Reason
		if d.Reason == "" {
			d.Reason = "rejected in the dev dashboard"
		}
	default:
		return nil, fmt.Errorf("airec: unknown action %q", in.Op)
	}
	if err := r.Resolve(in.ID, d); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}
