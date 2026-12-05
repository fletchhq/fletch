// Package slack is the Converse connector for Slack apps: Events API
// messages and mentions in, chat.postMessage out, and Block Kit buttons
// for approvals. Point the app's Event Subscriptions and Interactivity
// request URLs at the mounted webhook, and subscribe to app_mention and
// message.im.
package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/internal/api"
	"github.com/fletchhq/fletch/router/webhook"
)

// Platform is the connector's name.
const Platform = "slack"

// DefaultAPIBase is Slack's Web API.
const DefaultAPIBase = "https://slack.com/api"

// Tolerance is the replay window of a request's signed timestamp.
const Tolerance = 5 * time.Minute

// Errors of Verify.
var (
	ErrMissingSignature = errors.New("slack: missing signature")
	ErrBadSignature     = errors.New("slack: signature mismatch")
	ErrStale            = errors.New("slack: timestamp outside tolerance")
)

// Config configures the connector.
type Config struct {
	// SigningSecret verifies requests. Required.
	SigningSecret string
	// BotToken (xoxb-...) calls the Web API. Required.
	BotToken string
	// BotUserID is the bot's user ID, stripped from mentions and never
	// answered.
	BotUserID string
	// APIBase overrides DefaultAPIBase, for tests.
	APIBase string
	// FilesHost is the only host files are downloaded from. Default
	// files.slack.com.
	FilesHost  string
	HTTPClient *http.Client
	// Now overrides the clock, for tests.
	Now func() time.Time
}

// Connector is the Slack connector.
type Connector struct{ cfg Config }

// New returns a Slack connector.
func New(cfg Config) *Connector {
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	if cfg.FilesHost == "" {
		cfg.FilesHost = "files.slack.com"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Connector{cfg: cfg}
}

// Name implements converse.Connector.
func (c *Connector) Name() string { return Platform }

// Sign returns the X-Slack-Signature of body sent at ts, for tests.
func Sign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("v0:" + ts + ":"))
	m.Write(body)
	return "v0=" + hex.EncodeToString(m.Sum(nil))
}

// Verify checks X-Slack-Signature over the raw body and that
// X-Slack-Request-Timestamp is within Tolerance, in constant time.
func (c *Connector) Verify(r *http.Request, body []byte) error {
	ts, sig := r.Header.Get("X-Slack-Request-Timestamp"), r.Header.Get("X-Slack-Signature")
	if c.cfg.SigningSecret == "" || ts == "" || sig == "" {
		return ErrMissingSignature
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrStale
	}
	if d := c.cfg.Now().Sub(time.Unix(sec, 0)); d > Tolerance || d < -Tolerance {
		return ErrStale
	}
	if !hmac.Equal([]byte(sig), []byte(Sign(c.cfg.SigningSecret, ts, body))) {
		return ErrBadSignature
	}
	return nil
}

type file struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MIMEType string `json:"mimetype"`
	Size     int64  `json:"size"`
	URL      string `json:"url_private_download"`
}

type event struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	Files       []file `json:"files"`
}

type envelope struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Event     event  `json:"event"`
}

type interaction struct {
	Type    string              `json:"type"`
	User    struct{ ID string } `json:"user"`
	Channel struct{ ID string } `json:"channel"`
	Message struct {
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
	} `json:"message"`
	ResponseURL string `json:"response_url"`
	Actions     []struct {
		ActionID string `json:"action_id"`
		Value    string `json:"value"`
	} `json:"actions"`
	State struct {
		Values map[string]map[string]struct {
			Value *string `json:"value"`
		} `json:"values"`
	} `json:"state"`
}

// The action IDs of the approval blocks.
const (
	actionApprove = "converse_approve"
	actionReject  = "converse_reject"
	actionArgs    = "converse_args"
)

