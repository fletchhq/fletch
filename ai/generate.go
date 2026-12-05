package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/fletchhq/fletch/ai/schema"
)

// GenerateText runs the model on p, running the tools it calls, for up to
// WithMaxSteps model calls. The response is the last step's, with usage
// summed over all steps.
//
// On error the response, when not nil, holds the steps that finished: a
// stop from middleware returns both.
func GenerateText(ctx context.Context, m Model, p Prompt, opts ...Option) (*Response, error) {
	r, err := newRun(m, newConfig(opts), OpGenerateText, nil)
	if err != nil {
		return nil, err
	}
	return r.run(ctx, p.promptMessages())
}

// StreamText is GenerateText as a stream. It yields each step's content
// events, the results of the tools it runs, a StepFinish per step, and a
// final Finish with the whole response. Breaking out of the loop cancels
// the run.
func StreamText(ctx context.Context, m Model, p Prompt, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopped := false
		r, err := newRun(m, newConfig(opts), OpStreamText, func(e Event) bool {
			if stopped {
				return false
			}
			if !yield(e, nil) {
				stopped = true
				cancel()
				return false
			}
			return true
		})
		if err != nil {
			yield(nil, err)
			return
		}
		res, err := r.run(ctx, p.promptMessages())
		if stopped {
			return
		}
		if err != nil {
			yield(nil, err)
			return
		}
		yield(Finish{Response: res}, nil)
	}
}

// Collect drains a stream and returns its Finish response.
func Collect(seq iter.Seq2[Event, error]) (*Response, error) {
	var res *Response
	for e, err := range seq {
		if err != nil {
			return nil, err
		}
		if f, ok := e.(Finish); ok {
			res = f.Response
		}
	}
	if res == nil {
		return nil, errNoFinish
	}
	return res, nil
}

var errNoFinish = errors.New("ai: stream ended without a Finish event")

// errStreamStopped ends a run whose consumer stopped reading.
var errStreamStopped = errors.New("ai: stream consumer stopped")

type run struct {
	id         string
	op         string
	model      Model
	cfg        *config
	toolset    *Toolset
	search     *toolSearch
	obs        observers
	emit       func(Event) bool // nil for a run that does not stream
	output     *schema.Schema
	deferTools bool
	steps      []StepResult
	usage      Usage
	repairs    int
	redactors  []Redactor
	start      time.Time
	endRun     func(RunEnd)
	started    bool
	// msgs is the conversation so far, for a caller that continues it.
	msgs []Message
}

