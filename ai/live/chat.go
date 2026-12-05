// Package ailive is a chat UI for agents built on Crest and Live, with no
// JavaScript of its own: the server renders every message, streams the
// answer into the page as Live diffs, and runs approvals as Live actions.
//
//	chat := live.New(ailive.New(assistant,
//		ailive.WithAuthorize(func(r *http.Request, ap *agent.Approval) error { return policy.CanApprove(r, ap) }),
//	), live.WithNonce(nonce))
//	mux.Handle("/chat", chat)
//
// The agent needs a store, and either an event log (a store that is an
// agent.EventLog) or agent.WithEvents; with WithEvents a turn that a
// worker on another node runs streams into this node's sessions. Answer
// text arrives in frames of about 30 ms, each also pushed to the page as
// an "ai:delta" event for hooks such as autoscroll.
//
// Markup uses ai-* classes and no inline styles or scripts, so it runs
// under a strict Content-Security-Policy.
package ailive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

// DefaultFrame is how long a chat gathers answer text before it renders.
const DefaultFrame = 30 * time.Millisecond

// Option configures New.
type Option func(*config)

type config struct {
	thread    func(r *http.Request) string
	threadSet bool
	access    func(r *http.Request, threadID string) error
	authorize func(r *http.Request, ap *agent.Approval) error
	actor     func(r *http.Request) string
	start     func(ctx context.Context, threadID string, in ai.Message) (agent.TurnID, error)
	resume    func(ctx context.Context, turn agent.TurnID) error
	frame     time.Duration
}

// WithThread picks the thread a page shows. The default reads the
// "thread" query parameter and starts a new thread without one. Check that
// the user may read the thread here.
func WithThread(fn func(r *http.Request) string) Option {
	return func(c *config) { c.thread, c.threadSet = fn, true }
}

// WithThreadAccess checks that the request may read a thread before the
// chat opens it, on mount and when a lost session recovers the thread the
// client names. A non-nil error refuses the thread. Without it, a custom
// WithThread is the only gate, and recovery ignores client-named threads.
func WithThreadAccess(fn func(r *http.Request, threadID string) error) Option {
	return func(c *config) { c.access = fn }
}

// WithAuthorize decides who may approve or reject a tool call; r is the
// request that attached the Live session. Without it approval cards show
// no controls and decisions are refused.
func WithAuthorize(fn func(r *http.Request, ap *agent.Approval) error) Option {
	return func(c *config) { c.authorize = fn }
}

// WithActor names who decides an approval, for the audit trail.
func WithActor(fn func(r *http.Request) string) Option {
	return func(c *config) { c.actor = fn }
}

// WithStart starts a turn for a sent message. The default runs it in this
// process; pass a function that calls Agent.Enqueue to run turns on
// workers.
func WithStart(fn func(ctx context.Context, threadID string, in ai.Message) (agent.TurnID, error)) Option {
	return func(c *config) { c.start = fn }
}

// WithResume continues a turn whose approvals are decided. The default
// runs it in this process; pass a function that calls
// Agent.EnqueueResume to run it on workers.
func WithResume(fn func(ctx context.Context, turn agent.TurnID) error) Option {
	return func(c *config) { c.resume = fn }
}

// WithFrame sets how long text is gathered before it renders. Default
// DefaultFrame.
func WithFrame(d time.Duration) Option {
	return func(c *config) {
		if d > 0 {
			c.frame = d
		}
	}
}

// New returns the Live view factory of a chat with a, for live.New.
func New(a *agent.Agent, opts ...Option) func() live.Component {
	cfg := &config{frame: DefaultFrame, thread: func(r *http.Request) string { return r.URL.Query().Get("thread") }}
	for _, o := range opts {
		o(cfg)
	}
	if cfg.start == nil {
		cfg.start = func(ctx context.Context, threadID string, in ai.Message) (agent.TurnID, error) {
			turn, err := a.Begin(ctx, threadID, in)
			if err == nil {
				go func() { _, _ = a.Resume(context.WithoutCancel(ctx), turn) }()
			}
			return turn, err
		}
	}
	if cfg.resume == nil {
		cfg.resume = func(ctx context.Context, turn agent.TurnID) error {
			go func() { _, _ = a.Resume(context.WithoutCancel(ctx), turn) }()
			return nil
		}
	}
	return func() live.Component { return &Chat{a: a, cfg: cfg} }
}

// Chat is the Live view of one thread.
type Chat struct {
	Thread    string
	Messages  []MessageView
	Pending   MessageView
	Streaming bool
	Approvals []ApprovalView
	Error     string
	Draft     live.Shared[string]

	a    *agent.Agent
	cfg  *config
	turn agent.TurnID
	seq  int64
}

// SendInput is the compose form.
type SendInput struct {
	Thread  string `form:"thread"`
	Message string `form:"message"`
}

// Authorize lets the form through: Send writes only to the session's own
// thread, which WithThread chose for the request that mounted it.
func (*SendInput) Authorize(context.Context) error { return nil }