// Webhook implements converse.Connector. It answers url_verification,
// queues app mentions and direct messages, and decides approvals from
// block_actions.
func (c *Connector) Webhook(s converse.Sink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := webhook.ReadBody(w, r, webhook.DefaultMaxBody)
		if err != nil {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err := c.Verify(r, body); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			form, err := url.ParseQuery(string(body))
			if err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			c.interact(w, r, s, form.Get("payload"))
			return
		}
		var env envelope
		if err := json.Unmarshal(body, &env); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		switch env.Type {
		case "url_verification":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(env.Challenge))
			return
		case "event_callback":
			if in := c.incoming(env.Event); in != nil {
				if err := s.Receive(r.Context(), in); err != nil {
					http.Error(w, "could not queue the event", http.StatusServiceUnavailable)
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	})
}

var mentionRE = regexp.MustCompile(`<@([A-Z0-9]+)(\|[^>]*)?>`)

func (c *Connector) incoming(e event) *converse.Incoming {
	if e.BotID != "" || (e.Subtype != "" && e.Subtype != "file_share") || e.User == "" || e.User == c.cfg.BotUserID {
		return nil
	}
	if e.Type != "app_mention" && (e.Type != "message" || e.ChannelType != "im") {
		return nil
	}
	text := mentionRE.ReplaceAllStringFunc(e.Text, func(m string) string {
		if id := mentionRE.FindStringSubmatch(m)[1]; e.Type == "app_mention" && (c.cfg.BotUserID == "" || id == c.cfg.BotUserID) {
			return ""
		}
		return m
	})
	thread := e.ThreadTS
	if thread == "" {
		thread = e.TS
	}
	in := &converse.Incoming{
		ID:   e.Channel + ":" + e.TS,
		Ref:  converse.MessageRef{Address: converse.Address{Platform: Platform, Channel: e.Channel, Thread: thread}, ID: e.TS},
		User: e.User,
		Text: strings.TrimSpace(text),
	}
	for _, f := range e.Files {
		in.Files = append(in.Files, converse.File{ID: f.ID, Name: f.Name, MIMEType: f.MIMEType, Size: f.Size, URL: f.URL})
	}
	return in
}

func (c *Connector) interact(w http.ResponseWriter, r *http.Request, s converse.Sink, payload string) {
	var p interaction
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	if p.Type != "block_actions" || len(p.Actions) == 0 {
		return
	}
	act := p.Actions[0]
	ref, original, _ := strings.Cut(act.Value, "\n")
	a := &converse.Action{
		Approval: ref,
		User:     p.User.ID,
		Ref:      converse.MessageRef{Address: converse.Address{Platform: Platform, Channel: p.Channel.ID, Thread: p.Message.ThreadTS}, ID: p.Message.TS},
	}
	if a.Ref.Thread == "" {
		a.Ref.Thread = p.Message.TS
	}
	switch act.ActionID {
	case actionApprove:
		a.Decision = converse.Approve
		if edited := argsInput(p); edited != "" && compact(edited) != compact(original) {
			a.Decision, a.Args = converse.Edit, json.RawMessage(edited)
		}
	case actionReject:
		a.Decision, a.Reason = converse.Reject, "rejected in Slack"
	default:
		return
	}
	if err := s.Decide(r.Context(), a); err != nil && p.ResponseURL != "" {
		c.ephemeral(r.Context(), p.ResponseURL, err.Error())
	}
}

func argsInput(p interaction) string {
	for _, block := range p.State.Values {
		if v, ok := block[actionArgs]; ok && v.Value != nil {
			return strings.TrimSpace(*v.Value)
		}
	}
	return ""
}

func compact(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ephemeral answers a button press with a note only its presser sees.
// Only Slack's own response URLs are called.
func (c *Connector) ephemeral(ctx context.Context, responseURL, text string) {
	u, err := url.Parse(responseURL)
	if err != nil || u.Scheme != "https" || u.Host != "hooks.slack.com" {
		return
	}
	_ = api.Call(ctx, c.cfg.HTTPClient, Platform, http.MethodPost, responseURL, nil, map[string]any{"response_type": "ephemeral", "replace_original": false, "text": text}, nil)
}

func (c *Connector) call(ctx context.Context, method string, body map[string]any) (string, error) {
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		TS    string `json:"ts"`
	}
	hdr := http.Header{"Authorization": {"Bearer " + c.cfg.BotToken}}
	if err := api.Call(ctx, c.cfg.HTTPClient, Platform, http.MethodPost, c.cfg.APIBase+"/"+method, hdr, body, &out); err != nil {
		return "", err
	}
	if !out.OK {
		if out.Error == "ratelimited" {
			return "", &converse.RateLimitError{Platform: Platform, RetryAfter: api.DefaultRetryAfter}
		}
		return "", fmt.Errorf("slack: %s: %s", method, out.Error)
	}
	return out.TS, nil
}

