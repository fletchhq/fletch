package converse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

// DefaultPrefix is the route prefix of Mount.
const DefaultPrefix = "/converse"

// DedupeWindow is how long a platform message ID keeps a second delivery
// from running another turn.
const DedupeWindow = 24 * time.Hour

// MaxFileSize caps an incoming file a FileReceiver downloads.
const MaxFileSize = 10 << 20

// FailureText is sent when a turn cannot finish.
const FailureText = "Sorry, I could not finish that."

// ErrNotLinked is returned by Decide for a platform user with no linked app
// user while identity linking is on.
var ErrNotLinked = errors.New("converse: link your account before deciding")

// Bot answers platform messages with agents. It implements Sink.
type Bot struct {
	name       string
	agents     map[string]*agent.Agent
	order      []*agent.Agent
	pick       func(ctx context.Context, in *Incoming) *agent.Agent
	connectors map[string]Connector
	connOrder  []Connector
	q          quiver.Queue
	links      LinkStore
	linker     *Linker
	identity   func(ctx context.Context, appUser string) context.Context
	prefix     string
}

// Option configures a Bot.
type Option func(*Bot)

// Agent adds an agent. The first one answers unless Select picks another.
// Every agent needs a ThreadStore.
func Agent(a *agent.Agent) Option {
	return func(b *Bot) { b.order = append(b.order, a) }
}

// Select picks the agent for each message among those added with Agent; a
// nil result means the first.
func Select(fn func(ctx context.Context, in *Incoming) *agent.Agent) Option {
	return func(b *Bot) { b.pick = fn }
}

// Connect adds connectors.
func Connect(cs ...Connector) Option {
	return func(b *Bot) { b.connOrder = append(b.connOrder, cs...) }
}

// WithQueue sets the queue turns run on. Required; run a worker on it
// (`./app work`).
func WithQueue(q quiver.Queue) Option { return func(b *Bot) { b.q = q } }

// WithStore sets the LinkStore. Required.
func WithStore(s LinkStore) Option { return func(b *Bot) { b.links = s } }

// Link turns identity linking on: a sender whose platform user is not
// linked to an app user gets a link URL from l and is refused until they
// follow it. Connectors that authenticate senders themselves (web) need no
// link.
func Link(l *Linker) Option { return func(b *Bot) { b.linker = l } }

// WithIdentity runs each turn and decision under fn(ctx, appUser), such as
// a context carrying the app's principal for ai.ToolAuthorizer. appUser is
// the linked or authenticated user, or "<platform>:<user>" without
// linking.
func WithIdentity(fn func(ctx context.Context, appUser string) context.Context) Option {
	return func(b *Bot) { b.identity = fn }
}

// WithPrefix sets the route prefix of Mount. Default DefaultPrefix.
func WithPrefix(p string) Option { return func(b *Bot) { b.prefix = strings.TrimSuffix(p, "/") } }

// New returns a Bot and installs its TurnJob handler on the queue.
func New(name string, opts ...Option) (*Bot, error) {
	b := &Bot{name: name, agents: map[string]*agent.Agent{}, connectors: map[string]Connector{}, prefix: DefaultPrefix}
	for _, o := range opts {
		o(b)
	}
	switch {
	case name == "":
		return nil, errors.New("converse: New needs a name")
	case len(b.order) == 0:
		return nil, fmt.Errorf("converse %s: no agent", name)
	case len(b.connOrder) == 0:
		return nil, fmt.Errorf("converse %s: no connector", name)
	case b.q == nil:
		return nil, fmt.Errorf("converse %s: WithQueue is required, so webhooks are answered at once", name)
	case b.links == nil:
		return nil, fmt.Errorf("converse %s: WithStore is required, so platform threads keep their agent thread", name)
	}
	for _, a := range b.order {
		if a == nil || a.Store() == nil {
			return nil, fmt.Errorf("converse %s: every agent needs a ThreadStore", name)
		}
		if _, dup := b.agents[a.Name()]; dup {
			return nil, fmt.Errorf("converse %s: two agents are named %q", name, a.Name())
		}
		b.agents[a.Name()] = a
	}
	for _, c := range b.connOrder {
		if c == nil || c.Name() == "" {
			return nil, fmt.Errorf("converse %s: a connector has no name", name)
		}
		if _, dup := b.connectors[c.Name()]; dup {
			return nil, fmt.Errorf("converse %s: two connectors are named %q", name, c.Name())
		}
		b.connectors[c.Name()] = c
	}
	if err := register(b); err != nil {
		return nil, err
	}
	return b, nil
}