// DecideInput is an approve or reject form.
type DecideInput struct {
	ID     string `form:"id"`
	Reason string `form:"reason"`
}

// Authorize lets the form through: the decision needs the stored
// approval, so Approve and Reject run the WithAuthorize callback on it.
func (*DecideInput) Authorize(context.Context) error { return nil }

func newThreadID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "th_" + hex.EncodeToString(b[:])
}

// Mount shows the thread the request names, resuming a turn that is still
// running from its event log.
func (c *Chat) Mount(lc *live.Ctx) error {
	if c.a.Store() == nil {
		return agent.ErrNoStore
	}
	thread := c.cfg.thread(lc.Request())
	if thread == "" {
		thread = newThreadID()
	} else if c.cfg.access != nil {
		if err := c.cfg.access(lc.Request(), thread); err != nil {
			return err
		}
	}
	return c.open(lc, thread)
}

// Recover reopens the thread the page showed when its session was lost,
// and the draft the user was typing.
func (c *Chat) Recover(lc *live.Ctx, r live.Recovery) error {
	r.Signal(&c.Draft)
	t := r.Form("thread")
	if t == "" || t == c.Thread {
		return nil
	}
	if c.cfg.access != nil {
		if c.cfg.access(lc.Request(), t) != nil {
			return nil
		}
	} else if c.cfg.threadSet {
		return nil
	}
	return c.open(lc, t)
}

func (c *Chat) open(lc *live.Ctx, thread string) error {
	c.Thread, c.turn, c.seq, c.Streaming, c.Error = thread, "", 0, false, ""
	c.Pending = MessageView{Key: "pending", Role: "assistant"}
	last, err := c.reload(lc)
	if err != nil {
		return err
	}
	if last == "" {
		return nil
	}
	t, err := c.a.Store().Turn(lc, last)
	if err != nil {
		return err
	}
	if t.Status != agent.StatusQueued && t.Status != agent.StatusRunning {
		return nil
	}
	c.turn, c.Streaming = t.ID, true
	if l := c.a.EventLog(); l != nil {
		for e, err := range l.Events(lc, t.ID, 0) {
			if err != nil {
				return err
			}
			c.applyEvent(e)
		}
	}
	return c.follow(lc)
}

// reload rebuilds the messages and pending approvals from the store and
// returns the turn of the last message.
func (c *Chat) reload(ctx context.Context) (agent.TurnID, error) {
	store := c.a.Store()
	msgs, err := store.Messages(ctx, c.Thread, agent.Page{})
	if err != nil {
		return "", err
	}
	c.Messages = c.Messages[:0]
	tools := map[string]*ToolView{}
	for _, sm := range msgs {
		v := MessageView{Key: strconv.FormatInt(sm.Seq, 10), Role: string(sm.Message.Role), Text: sm.Message.Text()}
		switch sm.Message.Role {
		case ai.RoleTool:
			for _, p := range sm.Message.Parts {
				if r, ok := p.(ai.ToolResult); ok && tools[r.CallID] != nil {
					finish(tools[r.CallID], r)
				}
			}
			continue
		case ai.RoleAssistant:
			for _, call := range sm.Message.ToolCalls() {
				v.Tools = append(v.Tools, ToolView{ID: call.ID, Name: call.Name, Args: string(call.Args), State: "running"})
			}
		case ai.RoleUser:
		default:
			continue
		}
		if v.Text == "" && len(v.Tools) == 0 {
			continue
		}
		c.Messages = append(c.Messages, v)
		last := &c.Messages[len(c.Messages)-1]
		for i := range last.Tools {
			tools[last.Tools[i].ID] = &last.Tools[i]
		}
	}
	pending, err := store.PendingApprovals(ctx, c.Thread)
	if err != nil {
		return "", err
	}
	c.Approvals = c.Approvals[:0]
	for _, ap := range pending {
		c.Approvals = append(c.Approvals, ApprovalView{ID: ap.ID, Tool: ap.Tool, Args: string(ap.Args), CanDecide: c.cfg.authorize != nil})
	}
	if len(msgs) == 0 {
		return "", nil
	}
	return msgs[len(msgs)-1].Turn, nil
}

func finish(v *ToolView, r ai.ToolResult) {
	v.Output, v.State = string(r.Output), "done"
	if r.IsError {
		v.State = "error"
	}
}

// follow streams the current turn's events after c.seq into the session.
func (c *Chat) follow(lc *live.Ctx) error {
	return live.Subscribe(lc, &feed{a: c.a, turn: c.turn, after: c.seq, frame: c.cfg.frame}, c.apply)
}

