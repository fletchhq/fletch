package mail

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// OutboxMailer records sent messages instead of delivering them.
type OutboxMailer struct {
	mu      sync.Mutex
	seq     uint64
	sent    []outboxRecord
	changed chan struct{}
	hooks   map[uint64]func(context.Context, OutboxEntry)
	hookSeq uint64
}

type outboxRecord struct {
	id uint64
	at time.Time
	m  Message
}

// OutboxEntry is one recorded message with its outbox ID and send time.
type OutboxEntry struct {
	// ID is stable for the life of the outbox: "1" for the first message
	// sent, and so on. Delete and Reset do not reuse IDs.
	ID     string    `json:"id"`
	SentAt time.Time `json:"sent_at"`
	Message
}

// Outbox returns an in-process mailer for development and tests.
func Outbox() *OutboxMailer { return &OutboxMailer{} }

// Send validates m and records a copy of it.
func (o *OutboxMailer) Send(ctx context.Context, m Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.Validate(); err != nil {
		return err
	}
	o.mu.Lock()
	o.seq++
	rec := outboxRecord{id: o.seq, at: time.Now(), m: m.clone()}
	o.sent = append(o.sent, rec)
	o.notifyLocked()
	hooks := make([]func(context.Context, OutboxEntry), 0, len(o.hooks))
	for _, f := range o.hooks {
		hooks = append(hooks, f)
	}
	o.mu.Unlock()
	for _, f := range hooks {
		f(ctx, rec.entry())
	}
	return nil
}

// OnSend calls f after each message is recorded, with the Send context, so
// a dev tool can tie the message to the request that sent it. f runs on the
// sender's goroutine and must not block. remove stops the calls.
func (o *OutboxMailer) OnSend(f func(ctx context.Context, e OutboxEntry)) (remove func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.hooks == nil {
		o.hooks = map[uint64]func(context.Context, OutboxEntry){}
	}
	o.hookSeq++
	id := o.hookSeq
	o.hooks[id] = f
	return func() {
		o.mu.Lock()
		delete(o.hooks, id)
		o.mu.Unlock()
	}
}

// Messages returns copies of the messages sent so far, oldest first.
func (o *OutboxMailer) Messages() []Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]Message, len(o.sent))
	for i, r := range o.sent {
		out[i] = r.m.clone()
	}
	return out
}

// Entries returns copies of the recorded messages with their IDs and send
// times, oldest first.
func (o *OutboxMailer) Entries() []OutboxEntry {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]OutboxEntry, len(o.sent))
	for i, r := range o.sent {
		out[i] = r.entry()
	}
	return out
}

// Entry returns the recorded message with the given ID.
func (o *OutboxMailer) Entry(id string) (OutboxEntry, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if i := o.indexLocked(id); i >= 0 {
		return o.sent[i].entry(), true
	}
	return OutboxEntry{}, false
}

// Delete forgets the message with the given ID and reports whether it was
// recorded.
func (o *OutboxMailer) Delete(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	i := o.indexLocked(id)
	if i < 0 {
		return false
	}
	o.sent = append(o.sent[:i:i], o.sent[i+1:]...)
	o.notifyLocked()
	return true
}

// Reset forgets all recorded messages.
func (o *OutboxMailer) Reset() {
	o.mu.Lock()
	o.sent = nil
	o.notifyLocked()
	o.mu.Unlock()
}

// Changed returns a channel that is closed the next time a message is
// sent, deleted, or reset. Call it again after each change to keep
// watching.
func (o *OutboxMailer) Changed() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.changed == nil {
		o.changed = make(chan struct{})
	}
	return o.changed
}

func (o *OutboxMailer) notifyLocked() {
	if o.changed != nil {
		close(o.changed)
		o.changed = nil
	}
}

func (o *OutboxMailer) indexLocked(id string) int {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return -1
	}
	for i, r := range o.sent {
		if r.id == n {
			return i
		}
	}
	return -1
}

func (r outboxRecord) entry() OutboxEntry {
	return OutboxEntry{ID: strconv.FormatUint(r.id, 10), SentAt: r.at, Message: r.m.clone()}
}

// Raw renders the entry as the RFC 5322 message an SMTP mailer would send,
// dated at SentAt. Bcc recipients are left out, as on the wire.
func (e OutboxEntry) Raw() ([]byte, error) { return buildAt(e.Message, e.SentAt) }

// Describe reports the provider for AX inspection.
func (o *OutboxMailer) Describe() Description {
	return Description{Provider: "mail.outbox"}
}