// Name returns the bot's name.
func (b *Bot) Name() string { return b.name }

// Handler returns the webhook handler of the named connector, or nil.
func (b *Bot) Handler(connector string) http.Handler {
	c, ok := b.connectors[connector]
	if !ok {
		return nil
	}
	return c.Webhook(b)
}

// Mount serves each connector's webhook under <prefix>/<connector>.
func (b *Bot) Mount(r *router.Router) {
	for _, c := range b.connOrder {
		r.Mount(b.prefix+"/"+c.Name(), c.Webhook(b))
	}
}

// TurnJob runs one turn of a Bot: the answer to In, or the resumption of
// Turn once its approvals are decided.
type TurnJob struct {
	Bot string    `json:"bot"`
	In  *Incoming `json:"in,omitempty"`
	// Turn, To, and AppUser resume a turn whose approvals are decided.
	Turn    string  `json:"turn,omitempty"`
	To      Address `json:"to"`
	AppUser string  `json:"app_user,omitempty"`
}

// Kind implements quiver.JobArgs.
func (TurnJob) Kind() string { return "ai.converse.turn" }

// Defaults gives the job agent.RunJobTimeout.
func (TurnJob) Defaults() quiver.JobDefaults { return quiver.JobDefaults{Timeout: agent.RunJobTimeout} }

// bots maps each queue to the Bots on it: TurnJob has one kind, so one
// handler per queue serves every Bot.
var bots = struct {
	sync.Mutex
	m map[any]map[string]*Bot
}{m: map[any]map[string]*Bot{}}

func register(b *Bot) error {
	if !reflect.TypeOf(b.q).Comparable() {
		quiver.Handle(b.q, func(ctx context.Context, job *quiver.Job[TurnJob]) error { return b.work(ctx, job) })
		return nil
	}
	bots.Lock()
	defer bots.Unlock()
	onQueue, ok := bots.m[b.q]
	if !ok {
		onQueue = map[string]*Bot{}
		bots.m[b.q] = onQueue
		quiver.Handle(b.q, func(ctx context.Context, job *quiver.Job[TurnJob]) error {
			bots.Lock()
			bot := onQueue[job.Args.Bot]
			bots.Unlock()
			if bot == nil {
				return quiver.Discard(fmt.Errorf("converse: no bot named %q on this queue", job.Args.Bot))
			}
			return bot.work(ctx, job)
		})
	}
	onQueue[b.name] = b
	return nil
}

func (b *Bot) work(ctx context.Context, job *quiver.Job[TurnJob]) error {
	err := b.run(ctx, job.Args)
	if err != nil && !quiver.IsSnooze(err) && (quiver.IsDiscard(err) || job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts) {
		to := job.Args.To
		if job.Args.In != nil {
			to = job.Args.In.Address()
		}
		if c, ok := b.connectors[to.Platform]; ok {
			_, _ = c.Send(context.WithoutCancel(ctx), to, Outgoing{Text: FailureText})
		}
	}
	return err
}

// Receive implements Sink: it queues a TurnJob, at most once per message
// ID within DedupeWindow.
func (b *Bot) Receive(ctx context.Context, in *Incoming) error {
	if in == nil || in.ID == "" || in.Ref.Platform == "" {
		return errors.New("converse: Incoming needs an ID and a platform")
	}
	if _, ok := b.connectors[in.Ref.Platform]; !ok {
		return fmt.Errorf("converse: no connector %q", in.Ref.Platform)
	}
	_, err := quiver.Enqueue(ctx, b.q, TurnJob{Bot: b.name, In: in, To: in.Address()},
		quiver.Unique("converse:"+b.name+":"+in.Ref.Platform+":"+in.ID, quiver.UniqueFor(DedupeWindow)))
	return err
}

// UserFrom returns the app user a turn or decision runs for.
func UserFrom(ctx context.Context) string {
	u, _ := ctx.Value(userKey{}).(string)
	return u
}