// apply renders one frame of events and pushes its text to the page.
func (c *Chat) apply(lc *live.Ctx, batch []feedEvent) error {
	var text strings.Builder
	reload := false
	for _, e := range batch {
		if e.Turn != c.turn {
			continue
		}
		if e.Err != nil {
			c.Error, c.Streaming = "The answer stopped: "+e.Err.Error(), false
			continue
		}
		if e.Event == nil {
			reload = true
			c.Streaming = false
			if e.Status == agent.StatusFailed || e.Status == agent.StatusStopped {
				c.Error = "The answer stopped: " + e.Error
			}
			continue
		}
		if e.Seq <= c.seq {
			continue
		}
		if d, ok := e.Event.(ai.TextDelta); ok {
			text.WriteString(d.Text)
		}
		if _, ok := e.Event.(ai.StepFinish); ok {
			reload = true
		}
		c.applyEvent(e.TurnEvent)
	}
	if reload {
		if _, err := c.reload(lc); err != nil {
			return err
		}
	}
	if text.Len() > 0 {
		return lc.PushEvent("ai:delta", map[string]any{"turn": string(c.turn), "seq": c.seq, "text": text.String()})
	}
	return nil
}

// applyEvent adds one event to the message being streamed.
func (c *Chat) applyEvent(e agent.TurnEvent) {
	c.seq = max(c.seq, e.Seq)
	p := &c.Pending
	switch x := e.Event.(type) {
	case ai.TextDelta:
		p.Text += x.Text
	case ai.ToolCallEnd:
		p.Tools = append(p.Tools, ToolView{ID: x.Call.ID, Name: x.Call.Name, Args: string(x.Call.Args), State: "running"})
	case ai.ToolResult:
		for i := range p.Tools {
			if p.Tools[i].ID == x.CallID {
				finish(&p.Tools[i], x)
				return
			}
		}
		v := ToolView{ID: x.CallID, Name: x.Name}
		finish(&v, x)
		p.Tools = append(p.Tools, v)
	case ai.StepFinish:
		*p = MessageView{Key: "pending", Role: "assistant"}
	}
}

// Send starts a turn with the composed message.
func (c *Chat) Send(ctx context.Context, in *SendInput) error {
	text := strings.TrimSpace(in.Message)
	if text == "" {
		return &slot.FieldError{Field: "message", Msg: "is empty"}
	}
	if c.Streaming {
		return &slot.FieldError{Field: "message", Msg: "wait for the answer to finish"}
	}
	lc, ok := ctx.(*live.Ctx)
	if !ok {
		return errors.New("ailive: Send needs a Live session")
	}
	turn, err := c.cfg.start(lc, c.Thread, ai.User(text))
	if err != nil {
		c.Error = err.Error()
		return nil
	}
	c.Draft.Set("")
	c.turn, c.seq, c.Streaming, c.Error = turn, 0, true, ""
	c.Pending = MessageView{Key: "pending", Role: "assistant"}
	if _, err := c.reload(lc); err != nil {
		return err
	}
	return c.follow(lc)
}

// ErrForbidden is a decision the chat's Authorize callback refused, or one
// on an approval of another thread.
var ErrForbidden = errors.New("ailive: not allowed to decide this approval")

// Approve lets a waiting tool call run.
func (c *Chat) Approve(ctx context.Context, in *DecideInput) error {
	return c.decide(ctx, in.ID, agent.Approve())
}

// Reject refuses a waiting tool call; the model reads the reason.
func (c *Chat) Reject(ctx context.Context, in *DecideInput) error {
	return c.decide(ctx, in.ID, agent.Reject(in.Reason))
}

func (c *Chat) decide(ctx context.Context, id string, d agent.Decision) error {
	lc, ok := ctx.(*live.Ctx)
	if !ok {
		return errors.New("ailive: decisions need a Live session")
	}
	ap, err := c.a.Store().Approval(lc, id)
	if err != nil {
		return err
	}
	if c.cfg.authorize == nil || ap.ThreadID != c.Thread {
		return ErrForbidden
	}
	if err := c.cfg.authorize(lc.Request(), ap); err != nil {
		return errors.Join(ErrForbidden, err)
	}
	if c.cfg.actor != nil {
		d = d.By(c.cfg.actor(lc.Request()))
	}
	if _, err := c.a.Resolve(lc, id, d); err != nil && !errors.Is(err, agent.ErrAlreadyResolved) {
		return err
	}
	if _, err := c.reload(lc); err != nil {
		return err
	}
	ready, err := agent.Ready(lc, c.a.Store(), ap.Turn)
	if err != nil || !ready {
		return err
	}
	if err := c.cfg.resume(lc, ap.Turn); err != nil {
		c.Error = err.Error()
		return nil
	}
	if c.turn != ap.Turn {
		c.turn, c.seq = ap.Turn, 0
		if l := c.a.EventLog(); l != nil {
			for e, err := range l.Events(lc, ap.Turn, 0) {
				if err != nil {
					return err
				}
				c.seq = e.Seq
			}
		}
	}
	c.Streaming, c.Error = true, ""
	c.Pending = MessageView{Key: "pending", Role: "assistant"}
	return c.follow(lc)
}
