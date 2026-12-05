// Package agent runs AI agents on top of package ai: a tool loop with
// durable threads, human approval that survives restarts, background turns
// on Quiver, run events fanned out over PubSub, and audit records.
//
// An Agent is built once with New and is safe for concurrent use. Each Run,
// Stream, or Enqueue is one turn: the user message, the model calls and
// tool runs that answer it, and, when a tool call needs approval, a pause
// until Resolve and Resume.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/pubsub"
)

// DefaultMaxSteps caps the model calls of a turn unless WithMaxSteps is set.
const DefaultMaxSteps = 10

// Agent is a model with instructions, tools, and policies. It does not
// change after New.
type Agent struct {
	name           string
	model          ai.Model
	instructions   string
	instructionsFn func(ctx context.Context, t *Thread) string
	tools          []ai.Tool
	store          ThreadStore
	log            EventLog
	middleware     []ai.Middleware
	policy         ApprovalPolicy
	recorder       audit.Recorder
	broker         pubsub.Broker
	maxSteps       int
	observers      []ai.Observer
}

// Option configures New.
type Option func(*options)

type options struct {
	instructions   string
	instructionsFn func(ctx context.Context, t *Thread) string
	tools          []ai.Tool
	subAgents      []*Agent
	store          ThreadStore
	middleware     []ai.Middleware
	budget         []ai.Limit
	guardrails     []ai.Guardrail
	policy         ApprovalPolicy
	recorder       audit.Recorder
	broker         pubsub.Broker
	maxSteps       int
	observers      []ai.Observer
}

// WithInstructions sets the system prompt.
func WithInstructions(s string) Option { return func(o *options) { o.instructions = s } }

// WithInstructionsFunc builds the system prompt for each turn from its
// thread. The thread is nil for an agent without a store. It replaces
// WithInstructions.
func WithInstructionsFunc(fn func(ctx context.Context, t *Thread) string) Option {
	return func(o *options) { o.instructionsFn = fn }
}

// WithTools offers tools to the model.
func WithTools(ts ...ai.Tool) Option { return func(o *options) { o.tools = append(o.tools, ts...) } }

// WithSubAgents offers each agent to the model as a tool named after it,
// which takes a prompt and returns the sub-agent's answer. Sub-agents run
// without a thread, so a sub-agent tool call that needs approval fails.
func WithSubAgents(as ...*Agent) Option {
	return func(o *options) { o.subAgents = append(o.subAgents, as...) }
}

// WithStore keeps threads and turns in s. When s is also an EventLog, every
// run event is logged for replay.
func WithStore(s ThreadStore) Option { return func(o *options) { o.store = s } }

// WithMiddleware wraps each model call. The first is the outermost, inside
// the budget and guardrails.
func WithMiddleware(mw ...ai.Middleware) Option {
	return func(o *options) { o.middleware = append(o.middleware, mw...) }
}

// WithBudget stops a turn before a step that would pass a limit. Step and
// token limits count the whole turn, across approvals.
func WithBudget(l ...ai.Limit) Option { return func(o *options) { o.budget = append(o.budget, l...) } }

// WithGuardrails checks each step's input, output, and tool calls.
func WithGuardrails(g ...ai.Guardrail) Option {
	return func(o *options) { o.guardrails = append(o.guardrails, g...) }
}

// WithApprovals makes tool calls that p selects wait for a decision, on top
// of tools that ask for approval themselves. New fails without WithStore,
// because a paused turn must be persisted to resume.
func WithApprovals(p ApprovalPolicy) Option { return func(o *options) { o.policy = p } }

// WithAudit records tool calls, approvals, guardrail trips, and budget
// stops to r. Without it they go to the recorder in the context, if any.
func WithAudit(r audit.Recorder) Option { return func(o *options) { o.recorder = r } }

// WithEvents publishes every run event on the PubSub topic of its turn
// (see Topic), so any replica can follow a turn another one runs.
func WithEvents(b pubsub.Broker) Option { return func(o *options) { o.broker = b } }

// WithMaxSteps caps the model calls of one turn. Default DefaultMaxSteps.
func WithMaxSteps(n int) Option { return func(o *options) { o.maxSteps = n } }

// WithObserver reports each model call and tool run to obs.
func WithObserver(obs ai.Observer) Option {
	return func(o *options) {
		if obs != nil {
			o.observers = append(o.observers, obs)
		}
	}
}

