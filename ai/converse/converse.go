// Package converse puts agents on chat platforms. A Bot receives messages
// through Connectors (web, Slack, GitHub, Telegram), acknowledges each
// webhook at once, and answers in a Quiver job:
//
//	bot, err := converse.New("support",
//		converse.Agent(supportAgent),
//		converse.Connect(web.New(...), slack.New(...)),
//		converse.WithQueue(q), converse.WithStore(ainock.Links(db)))
//	bot.Mount(r) // POST /converse/<connector>
//
// A platform thread maps to one agent thread through the LinkStore. Tool
// calls that need approval are offered as native buttons where the
// platform has them (Slack, Telegram) and as /approve, /reject, and /edit
// commands everywhere.
package converse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Address is a place on a platform to send a message to.
type Address struct {
	Platform string `json:"platform"`
	// Channel is the chat, channel, or repository.
	Channel string `json:"channel"`
	// Thread is the conversation inside Channel: a Slack thread, a GitHub
	// issue, a Telegram topic. Empty for a channel without threads.
	Thread string `json:"thread,omitempty"`
}

// MessageRef names a sent or received message, for edits and reactions.
type MessageRef struct {
	Address
	// ID is the platform's own message ID.
	ID string `json:"id"`
}

// File is an attachment of an incoming message.
type File struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	URL      string `json:"url,omitempty"`
	Size     int64  `json:"size,omitempty"`
}

// Incoming is a message a connector received.
type Incoming struct {
	// ID is unique per platform and the same for every delivery of the
	// message, so a redelivered webhook runs one turn.
	ID string `json:"id"`
	// Ref is the message itself, the target of reactions.
	Ref MessageRef `json:"ref"`
	// User is the sender's platform user ID.
	User     string `json:"user"`
	UserName string `json:"user_name,omitempty"`
	// AppUser is set by a connector that authenticates the sender itself,
	// such as web; such senders need no identity link.
	AppUser string            `json:"app_user,omitempty"`
	Text    string            `json:"text"`
	Files   []File            `json:"files,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
}

// Address is where the reply goes.
func (in *Incoming) Address() Address { return in.Ref.Address }

// ApprovalPrompt asks a person to decide on a tool call.
type ApprovalPrompt struct {
	// Ref is the short reference buttons and commands carry (ShortRef of
	// the approval ID).
	Ref  string          `json:"ref"`
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
}

// Outgoing is a message to send.
type Outgoing struct {
	Text string `json:"text"`
}

// Decision is a person's answer to an ApprovalPrompt.
type Decision string

// The decisions.
const (
	Approve Decision = "approve"
	Reject  Decision = "reject"
	Edit    Decision = "edit"
)

// Action is a decision a connector received, from a button or a form.
type Action struct {
	// Approval is the ApprovalPrompt's Ref.
	Approval string   `json:"approval"`
	Decision Decision `json:"decision"`
	// Args are the edited arguments of an Edit.
	Args   json.RawMessage `json:"args,omitempty"`
	Reason string          `json:"reason,omitempty"`
	// User is the platform user who decided.
	User    string `json:"user"`
	AppUser string `json:"app_user,omitempty"`
	// Ref is the message with the buttons, when the platform names it.
	Ref MessageRef `json:"ref"`
}

// Sink is what a connector hands verified deliveries to. Bot implements
// it.
type Sink interface {
	// Receive queues a turn for in and returns once it is queued.
	Receive(ctx context.Context, in *Incoming) error
	// Decide records a decision and, once the turn's approvals are all
	// decided, queues its resumption. The error is safe to show the user.
	Decide(ctx context.Context, a *Action) error
}

// Connector is a chat platform.
type Connector interface {
	// Name is the platform name, unique per Bot, used in routes and links.
	Name() string
	// Webhook verifies each delivery, turns it into an Incoming or an
	// Action for s, and answers the platform at once.
	Webhook(s Sink) http.Handler
	Send(ctx context.Context, to Address, out Outgoing) (MessageRef, error)
}

// Editor is a connector that can change a message it sent.
type Editor interface {
	Edit(ctx context.Context, ref MessageRef, out Outgoing) error
}

// Reaction is a platform-neutral reaction, mapped by each connector.
type Reaction string

// The reactions a Bot uses.
const (
	ReactSeen   Reaction = "seen"
	ReactDone   Reaction = "done"
	ReactFailed Reaction = "failed"
)

// Reactor is a connector that can react to a message.
type Reactor interface {
	React(ctx context.Context, ref MessageRef, r Reaction) error
}

// Typing is a connector that can show that the bot is working.
type Typing interface {
	Typing(ctx context.Context, to Address) error
}

// FileReceiver is a connector that can download an incoming file.
type FileReceiver interface {
	Download(ctx context.Context, f File) (data []byte, mimeType string, err error)
}

// Approvals is a connector with native approval buttons.
type Approvals interface {
	SendApproval(ctx context.Context, to Address, p ApprovalPrompt) (MessageRef, error)
}

// RateLimitError is returned by a connector the platform rate-limited. The
// turn's job is snoozed for RetryAfter.
type RateLimitError struct {
	Platform   string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("converse: %s rate limited; retry after %s", e.Platform, e.RetryAfter)
}

// RetryAfter reads a Retry-After header in seconds, defaulting to d.
func RetryAfter(h http.Header, d time.Duration) time.Duration {
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return d
}

// ShortRef is the reference of an approval ID that buttons and commands
// carry: 12 hex characters, short enough for Telegram's 64-byte callback
// data. A Bot only matches it against the pending approvals of the
// thread it arrives in.
func ShortRef(approvalID string) string {
	sum := sha256.Sum256([]byte(approvalID))
	return hex.EncodeToString(sum[:6])
}

// ErrUnknownApproval is returned by Decide for a reference that matches no
// pending approval of the thread.
var ErrUnknownApproval = errors.New("converse: no pending approval matches")
