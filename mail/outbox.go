package mail

import (
	"context"
	"sync"
	"time"
)

// OutboxMailer records sent messages instead of delivering them.
type OutboxMailer struct {
	mu   sync.Mutex
	sent []Message
	at   []time.Time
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
	o.sent = append(o.sent, m.clone())
	o.at = append(o.at, time.Now())
	o.mu.Unlock()
	return nil
}

// Messages returns copies of the messages sent so far, oldest first.
func (o *OutboxMailer) Messages() []Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]Message, len(o.sent))
	for i, m := range o.sent {
		out[i] = m.clone()
	}
	return out
}

// Reset forgets all recorded messages.
func (o *OutboxMailer) Reset() {
	o.mu.Lock()
	o.sent, o.at = nil, nil
	o.mu.Unlock()
}

// Describe reports the provider for AX inspection.
func (o *OutboxMailer) Describe() Description {
	return Description{Provider: "mail.outbox"}
}