type userKey struct{}

func (b *Bot) as(ctx context.Context, user string) context.Context {
	ctx = context.WithValue(ctx, userKey{}, user)
	if b.identity != nil {
		ctx = b.identity(ctx, user)
	}
	return ctx
}

// appUser returns who a platform user acts as, or "" when linking is on
// and the user is not linked.
func (b *Bot) appUser(ctx context.Context, platform, user, authenticated string) (string, error) {
	if authenticated != "" {
		return authenticated, nil
	}
	if b.linker == nil {
		return platform + ":" + user, nil
	}
	return b.links.User(ctx, platform, user)
}

// threadOf returns the agent and agent thread linked to a platform
// thread, if any.
func (b *Bot) threadOf(ctx context.Context, to Address) (*agent.Agent, string, error) {
	id, err := b.links.Thread(ctx, to.Platform, to.Channel, to.Thread)
	if err != nil || id == "" {
		return nil, "", err
	}
	for _, a := range b.order {
		t, err := a.Store().Thread(ctx, id)
		if errors.Is(err, agent.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if owner, ok := b.agents[t.Agent]; ok {
			return owner, id, nil
		}
		return a, id, nil
	}
	return nil, "", nil
}

// Decide implements Sink.
func (b *Bot) Decide(ctx context.Context, act *Action) error {
	to := act.Ref.Address
	c, ok := b.connectors[to.Platform]
	if !ok {
		return fmt.Errorf("converse: no connector %q", to.Platform)
	}
	user, err := b.appUser(ctx, to.Platform, act.User, act.AppUser)
	if err != nil {
		return err
	}
	if user == "" {
		return ErrNotLinked
	}
	ctx = b.as(ctx, user)
	a, threadID, err := b.threadOf(ctx, to)
	if err != nil {
		return err
	}
	if a == nil {
		return ErrUnknownApproval
	}
	pending, err := a.Store().PendingApprovals(ctx, threadID)
	if err != nil {
		return err
	}
	var match []agent.Approval
	for _, ap := range pending {
		if act.Approval == "" || ap.ID == act.Approval || ShortRef(ap.ID) == act.Approval {
			match = append(match, ap)
		}
	}
	if len(match) != 1 {
		if len(match) > 1 {
			refs := make([]string, len(match))
			for i, ap := range match {
				refs[i] = ShortRef(ap.ID)
			}
			return fmt.Errorf("converse: %d approvals are pending; name one of %s", len(match), strings.Join(refs, ", "))
		}
		return ErrUnknownApproval
	}
	ap := match[0]
	var d agent.Decision
	switch act.Decision {
	case Approve:
		d = agent.Approve()
	case Reject:
		d = agent.Reject(act.Reason)
	case Edit:
		if !json.Valid(act.Args) {
			return errors.New("converse: edited arguments are not valid JSON")
		}
		d = agent.Edit(act.Args)
	default:
		return fmt.Errorf("converse: unknown decision %q", act.Decision)
	}
	if _, err := a.Resolve(ctx, ap.ID, d.By(user)); err != nil {
		return err
	}
	if e, ok := c.(Editor); ok && act.Ref.ID != "" {
		_ = e.Edit(ctx, act.Ref, Outgoing{Text: decidedText(ap, act.Decision, user)})
	}
	ready, err := agent.Ready(ctx, a.Store(), ap.Turn)
	if err != nil || !ready {
		return err
	}
	_, err = quiver.Enqueue(ctx, b.q, TurnJob{Bot: b.name, Turn: string(ap.Turn), To: to, AppUser: user},
		quiver.Unique("converse:"+b.name+":resume:"+ap.ID))
	return err
}

func decidedText(ap agent.Approval, d Decision, user string) string {
	verb := map[Decision]string{Approve: "Approved", Reject: "Rejected", Edit: "Approved with edits"}[d]
	return fmt.Sprintf("%s: %s (by %s)", verb, ap.Tool, user)
}

func (b *Bot) run(ctx context.Context, j TurnJob) error {
	if j.Turn != "" {
		c, ok := b.connectors[j.To.Platform]
		if !ok {
			return quiver.Discard(fmt.Errorf("converse: no connector %q", j.To.Platform))
		}
		ctx = b.as(ctx, j.AppUser)
		a, _, err := b.threadOf(ctx, j.To)
		if err != nil {
			return err
		}
		if a == nil {
			return quiver.Discard(fmt.Errorf("converse: turn %s has no linked thread", j.Turn))
		}
		res, err := a.ResumeJob(ctx, agent.TurnID(j.Turn))
		return b.finish(ctx, c, a, j.To, agent.TurnID(j.Turn), res, err)
	}
	in := j.In
	if in == nil {
		return quiver.Discard(errors.New("converse: TurnJob has neither In nor Turn"))
	}
	to := in.Address()
	c, ok := b.connectors[to.Platform]
	if !ok {
		return quiver.Discard(fmt.Errorf("converse: no connector %q", to.Platform))
	}
	user, err := b.appUser(ctx, to.Platform, in.User, in.AppUser)
	if err != nil {
		return err
	}
	if user == "" {
		return b.send(ctx, c, to, "Link your account to use this bot: "+b.linker.URL(to.Platform, in.User))
	}
	ctx = b.as(ctx, user)

	if act, ok := parseCommand(in.Text); ok {
		act.User, act.AppUser = in.User, in.AppUser
		act.Ref = MessageRef{Address: to}
		if err := b.Decide(ctx, act); err != nil {
			return b.send(ctx, c, to, "Could not record that: "+err.Error())
		}
		return nil
	}

	turnKey := "turn:" + to.Channel
	turn, err := b.links.Thread(ctx, to.Platform, turnKey, in.ID)
	if err != nil {
		return err
	}
	var a *agent.Agent
	if turn == "" {
		a = b.order[0]
		if b.pick != nil {
			if p := b.pick(ctx, in); p != nil {
				if a, ok = b.agents[p.Name()]; !ok || a != p {
					return quiver.Discard(fmt.Errorf("converse: Select returned agent %q, which was not added with Agent", p.Name()))
				}
			}
		}
		threadID, err := b.links.LinkThread(ctx, to.Platform, to.Channel, to.Thread, newID("cv_"))
		if err != nil {
			return err
		}
		msg, err := b.message(ctx, c, in)
		if err != nil {
			return err
		}
		if r, ok := c.(Reactor); ok {
			_ = r.React(ctx, in.Ref, ReactSeen)
		}
		if t, ok := c.(Typing); ok {
			_ = t.Typing(ctx, to)
		}
		id, err := a.Begin(ctx, threadID, msg)
		if errors.Is(err, agent.ErrPendingApprovals) {
			if err := b.send(ctx, c, to, "A tool call is waiting for a decision; approve or reject it first."); err != nil {
				return err
			}
			pending, err := a.Store().PendingApprovals(ctx, threadID)
			if err != nil {
				return err
			}
			return b.prompt(ctx, c, to, pending)
		}
		if err != nil {
			return err
		}
		if turn, err = b.links.LinkThread(ctx, to.Platform, turnKey, in.ID, string(id)); err != nil {
			return err
		}
	} else if a, _, err = b.threadOf(ctx, to); err != nil || a == nil {
		if err == nil {
			err = quiver.Discard(fmt.Errorf("converse: turn %s has no linked thread", turn))
		}
		return err
	}
	res, err := a.ResumeJob(ctx, agent.TurnID(turn))
	completed := err == nil && res.Status == agent.StatusCompleted
	err = b.finish(ctx, c, a, to, agent.TurnID(turn), res, err)
	if r, ok := c.(Reactor); ok && err == nil && completed {
		_ = r.React(ctx, in.Ref, ReactDone)
	}
	return err
}

// message is in as a user message, with its files when c can download
// them.
func (b *Bot) message(ctx context.Context, c Connector, in *Incoming) (ai.Message, error) {
	fr, ok := c.(FileReceiver)
	if !ok || len(in.Files) == 0 {
		return ai.User(in.Text), nil
	}
	var parts []ai.Part
	for _, f := range in.Files {
		if f.Size > MaxFileSize {
			continue
		}
		data, mime, err := fr.Download(ctx, f)
		if err != nil {
			return ai.Message{}, fmt.Errorf("converse: download %s: %w", f.Name, err)
		}
		if strings.HasPrefix(mime, "image/") {
			parts = append(parts, ai.Image{Data: data, MIMEType: mime})
		} else {
			parts = append(parts, ai.File{Name: f.Name, MIMEType: mime, Data: data})
		}
	}
	return ai.User(in.Text, parts...), nil
}

// finish delivers how a turn ended and maps its error to the job's
// outcome. A retried job finds the turn finished and sends the stored
// answer again.
func (b *Bot) finish(ctx context.Context, c Connector, a *agent.Agent, to Address, turn agent.TurnID, res *agent.Result, err error) error {
	switch {
	case err == nil:
	case errors.Is(err, agent.ErrNotResumable), errors.Is(err, agent.ErrPendingApprovals):
		return b.deliverStored(ctx, c, a, to, turn)
	default:
		out := agent.JobError(err)
		if out == nil {
			if res != nil && res.Status == agent.StatusStopped {
				return b.send(ctx, c, to, FailureText)
			}
			return nil
		}
		return out
	}
	switch res.Status {
	case agent.StatusCompleted, agent.StatusAwaitingApproval:
		if text := res.Response.Text(); text != "" {
			if err := b.send(ctx, c, to, text); err != nil {
				return err
			}
		}
		return b.prompt(ctx, c, to, res.Approvals)
	}
	return b.send(ctx, c, to, FailureText)
}

func (b *Bot) deliverStored(ctx context.Context, c Connector, a *agent.Agent, to Address, turn agent.TurnID) error {
	t, err := a.Store().Turn(ctx, turn)
	if err != nil {
		return err
	}
	switch t.Status {
	case agent.StatusCompleted:
		msgs, err := a.Store().Messages(ctx, t.ThreadID, agent.Page{})
		if err != nil {
			return err
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if m := msgs[i]; m.Turn == turn && m.Message.Role == ai.RoleAssistant && m.Message.Text() != "" {
				return b.send(ctx, c, to, m.Message.Text())
			}
		}
		return nil
	case agent.StatusAwaitingApproval:
		var pending []agent.Approval
		for _, ap := range t.Approvals {
			if ap.Status == agent.ApprovalPending {
				pending = append(pending, ap)
			}
		}
		return b.prompt(ctx, c, to, pending)
	}
	return b.send(ctx, c, to, FailureText)
}

func (b *Bot) prompt(ctx context.Context, c Connector, to Address, approvals []agent.Approval) error {
	for _, ap := range approvals {
		if ap.Status != agent.ApprovalPending {
			continue
		}
		p := ApprovalPrompt{Ref: ShortRef(ap.ID), Tool: ap.Tool, Args: ap.Args}
		if n, ok := c.(Approvals); ok {
			if _, err := n.SendApproval(ctx, to, p); err != nil {
				return snoozeOn(err)
			}
			continue
		}
		if err := b.send(ctx, c, to, PromptText(p)); err != nil {
			return err
		}
	}
	return nil
}

// PromptText is the text form of an approval prompt, for platforms
// without buttons.
func PromptText(p ApprovalPrompt) string {
	args := string(p.Args)
	if len(args) > 500 {
		args = args[:500] + "…"
	}
	return fmt.Sprintf("Approval needed to run %s with %s\nReply /approve %s, /reject %s <reason>, or /edit %s <json arguments>.", p.Tool, args, p.Ref, p.Ref, p.Ref)
}

func (b *Bot) send(ctx context.Context, c Connector, to Address, text string) error {
	_, err := c.Send(ctx, to, Outgoing{Text: text})
	return snoozeOn(err)
}

func snoozeOn(err error) error {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return quiver.Snooze(rl.RetryAfter)
	}
	return err
}

var commandRE = regexp.MustCompile(`(?s)^/(approve|reject|edit)(?:@\S+)?(?:\s+([0-9a-f]{12})\b)?\s*(.*)$`)

// parseCommand reads /approve [ref], /reject [ref] [reason], and /edit
// [ref] <json>.
func parseCommand(text string) (*Action, bool) {
	m := commandRE.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return nil, false
	}
	act := &Action{Decision: Decision(m[1]), Approval: m[2]}
	rest := strings.TrimSpace(m[3])
	switch act.Decision {
	case Reject:
		act.Reason = rest
	case Edit:
		act.Args = json.RawMessage(rest)
	}
	return act, true
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}