func newRun(m Model, cfg *config, op string, emit func(Event) bool) (*run, error) {
	ts, err := Tools(cfg.tools...)
	if err != nil {
		return nil, errors.Join(ErrInvalidRequest, err)
	}
	if ps := hostedProviders(cfg.tools); len(ps) > 0 && !acceptsHosted(m, ps) {
		return nil, fmt.Errorf("%w: a hosted tool of %v cannot run on %s", ErrInvalidRequest, ps, label(m))
	}
	r := &run{id: newID(), op: op, model: m, cfg: cfg, toolset: ts, obs: observers(cfg.observers), emit: emit}
	native := false
	if n, ok := m.(NativeToolSearch); ok {
		native = n.NativeToolSearch()
	}
	if d := ts.Deferred(); len(d) > cfg.searchThreshold && native {
		r.deferTools = true
	} else if len(d) > cfg.searchThreshold {
		if _, taken := ts.Lookup(SearchToolsName); taken {
			return nil, fmt.Errorf("%w: a tool is named %s", ErrInvalidRequest, SearchToolsName)
		}
		r.search = newToolSearch(d)
	}
	return r, nil
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// tools are the tools offered at the next step: every tool when no tool
// search is emulated; otherwise the eager ones, search_tools, and the
// deferred ones a search has loaded.
func (r *run) tools() []Tool {
	all := r.toolset.Tools()
	if r.search == nil {
		return all
	}
	out := []Tool{r.search}
	for _, t := range all {
		if !isDeferred(t) || r.search.loaded[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

func (r *run) send(e Event) bool {
	if r.emit == nil {
		return true
	}
	return r.emit(e)
}

func (r *run) notice(ctx context.Context, n Notice) {
	n.RunID = r.id
	r.obs.Notice(ctx, n)
}

// begin starts the run for observers once.
func (r *run) begin(ctx context.Context) context.Context {
	if r.started {
		return ctx
	}
	r.started = true
	r.start = time.Now()
	ctx, r.endRun = r.obs.StartRun(ctx, RunInfo{RunID: r.id, Operation: r.op, Provider: r.model.Provider(), Model: r.model.ID(), Meta: r.cfg.meta, Start: r.start})
	return ctx
}

func (r *run) finish(res *Response, err error) {
	if r.endRun == nil {
		return
	}
	e := RunEnd{Usage: r.usage, Steps: len(r.steps), Err: err, Duration: time.Since(r.start)}
	if res != nil {
		e.FinishReason = res.FinishReason
		if r.cfg.capture {
			e.Output = redactString(context.Background(), r.redactors, res.Text())
		}
	}
	r.endRun(e)
	r.endRun = nil
}

// run executes steps from msgs until the model stops calling tools, the
// step limit, an approval wait, or an error.
func (r *run) run(ctx context.Context, msgs []Message) (*Response, error) {
	ctx = r.begin(ctx)
	res, err := r.loop(ctx, msgs)
	r.finish(res, err)
	return res, err
}

func (r *run) response(last *StepResult, reason FinishReason) *Response {
	if last == nil {
		if len(r.steps) == 0 {
			return nil
		}
		last = &r.steps[len(r.steps)-1]
	}
	if reason == "" {
		reason = last.FinishReason
	}
	return &Response{Message: last.Message, FinishReason: reason, Usage: r.usage, Steps: append([]StepResult(nil), r.steps...)}
}

func (r *run) loop(ctx context.Context, msgs []Message) (*Response, error) {
	msgs = append([]Message(nil), msgs...)
	step := chain(r.callModel, r.cfg.middleware)
	for i := 0; i < r.cfg.maxSteps; i++ {
		req := &Request{
			System:      r.cfg.system,
			Messages:    msgs,
			Tools:       r.tools(),
			ToolChoice:  r.cfg.toolChoice,
			Output:      r.output,
			MaxTokens:   r.cfg.maxTokens,
			Temperature: r.cfg.temperature,
			Reasoning:   r.cfg.reasoning,
			Cache:       r.cfg.cache,
			Provider:    r.cfg.provider,
			DeferTools:  r.deferTools,
		}
		s := &Step{Index: len(r.steps), Model: r.model, Request: req, Usage: r.usage, History: append([]StepResult(nil), r.steps...), Meta: r.cfg.meta}
		res, err := step(ctx, s)
		r.redactors = s.redactors
		if err != nil {
			r.report(ctx, s.Index, err)
			if res != nil {
				r.usage = r.usage.Add(res.Usage)
				r.steps = append(r.steps, *res)
			}
			return r.response(nil, ""), err
		}
		r.usage = r.usage.Add(res.Usage)
		msgs = append(msgs, res.Message)
		r.msgs = msgs
		var calls []ToolCall
		for _, c := range res.Message.ToolCalls() {
			if !c.Hosted {
				calls = append(calls, c)
			}
		}
		if len(calls) == 0 {
			r.steps = append(r.steps, *res)
			if !r.send(StepFinish{Step: *res}) {
				return nil, errStreamStopped
			}
			return r.response(res, ""), nil
		}
		results, pending, err := r.runTools(ctx, s.Index, calls)
		res.ToolResults = results
		r.steps = append(r.steps, *res)
		if !r.send(StepFinish{Step: *res}) {
			return nil, errStreamStopped
		}
		if err != nil {
			return r.response(res, ""), err
		}
		if len(pending) > 0 {
			out := r.response(res, FinishApproval)
			out.Approvals = pending
			return out, nil
		}
		msgs = append(msgs, ToolMessage(results...))
		r.msgs = msgs
	}
	return r.response(nil, ""), nil
}

// report turns a step error into a notice.
func (r *run) report(ctx context.Context, step int, err error) {
	var ge *GuardrailError
	switch {
	case errors.As(err, &ge):
		r.notice(ctx, Notice{Kind: NoticeGuardrail, Step: step, Reason: ge.Name + ": " + ge.Reason, Err: err})
	case errors.Is(err, ErrStopped):
		r.notice(ctx, Notice{Kind: NoticeStopped, Step: step, Reason: err.Error(), Err: err})
	}
}

// callModel is the innermost StepFunc: it calls the step's model, streaming
// its content events when the run streams.
func (r *run) callModel(ctx context.Context, s *Step) (*StepResult, error) {
	info := StepInfo{RunID: r.id, Index: s.Index, Provider: s.Model.Provider(), Model: s.Model.ID(), MaxTokens: s.Request.MaxTokens, Temperature: s.Request.Temperature, Meta: s.Meta}
	for _, t := range s.Request.Tools {
		info.Tools = append(info.Tools, t.Name())
	}
	if r.cfg.capture {
		info.System = redactString(ctx, s.redactors, s.Request.System)
		for _, m := range s.Request.Messages {
			info.Messages = append(info.Messages, redactMessage(ctx, s.redactors, m))
		}
	}
	provider, model := s.Model.Provider(), s.Model.ID()
	ctx = withEmitter(ctx, func(ectx context.Context, e Event) {
		if f, ok := e.(FailoverEvent); ok {
			r.notice(ectx, Notice{Kind: NoticeFailover, Step: s.Index, From: f.From, To: f.To, Err: f.Err})
			provider, model = splitLabel(f.To)
		}
	})
	sctx, end := r.obs.StartStep(ctx, info)
	start := time.Now()
	var res *Response
	var err error
	if r.emit == nil {
		res, err = s.Model.Generate(sctx, s.Request)
	} else {
		res, err = r.streamModel(sctx, s, &provider, &model)
	}
	se := StepEnd{Provider: provider, Model: model, Err: err, Duration: time.Since(start)}
	if err != nil {
		end(se)
		return nil, err
	}
	out := &StepResult{Index: s.Index, Provider: provider, Model: model, Message: res.Message, FinishReason: res.FinishReason, Usage: res.Usage, Duration: se.Duration}
	if out.Message.Role == "" {
		out.Message.Role = RoleAssistant
	}
	se.Usage, se.FinishReason = res.Usage, res.FinishReason
	if r.cfg.capture {
		m := redactMessage(ctx, s.redactors, out.Message)
		se.Output = &m
	}
	end(se)
	return out, nil
}

func splitLabel(l string) (string, string) {
	for i := 0; i < len(l); i++ {
		if l[i] == '/' {
			return l[:i], l[i+1:]
		}
	}
	return "", l
}

func (r *run) streamModel(ctx context.Context, s *Step, provider, model *string) (*Response, error) {
	var res *Response
	for e, err := range s.Model.Stream(ctx, s.Request) {
		if err != nil {
			return nil, err
		}
		switch x := e.(type) {
		case Finish:
			res = x.Response
			continue
		case FailoverEvent:
			r.notice(ctx, Notice{Kind: NoticeFailover, Step: s.Index, From: x.From, To: x.To, Err: x.Err})
			*provider, *model = splitLabel(x.To)
		}
		if !r.send(e) {
			return nil, errStreamStopped
		}
	}
	if res == nil {
		return nil, errNoFinish
	}
	return res, nil
}

// runTools runs a step's tool calls in order. A call that needs approval
// with no Approver set makes the step's calls pending instead: none of them
// run.
func (r *run) runTools(ctx context.Context, step int, calls []ToolCall) ([]ToolResult, []ApprovalRequest, error) {
	if r.cfg.approver == nil {
		var pending []ApprovalRequest
		for _, c := range calls {
			if t, ok := r.toolset.Lookup(c.Name); ok && needsApproval(ctx, t, c.Args) {
				pending = append(pending, ApprovalRequest{ID: c.ID, Tool: c.Name, Args: c.Args})
			}
		}
		if len(pending) > 0 {
			for _, p := range pending {
				r.notice(ctx, Notice{Kind: NoticeApproval, Step: step, Approval: r.observedApproval(ctx, p)})
				if !r.send(ApprovalRequested{Request: p}) {
					return nil, nil, errStreamStopped
				}
			}
			return nil, pending, nil
		}
	}
	results := make([]ToolResult, 0, len(calls))
	for _, c := range calls {
		res, err := r.runTool(ctx, step, c)
		if err != nil {
			return results, nil, err
		}
		results = append(results, res)
		if !r.send(res) {
			return results, nil, errStreamStopped
		}
	}
	return results, nil, nil
}

func needsApproval(ctx context.Context, t Tool, args json.RawMessage) bool {
	a, ok := t.(ToolApproval)
	return ok && a.NeedsApproval(ctx, args)
}

func (r *run) observedApproval(ctx context.Context, p ApprovalRequest) *ApprovalRequest {
	if r.cfg.capture {
		p.Args = redactJSON(ctx, r.redactors, p.Args)
	} else {
		p.Args = nil
	}
	return &p
}

func errorOutput(msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"error": msg})
	return b
}

func (r *run) runTool(ctx context.Context, step int, c ToolCall) (ToolResult, error) {
	info := ToolInfo{RunID: r.id, Step: step, CallID: c.ID, Name: c.Name}
	if r.cfg.capture {
		info.Args = redactJSON(ctx, r.redactors, c.Args)
	}
	tctx, end := r.obs.StartTool(ctx, info)
	start := time.Now()
	out, isErr, err := r.callTool(tctx, step, c)
	te := ToolEnd{IsError: isErr, Err: err, Duration: time.Since(start)}
	if r.cfg.capture {
		te.Output = redactJSON(ctx, r.redactors, out)
	}
	end(te)
	return ToolResult{CallID: c.ID, Name: c.Name, Output: out, IsError: isErr}, err
}

// callTool returns the tool's output, whether it is an error for the model
// to read, and an error that ends the run.
func (r *run) callTool(ctx context.Context, step int, c ToolCall) (json.RawMessage, bool, error) {
	t, ok := r.toolset.Lookup(c.Name)
	if !ok && r.search != nil && c.Name == SearchToolsName {
		t, ok = r.search, true
	}
	if !ok {
		return errorOutput("unknown tool " + c.Name), true, nil
	}
	args := c.Args
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return r.repairCall(ctx, step, &ToolCallError{Tool: c.Name, Args: args, Err: errors.New("arguments are not valid JSON")})
	}
	if r.cfg.approver != nil && needsApproval(ctx, t, args) {
		req := ApprovalRequest{ID: c.ID, Tool: c.Name, Args: args}
		r.notice(ctx, Notice{Kind: NoticeApproval, Step: step, Approval: r.observedApproval(ctx, req)})
		if !r.send(ApprovalRequested{Request: req}) {
			return nil, false, errStreamStopped
		}
		d, err := r.cfg.approver.Approve(ctx, req)
		if err != nil {
			return nil, false, err
		}
		r.notice(ctx, Notice{Kind: NoticeApprovalResolved, Step: step, Approval: r.observedApproval(ctx, req), Approved: d.Approved, Reason: d.Reason})
		if !d.Approved {
			b, _ := json.Marshal(map[string]any{"rejected": true, "reason": d.Reason})
			return b, false, nil
		}
		if len(d.Args) > 0 {
			args = d.Args
		}
	}
	if a, ok := t.(ToolAuthorizer); ok {
		if err := a.Authorize(ctx); err != nil {
			return errorOutput("not authorized: " + err.Error()), true, nil
		}
	}
	out, err := t.Call(ctx, args)
	if err != nil {
		var tce *ToolCallError
		switch {
		case errors.As(err, &tce):
			return r.repairCall(ctx, step, tce)
		case ctx.Err() != nil:
			return nil, false, err
		}
		return errorOutput(err.Error()), true, nil
	}
	if len(out) == 0 {
		out = json.RawMessage("null")
	}
	if !json.Valid(out) {
		out, _ = json.Marshal(string(out))
	}
	return out, false, nil
}

// repairCall sends the first invalid tool call of a run back to the model
// and fails the run on the next one.
func (r *run) repairCall(ctx context.Context, step int, tce *ToolCallError) (json.RawMessage, bool, error) {
	if r.repairs >= 1 {
		return nil, false, tce
	}
	r.repairs++
	r.notice(ctx, Notice{Kind: NoticeRepair, Step: step, Reason: tce.Error(), Err: tce})
	return errorOutput(tce.Error() + "; call the tool again with arguments that match its schema"), true, nil
}
