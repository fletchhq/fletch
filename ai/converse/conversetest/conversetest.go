// Package conversetest is a fake Connector and helpers that deliver
// messages and decisions to a converse.Bot and run its turns inline.
//
//	fake := conversetest.Fake()
//	q := quiver.Memory()
//	bot, _ := converse.New("bot", converse.Agent(a), converse.Connect(fake), converse.WithQueue(q), converse.WithStore(converse.MemoryLinks()))
//	conversetest.Deliver(t, bot, q, conversetest.Incoming("hello"))
//	conversetest.AssertSent(t, fake, "Hi")
package conversetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/quiver"
)

// Platform is the platform name of Fake and Incoming.
const Platform = "fake"

// Sent is one message a Fake sent.
type Sent struct {
	To   converse.Address
	Text string
	Ref  converse.MessageRef
}

// Connector is a fake converse.Connector that records what it sends. It
// edits, reacts, shows typing, and has approval buttons.
type Connector struct {
	name string

	mu        sync.Mutex
	sent      []Sent
	prompts   []converse.ApprovalPrompt
	edits     []Sent
	reactions []string
	typing    int
	next      int
	sendErr   []error
}

// Fake returns a fake connector named Platform.
func Fake() *Connector { return &Connector{name: Platform} }

// TextOnly hides every optional capability of c, so the Bot falls back to
// text approval prompts.
func TextOnly(c *Connector) converse.Connector { return textOnly{c} }

type textOnly struct{ c *Connector }

func (t textOnly) Name() string                         { return t.c.Name() }
func (t textOnly) Webhook(s converse.Sink) http.Handler { return t.c.Webhook(s) }
func (t textOnly) Send(ctx context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	return t.c.Send(ctx, to, out)
}

// Name implements converse.Connector.
func (c *Connector) Name() string { return c.name }

// Webhook implements converse.Connector. The fake receives through
// Deliver, so its webhook answers 404.
func (c *Connector) Webhook(converse.Sink) http.Handler { return http.NotFoundHandler() }

// FailSends makes the next sends fail with errs, in order.
func (c *Connector) FailSends(errs ...error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendErr = append(c.sendErr, errs...)
}

func (c *Connector) ref(to converse.Address) converse.MessageRef {
	c.next++
	return converse.MessageRef{Address: to, ID: "sent_" + strconv.Itoa(c.next)}
}

// Send implements converse.Connector.
func (c *Connector) Send(_ context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sendErr) > 0 {
		err := c.sendErr[0]
		c.sendErr = c.sendErr[1:]
		return converse.MessageRef{}, err
	}
	ref := c.ref(to)
	c.sent = append(c.sent, Sent{To: to, Text: out.Text, Ref: ref})
	return ref, nil
}

// SendApproval implements converse.Approvals.
func (c *Connector) SendApproval(_ context.Context, to converse.Address, p converse.ApprovalPrompt) (converse.MessageRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompts = append(c.prompts, p)
	return c.ref(to), nil
}

// Edit implements converse.Editor.
func (c *Connector) Edit(_ context.Context, ref converse.MessageRef, out converse.Outgoing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.edits = append(c.edits, Sent{To: ref.Address, Text: out.Text, Ref: ref})
	return nil
}

// React implements converse.Reactor.
func (c *Connector) React(_ context.Context, ref converse.MessageRef, r converse.Reaction) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reactions = append(c.reactions, ref.ID+":"+string(r))
	return nil
}

// Typing implements converse.Typing.
func (c *Connector) Typing(context.Context, converse.Address) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.typing++
	return nil
}

// Sent returns the messages sent so far.
func (c *Connector) Sent() []Sent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Sent(nil), c.sent...)
}

// Prompts returns the approval prompts sent as buttons so far.
func (c *Connector) Prompts() []converse.ApprovalPrompt {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]converse.ApprovalPrompt(nil), c.prompts...)
}

// Edits returns the edits made so far.
func (c *Connector) Edits() []Sent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Sent(nil), c.edits...)
}

// Reactions returns "<message id>:<reaction>" for each reaction so far.
func (c *Connector) Reactions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.reactions...)
}

// TypingCount returns how often typing was shown.
func (c *Connector) TypingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.typing
}

// Option changes an Incoming.
type Option func(*converse.Incoming)

// From sets the sender's platform user.
func From(user string) Option { return func(in *converse.Incoming) { in.User = user } }

// AsAppUser marks the sender as authenticated app user u, as web does.
func AsAppUser(u string) Option { return func(in *converse.Incoming) { in.AppUser = u } }

// In sets the channel and thread.
func In(channel, thread string) Option {
	return func(in *converse.Incoming) { in.Ref.Channel, in.Ref.Thread = channel, thread }
}

// WithID sets the platform message ID, to test redeliveries.
func WithID(id string) Option { return func(in *converse.Incoming) { in.ID, in.Ref.ID = id, id } }

// Incoming returns a message from user U1 in channel C1, thread T1 of
// Platform, with a fresh ID.
func Incoming(text string, opts ...Option) *converse.Incoming {
	var b [6]byte
	_, _ = rand.Read(b[:])
	id := "msg_" + hex.EncodeToString(b[:])
	in := &converse.Incoming{
		ID:   id,
		Ref:  converse.MessageRef{Address: converse.Address{Platform: Platform, Channel: "C1", Thread: "T1"}, ID: id},
		User: "U1",
		Text: text,
	}
	for _, o := range opts {
		o(in)
	}
	return in
}

// Drain runs q's due jobs until none is left.
func Drain(t testing.TB, q quiver.Queue) {
	t.Helper()
	for range 100 {
		n, err := q.RunDue(context.Background())
		if err != nil {
			t.Fatalf("conversetest: RunDue: %v", err)
		}
		if n == 0 {
			return
		}
	}
	t.Fatal("conversetest: jobs kept coming after 100 rounds")
}

// Deliver hands in to s, as a webhook would, then runs the queued turn.
func Deliver(t testing.TB, s converse.Sink, q quiver.Queue, in *converse.Incoming) {
	t.Helper()
	if err := s.Receive(context.Background(), in); err != nil {
		t.Fatalf("conversetest: Receive: %v", err)
	}
	Drain(t, q)
}

// Press hands a button press to s, then runs any resumed turn. It returns
// the error Decide returned.
func Press(t testing.TB, s converse.Sink, q quiver.Queue, act *converse.Action) error {
	t.Helper()
	if act.Ref.Platform == "" {
		act.Ref.Address = converse.Address{Platform: Platform, Channel: "C1", Thread: "T1"}
	}
	if act.User == "" {
		act.User = "U1"
	}
	err := s.Decide(context.Background(), act)
	Drain(t, q)
	return err
}

// AssertSent fails t unless some sent message contains each of subs.
func AssertSent(t testing.TB, c *Connector, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		found := false
		for _, s := range c.Sent() {
			if strings.Contains(s.Text, sub) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("conversetest: nothing sent contains %q; sent %+v", sub, c.Sent())
		}
	}
}