// New returns an agent named name that runs m.
func New(name string, m ai.Model, opts ...Option) (*Agent, error) {
	if name == "" {
		return nil, errors.New("agent: New needs a name")
	}
	if m == nil {
		return nil, errors.New("agent: New needs a model")
	}
	o := options{maxSteps: DefaultMaxSteps}
	for _, opt := range opts {
		opt(&o)
	}
	if o.policy != nil && o.store == nil {
		return nil, fmt.Errorf("agent %s: WithApprovals needs WithStore, so a turn that waits for approval can resume", name)
	}
	if o.maxSteps < 1 {
		return nil, fmt.Errorf("agent %s: WithMaxSteps(%d): need at least 1", name, o.maxSteps)
	}
	a := &Agent{
		name:           name,
		model:          m,
		instructions:   o.instructions,
		instructionsFn: o.instructionsFn,
		store:          o.store,
		policy:         o.policy,
		recorder:       o.recorder,
		broker:         o.broker,
		maxSteps:       o.maxSteps,
		observers:      o.observers,
	}
	if l, ok := o.store.(EventLog); ok {
		a.log = l
	}
	tools := slices.Clone(o.tools)
	for _, s := range o.subAgents {
		if s == nil {
			return nil, fmt.Errorf("agent %s: nil sub-agent", name)
		}
		tools = append(tools, subAgentTool{s})
	}
	for i, t := range tools {
		if t == nil {
			return nil, fmt.Errorf("agent %s: nil tool", name)
		}
		if _, hosted := t.(ai.HostedTool); !hosted && o.policy != nil {
			tools[i] = &policyTool{Tool: t, policy: o.policy}
		}
	}
	if _, err := ai.Tools(tools...); err != nil {
		return nil, fmt.Errorf("agent %s: %w", name, err)
	}
	a.tools = tools
	if len(o.budget) > 0 {
		a.middleware = append(a.middleware, ai.Budget(o.budget...))
	}
	if len(o.guardrails) > 0 {
		a.middleware = append(a.middleware, ai.Guard(o.guardrails...))
	}
	a.middleware = append(a.middleware, o.middleware...)
	return a, nil
}

// Name returns the agent's name.
func (a *Agent) Name() string { return a.name }

// Store returns the agent's ThreadStore, or nil.
func (a *Agent) Store() ThreadStore { return a.store }

// EventLog returns the agent's store as an EventLog, or nil when it does
// not log events.
func (a *Agent) EventLog() EventLog { return a.log }

// Result is how a turn ended.
type Result struct {
	Status Status
	// Response is the last model answer, with usage summed over the steps
	// of this run.
	Response *ai.Response
	// Approvals are the decisions the turn waits for when Status is
	// StatusAwaitingApproval.
	Approvals []Approval
	Turn      TurnID
}

// Run answers in on the thread and returns how the turn ended. threadID
// names the thread, which is created on first use; "" starts a new one. An
// agent without a store keeps no thread: each Run sees only in.
//
// A turn stopped by a budget or middleware returns StatusStopped and an
// error matching ai.ErrStopped; a failed one returns StatusFailed and its
// error. A turn waiting for approval returns StatusAwaitingApproval and a
// nil error.
func (a *Agent) Run(ctx context.Context, threadID string, in ai.Message) (*Result, error) {
	var res *Result
	err := drain(a.stream(ctx, threadID, in, &res))
	return res, err
}

// Stream is Run as an event stream. A turn that waits for approval emits
// one ApprovalRequested per call, whose Request.ID is the tool call ID
// (the approval is ApprovalID(turn, callID)), then a Finish with
// FinishReason ai.FinishApproval.
func (a *Agent) Stream(ctx context.Context, threadID string, in ai.Message) iter.Seq2[ai.Event, error] {
	return a.stream(ctx, threadID, in, nil)
}

func (a *Agent) stream(ctx context.Context, threadID string, in ai.Message, out **Result) iter.Seq2[ai.Event, error] {
	if a.store == nil {
		return a.statelessStream(ctx, in, out)
	}
	return func(yield func(ai.Event, error) bool) {
		id, err := a.Begin(ctx, threadID, in)
		if err != nil {
			yield(nil, err)
			return
		}
		for e, err := range a.resume(ctx, id, out) {
			if !yield(e, err) {
				return
			}
		}
	}
}

