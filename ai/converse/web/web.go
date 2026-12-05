// Package web is the Converse connector for a site's own chat: the browser
// posts messages and decisions as JSON and polls for replies. The app
// authenticates each request, so web senders need no identity link.
//
// Replies wait in an in-process outbox, so run one web process per bot or
// pin each user to one replica; use ai/live or ai/agent/web for chat that
// spans replicas.
package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"sync"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/router/webhook"
)

// Platform is the connector's name.
const Platform = "web"

// DefaultOutboxSize is how many replies a thread's outbox keeps.
const DefaultOutboxSize = 200

// Message is a reply in a thread's outbox.
type Message struct {
	Seq      int64                    `json:"seq"`
	Text     string                   `json:"text,omitempty"`
	Approval *converse.ApprovalPrompt `json:"approval,omitempty"`
}

// Connector is the web connector. It is safe for concurrent use.
type Connector struct {
	user func(r *http.Request) string
	size int

	mu     sync.Mutex
	outbox map[string]*box
}

type box struct {
	seq  int64
	msgs []Message
}

// Option configures a Connector.
type Option func(*Connector)

// OutboxSize sets how many replies each thread keeps. Default
// DefaultOutboxSize.
func OutboxSize(n int) Option { return func(c *Connector) { c.size = max(n, 1) } }

// New returns a web connector. user reads the signed-in app user from a
// request, such as the session's user; requests without one get 401.
func New(user func(r *http.Request) string, opts ...Option) *Connector {
	c := &Connector{user: user, size: DefaultOutboxSize, outbox: map[string]*box{}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Name implements converse.Connector.
func (c *Connector) Name() string { return Platform }

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type post struct {
	Thread string `json:"thread"`
	// ID is the client's message ID; a retried POST with the same ID runs
	// one turn.
	ID   string `json:"id"`
	Text string `json:"text"`

	Approval string            `json:"approval"`
	Decision converse.Decision `json:"decision"`
	Args     json.RawMessage   `json:"args"`
	Reason   string            `json:"reason"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Webhook implements converse.Connector. POST {"thread","id","text"} sends
// a message; POST {"thread","approval","decision","args","reason"} decides
// an approval; GET ?thread=&after= lists replies after seq.
func (c *Connector) Webhook(s converse.Sink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := c.user(r)
		if user == "" {
			problem(w, http.StatusUnauthorized, "sign in to chat")
			return
		}
		switch r.Method {
		case http.MethodGet:
			thread := r.URL.Query().Get("thread")
			if !idRE.MatchString(thread) {
				problem(w, http.StatusBadRequest, "thread must be 1 to 64 letters, digits, _ or -")
				return
			}
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			writeJSON(w, http.StatusOK, map[string]any{"messages": c.Messages(user, thread, after)})
		case http.MethodPost:
			c.post(w, r, s, user)
		default:
			w.Header().Set("Allow", "GET, POST")
			problem(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
}

func (c *Connector) post(w http.ResponseWriter, r *http.Request, s converse.Sink, user string) {
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		problem(w, http.StatusForbidden, "cross-site request")
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		problem(w, http.StatusUnsupportedMediaType, "send application/json")
		return
	}
	body, err := webhook.ReadBody(w, r, 256<<10)
	if err != nil {
		problem(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	var p post
	if err := json.Unmarshal(body, &p); err != nil {
		problem(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if !idRE.MatchString(p.Thread) {
		problem(w, http.StatusBadRequest, "thread must be 1 to 64 letters, digits, _ or -")
		return
	}
	to := converse.Address{Platform: Platform, Channel: user, Thread: p.Thread}
	if p.Decision != "" {
		err := s.Decide(r.Context(), &converse.Action{Approval: p.Approval, Decision: p.Decision, Args: p.Args, Reason: p.Reason, User: user, AppUser: user, Ref: converse.MessageRef{Address: to}})
		if err != nil {
			problem(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
		return
	}
	if p.Text == "" {
		problem(w, http.StatusBadRequest, "text is empty")
		return
	}
	if p.ID == "" {
		p.ID = newID()
	} else if !idRE.MatchString(p.ID) {
		problem(w, http.StatusBadRequest, "id must be 1 to 64 letters, digits, _ or -")
		return
	}
	in := &converse.Incoming{
		ID:      user + "/" + p.Thread + "/" + p.ID,
		Ref:     converse.MessageRef{Address: to, ID: p.ID},
		User:    user,
		AppUser: user,
		Text:    p.Text,
	}
	if err := s.Receive(r.Context(), in); err != nil {
		problem(w, http.StatusServiceUnavailable, "could not queue the message")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"thread": p.Thread, "id": p.ID})
}

func (c *Connector) add(to converse.Address, m Message) (converse.MessageRef, error) {
	if to.Platform != Platform || to.Channel == "" {
		return converse.MessageRef{}, errors.New("web: not a web address")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := to.Channel + "\x00" + to.Thread
	b := c.outbox[k]
	if b == nil {
		b = &box{}
		c.outbox[k] = b
	}
	b.seq++
	m.Seq = b.seq
	b.msgs = append(b.msgs, m)
	if len(b.msgs) > c.size {
		b.msgs = append([]Message(nil), b.msgs[len(b.msgs)-c.size:]...)
	}
	return converse.MessageRef{Address: to, ID: strconv.FormatInt(m.Seq, 10)}, nil
}

// Send implements converse.Connector: it adds a reply to the outbox.
func (c *Connector) Send(_ context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	return c.add(to, Message{Text: out.Text})
}

// SendApproval implements converse.Approvals: the client renders the
// prompt's buttons and posts the decision.
func (c *Connector) SendApproval(_ context.Context, to converse.Address, p converse.ApprovalPrompt) (converse.MessageRef, error) {
	return c.add(to, Message{Approval: &p})
}

// Messages returns user's replies in thread with Seq above after.
func (c *Connector) Messages(user, thread string, after int64) []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Message{}
	if b := c.outbox[user+"\x00"+thread]; b != nil {
		for _, m := range b.msgs {
			if m.Seq > after {
				out = append(out, m)
			}
		}
	}
	return out
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