func message(to converse.Address, text string) map[string]any {
	m := map[string]any{"channel": to.Channel, "text": text}
	if to.Thread != "" {
		m["thread_ts"] = to.Thread
	}
	return m
}

// Send implements converse.Connector with chat.postMessage, in the thread.
func (c *Connector) Send(ctx context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	ts, err := c.call(ctx, "chat.postMessage", message(to, out.Text))
	return converse.MessageRef{Address: to, ID: ts}, err
}

// Edit implements converse.Editor with chat.update, which also removes
// approval buttons.
func (c *Connector) Edit(ctx context.Context, ref converse.MessageRef, out converse.Outgoing) error {
	_, err := c.call(ctx, "chat.update", map[string]any{"channel": ref.Channel, "ts": ref.ID, "text": out.Text, "blocks": []any{}})
	return err
}

var emoji = map[converse.Reaction]string{converse.ReactSeen: "eyes", converse.ReactDone: "white_check_mark", converse.ReactFailed: "x"}

// React implements converse.Reactor with reactions.add.
func (c *Connector) React(ctx context.Context, ref converse.MessageRef, r converse.Reaction) error {
	name, ok := emoji[r]
	if !ok {
		return nil
	}
	_, err := c.call(ctx, "reactions.add", map[string]any{"channel": ref.Channel, "timestamp": ref.ID, "name": name})
	if err != nil && strings.HasSuffix(err.Error(), "already_reacted") {
		return nil
	}
	return err
}

// SendApproval implements converse.Approvals: a Block Kit message with
// the arguments in an editable input and Approve and Reject buttons.
// Approve with changed arguments is an Edit.
func (c *Connector) SendApproval(ctx context.Context, to converse.Address, p converse.ApprovalPrompt) (converse.MessageRef, error) {
	args := string(p.Args)
	value := p.Ref
	if len(args) < 1900 {
		value += "\n" + args
	}
	text := fmt.Sprintf("Approval needed to run %s", p.Tool)
	m := message(to, text)
	m["blocks"] = []any{
		map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("*Approval needed* to run `%s`", p.Tool)}},
		map[string]any{"type": "input", "block_id": "converse_args_block", "optional": true,
			"label":   map[string]any{"type": "plain_text", "text": "Arguments (edit to change them)"},
			"element": map[string]any{"type": "plain_text_input", "action_id": actionArgs, "multiline": true, "initial_value": args}},
		map[string]any{"type": "actions", "elements": []any{
			map[string]any{"type": "button", "action_id": actionApprove, "style": "primary", "value": value, "text": map[string]any{"type": "plain_text", "text": "Approve"}},
			map[string]any{"type": "button", "action_id": actionReject, "style": "danger", "value": p.Ref, "text": map[string]any{"type": "plain_text", "text": "Reject"}},
		}},
	}
	ts, err := c.call(ctx, "chat.postMessage", m)
	return converse.MessageRef{Address: to, ID: ts}, err
}

// Download implements converse.FileReceiver for files on FilesHost, with
// the bot token.
func (c *Connector) Download(ctx context.Context, f converse.File) ([]byte, string, error) {
	u, err := url.Parse(f.URL)
	if err != nil || u.Scheme != "https" || u.Host != c.cfg.FilesHost {
		return nil, "", fmt.Errorf("slack: refusing to download %q", f.URL)
	}
	b, mime, err := api.Get(ctx, c.cfg.HTTPClient, Platform, f.URL, http.Header{"Authorization": {"Bearer " + c.cfg.BotToken}}, converse.MaxFileSize)
	if f.MIMEType != "" {
		mime = f.MIMEType
	}
	return b, mime, err
}