// Begin stores in as a new queued turn of the thread without running it,
// for Resume or a background worker to run. It fails with
// ErrPendingApprovals while the thread has a turn waiting for approval.
func (a *Agent) Begin(ctx context.Context, threadID string, in ai.Message) (TurnID, error) {
	if a.store == nil {
		return "", ErrNoStore
	}
	if threadID == "" {
		threadID = newID("th_")
	}
	if _, err := a.store.Thread(ctx, threadID); errors.Is(err, ErrNotFound) {
		if err := a.store.CreateThread(ctx, &Thread{ID: threadID, Agent: a.name}); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	pending, err := a.store.PendingApprovals(ctx, threadID)
	if err != nil {
		return "", err
	}
	if len(pending) > 0 {
		return "", fmt.Errorf("%w: resolve %s first", ErrPendingApprovals, pending[0].ID)
	}
	t := &Turn{ID: TurnID(newID("turn_")), ThreadID: threadID, Agent: a.name, Status: StatusQueued}
	if err := a.store.SaveTurn(ctx, t); err != nil {
		return "", err
	}
	if err := a.store.AppendMessages(ctx, threadID, t.ID, StoredMessage{Message: in}); err != nil {
		return "", err
	}
	return t.ID, nil
}

// Resume runs a turn from its persisted state: a queued turn from its
// input, and a turn whose approvals are all decided from its waiting step.
// A turn left running by a crashed process is taken over only by its
// RunJob (see EnqueueResume).
// Approved calls run, with edited arguments when the decision has them;
// rejected ones answer the model {"rejected":true,"reason":...}.
//
// Resume returns ErrPendingApprovals while a decision is missing,
// ErrNotResumable for a finished turn, and ErrConflict when the turn is
// running or another process resumed it first.
func (a *Agent) Resume(ctx context.Context, turn TurnID) (*Result, error) {
	var res *Result
	err := drain(a.resume(ctx, turn, &res))
	return res, err
}

// ResumeStream is Resume as an event stream.
func (a *Agent) ResumeStream(ctx context.Context, turn TurnID) iter.Seq2[ai.Event, error] {
	return a.resume(ctx, turn, nil)
}

func drain(seq iter.Seq2[ai.Event, error]) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// ApprovalPolicy decides which tool calls wait for a person, beyond the
// tools that ask for approval themselves.
type ApprovalPolicy interface {
	NeedsApproval(ctx context.Context, call ai.ToolCall) bool
}

// ApprovalPolicyFunc adapts a function to ApprovalPolicy.
type ApprovalPolicyFunc func(ctx context.Context, call ai.ToolCall) bool

// NeedsApproval calls f.
func (f ApprovalPolicyFunc) NeedsApproval(ctx context.Context, call ai.ToolCall) bool {
	return f(ctx, call)
}

// RequireApprovalFor makes every call to the named tools wait for a
// decision.
func RequireApprovalFor(names ...string) ApprovalPolicy {
	return ApprovalPolicyFunc(func(_ context.Context, c ai.ToolCall) bool { return slices.Contains(names, c.Name) })
}

// policyTool adds an ApprovalPolicy to a tool's own approval rule and keeps
// its optional capabilities.
type policyTool struct {
	ai.Tool
	policy ApprovalPolicy
}

func (t *policyTool) NeedsApproval(ctx context.Context, args json.RawMessage) bool {
	if a, ok := t.Tool.(ai.ToolApproval); ok && a.NeedsApproval(ctx, args) {
		return true
	}
	return t.policy.NeedsApproval(ctx, ai.ToolCall{Name: t.Name(), Args: args})
}

func (t *policyTool) OutputSchema() json.RawMessage {
	if o, ok := t.Tool.(ai.ToolOutputSchema); ok {
		return o.OutputSchema()
	}
	return nil
}

func (t *policyTool) ReadOnly() bool {
	a, ok := t.Tool.(ai.ToolAnnotated)
	return ok && a.ReadOnly()
}

func (t *policyTool) Destructive() bool {
	a, ok := t.Tool.(ai.ToolAnnotated)
	return ok && a.Destructive()
}

func (t *policyTool) Authorize(ctx context.Context) error {
	if a, ok := t.Tool.(ai.ToolAuthorizer); ok {
		return a.Authorize(ctx)
	}
	return nil
}

func (t *policyTool) Deferred() bool {
	d, ok := t.Tool.(ai.ToolDeferred)
	return ok && d.Deferred()
}

// subAgentTool exposes an agent as a tool of another.
type subAgentTool struct{ a *Agent }

var subAgentSchema = json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string","description":"The task for the agent, with everything it needs to know."}},"required":["prompt"],"additionalProperties":false}`)

func (t subAgentTool) Name() string { return t.a.name }

func (t subAgentTool) Description() string {
	return "Hands a task to the " + t.a.name + " agent and returns its answer."
}

func (t subAgentTool) InputSchema() json.RawMessage { return subAgentSchema }

func (t subAgentTool) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Prompt == "" {
		return nil, &ai.ToolCallError{Tool: t.a.name, Args: args, Err: errors.New("prompt is required")}
	}
	var res *Result
	if err := drain(t.a.statelessStream(ctx, ai.User(in.Prompt), &res)); err != nil {
		return nil, err
	}
	return json.Marshal(res.Response.Text())
}
