// Package telegram is the Converse connector for Telegram bots: webhook
// updates in, Bot API calls out, and inline keyboard buttons for
// approvals. Register the webhook with setWebhook and a secret_token, and
// pass the same token here.
package telegram

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/internal/api"
	"github.com/fletchhq/fletch/router/webhook"
)

// Platform is the connector's name.
const Platform = "telegram"

// DefaultAPIBase is the Bot API.
const DefaultAPIBase = "https://api.telegram.org"

// Config configures the connector.
type Config struct {
	// Token is the bot token from BotFather. Required.
	Token string
	// SecretToken is the setWebhook secret_token, checked against
	// X-Telegram-Bot-Api-Secret-Token. Required.
	SecretToken string
	// BotUsername, without @, lets groups address the bot: there it
	// answers only messages that mention it or reply to it. Without it the
	// bot answers private chats only.
	BotUsername string
	// APIBase overrides DefaultAPIBase, for tests or a local Bot API
	// server.
	APIBase    string
	HTTPClient *http.Client
}

// Connector is the Telegram connector.
type Connector struct {
	cfg     Config
	mention *regexp.Regexp
}

// New returns a Telegram connector.
func New(cfg Config) *Connector {
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	cfg.APIBase = strings.TrimSuffix(cfg.APIBase, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	c := &Connector{cfg: cfg}
	if cfg.BotUsername != "" {
		c.mention = regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(cfg.BotUsername) + `\b`)
	}
	return c
}

// Name implements converse.Connector.
func (c *Connector) Name() string { return Platform }

type tgUser struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type message struct {
	MessageID int64   `json:"message_id"`
	ThreadID  int64   `json:"message_thread_id"`
	From      *tgUser `json:"from"`
	Chat      chat    `json:"chat"`
	Text      string  `json:"text"`
	Caption   string  `json:"caption"`
	ReplyTo   *struct {
		From *tgUser `json:"from"`
	} `json:"reply_to_message"`
	Photo []struct {
		FileID   string `json:"file_id"`
		FileSize int64  `json:"file_size"`
	} `json:"photo"`
	Document *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MIMEType string `json:"mime_type"`
		FileSize int64  `json:"file_size"`
	} `json:"document"`
}

type update struct {
	Message  *message `json:"message"`
	Callback *struct {
		ID      string   `json:"id"`
		From    tgUser   `json:"from"`
		Data    string   `json:"data"`
		Message *message `json:"message"`
	} `json:"callback_query"`
}

// Callback data of the approval buttons: cv:a:<ref> and cv:r:<ref>.
const (
	approveData = "cv:a:"
	rejectData  = "cv:r:"
)

// Webhook implements converse.Connector. It checks the secret token in
// constant time, queues messages, and decides approvals from inline
// keyboard callbacks.
func (c *Connector) Webhook(s converse.Sink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if c.cfg.SecretToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(c.cfg.SecretToken)) != 1 {
			http.Error(w, "bad secret token", http.StatusUnauthorized)
			return
		}
		body, err := webhook.ReadBody(w, r, webhook.DefaultMaxBody)
		if err != nil {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		var u update
		if err := json.Unmarshal(body, &u); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		switch {
		case u.Message != nil:
			if in := c.incoming(u.Message); in != nil {
				if err := s.Receive(r.Context(), in); err != nil {
					http.Error(w, "could not queue the update", http.StatusServiceUnavailable)
					return
				}
			}
		case u.Callback != nil:
			c.callback(r.Context(), s, u.Callback.ID, u.Callback.From, u.Callback.Data, u.Callback.Message)
		}
		w.WriteHeader(http.StatusOK)
	})
}

func address(m *message) converse.Address {
	a := converse.Address{Platform: Platform, Channel: strconv.FormatInt(m.Chat.ID, 10)}
	if m.ThreadID != 0 {
		a.Thread = strconv.FormatInt(m.ThreadID, 10)
	}
	return a
}

func (c *Connector) incoming(m *message) *converse.Incoming {
	if m.From == nil || m.From.IsBot {
		return nil
	}
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	if m.Chat.Type != "private" {
		if c.mention == nil {
			return nil
		}
		repliedToBot := m.ReplyTo != nil && m.ReplyTo.From != nil && strings.EqualFold(m.ReplyTo.From.Username, c.cfg.BotUsername)
		if !c.mention.MatchString(text) && !repliedToBot {
			return nil
		}
		text = c.mention.ReplaceAllString(text, "")
	}
	to := address(m)
	in := &converse.Incoming{
		ID:       to.Channel + ":" + strconv.FormatInt(m.MessageID, 10),
		Ref:      converse.MessageRef{Address: to, ID: strconv.FormatInt(m.MessageID, 10)},
		User:     strconv.FormatInt(m.From.ID, 10),
		UserName: m.From.Username,
		Text:     strings.TrimSpace(text),
	}
	if n := len(m.Photo); n > 0 {
		p := m.Photo[n-1]
		in.Files = append(in.Files, converse.File{ID: p.FileID, Name: "photo.jpg", MIMEType: "image/jpeg", Size: p.FileSize})
	}
	if d := m.Document; d != nil {
		in.Files = append(in.Files, converse.File{ID: d.FileID, Name: d.FileName, MIMEType: d.MIMEType, Size: d.FileSize})
	}
	return in
}

func (c *Connector) callback(ctx context.Context, s converse.Sink, id string, from tgUser, data string, m *message) {
	note := "Recorded."
	act := &converse.Action{User: strconv.FormatInt(from.ID, 10)}
	switch {
	case m == nil:
		note = "This button has expired."
	case strings.HasPrefix(data, approveData):
		act.Decision, act.Approval = converse.Approve, strings.TrimPrefix(data, approveData)
	case strings.HasPrefix(data, rejectData):
		act.Decision, act.Approval, act.Reason = converse.Reject, strings.TrimPrefix(data, rejectData), "rejected in Telegram"
	default:
		note = "Unknown button."
	}
	if act.Decision != "" {
		act.Ref = converse.MessageRef{Address: address(m), ID: strconv.FormatInt(m.MessageID, 10)}
		if err := s.Decide(ctx, act); err != nil {
			note = err.Error()
		}
	}
	_ = c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": note}, nil)
}

func (c *Connector) call(ctx context.Context, method string, body map[string]any, out any) error {
	var res struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := api.Call(ctx, c.cfg.HTTPClient, Platform, http.MethodPost, c.cfg.APIBase+"/bot"+c.cfg.Token+"/"+method, nil, body, &res); err != nil {
		return redact(method, err)
	}
	if !res.OK {
		return fmt.Errorf("telegram: %s: %s", method, res.Description)
	}
	if out != nil {
		return json.Unmarshal(res.Result, out)
	}
	return nil
}

// redact keeps the token, which is part of every Bot API URL, out of
// errors.
func redact(method string, err error) error {
	var rl *converse.RateLimitError
	var se *api.StatusError
	var ue *url.Error
	switch {
	case errors.As(err, &rl):
		return err
	case errors.As(err, &se):
		return fmt.Errorf("telegram: %s: status %d", method, se.Status)
	case errors.As(err, &ue):
		return fmt.Errorf("telegram: %s: %w", method, ue.Err)
	}
	return fmt.Errorf("telegram: %s failed", method)
}

func target(to converse.Address) (map[string]any, error) {
	chatID, err := strconv.ParseInt(to.Channel, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("telegram: %q is not a chat ID", to.Channel)
	}
	m := map[string]any{"chat_id": chatID}
	if to.Thread != "" {
		t, err := strconv.ParseInt(to.Thread, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("telegram: %q is not a topic ID", to.Thread)
		}
		m["message_thread_id"] = t
	}
	return m, nil
}

func (c *Connector) send(ctx context.Context, to converse.Address, body map[string]any) (converse.MessageRef, error) {
	m, err := target(to)
	if err != nil {
		return converse.MessageRef{}, err
	}
	for k, v := range body {
		m[k] = v
	}
	var res struct {
		MessageID int64 `json:"message_id"`
	}
	if err := c.call(ctx, "sendMessage", m, &res); err != nil {
		return converse.MessageRef{}, err
	}
	return converse.MessageRef{Address: to, ID: strconv.FormatInt(res.MessageID, 10)}, nil
}

// Send implements converse.Connector with sendMessage.
func (c *Connector) Send(ctx context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	return c.send(ctx, to, map[string]any{"text": out.Text})
}

// SendApproval implements converse.Approvals: Approve and Reject inline
// keyboard buttons. Edits use the /edit command.
func (c *Connector) SendApproval(ctx context.Context, to converse.Address, p converse.ApprovalPrompt) (converse.MessageRef, error) {
	text := fmt.Sprintf("Approval needed to run %s with %s\nTo change the arguments, reply /edit %s <json arguments>.", p.Tool, p.Args, p.Ref)
	return c.send(ctx, to, map[string]any{
		"text": text,
		"reply_markup": map[string]any{"inline_keyboard": [][]map[string]string{{
			{"text": "Approve", "callback_data": approveData + p.Ref},
			{"text": "Reject", "callback_data": rejectData + p.Ref},
		}}},
	})
}

// Edit implements converse.Editor with editMessageText, which also drops
// the buttons.
func (c *Connector) Edit(ctx context.Context, ref converse.MessageRef, out converse.Outgoing) error {
	m, err := target(converse.Address{Channel: ref.Channel})
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(ref.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram: %q is not a message ID", ref.ID)
	}
	m["message_id"], m["text"] = id, out.Text
	return c.call(ctx, "editMessageText", m, nil)
}

var emoji = map[converse.Reaction]string{converse.ReactSeen: "👀", converse.ReactDone: "👍", converse.ReactFailed: "👎"}

// React implements converse.Reactor with setMessageReaction.
func (c *Connector) React(ctx context.Context, ref converse.MessageRef, r converse.Reaction) error {
	e, ok := emoji[r]
	if !ok {
		return nil
	}
	m, err := target(converse.Address{Channel: ref.Channel})
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(ref.ID, 10, 64)
	if err != nil {
		return nil
	}
	m["message_id"], m["reaction"] = id, []map[string]string{{"type": "emoji", "emoji": e}}
	return c.call(ctx, "setMessageReaction", m, nil)
}

// Typing implements converse.Typing with sendChatAction.
func (c *Connector) Typing(ctx context.Context, to converse.Address) error {
	m, err := target(to)
	if err != nil {
		return err
	}
	m["action"] = "typing"
	return c.call(ctx, "sendChatAction", m, nil)
}

// Download implements converse.FileReceiver with getFile.
func (c *Connector) Download(ctx context.Context, f converse.File) ([]byte, string, error) {
	var file struct {
		FilePath string `json:"file_path"`
	}
	if err := c.call(ctx, "getFile", map[string]any{"file_id": f.ID}, &file); err != nil {
		return nil, "", err
	}
	if file.FilePath == "" || strings.Contains(file.FilePath, "..") {
		return nil, "", fmt.Errorf("telegram: bad file path %q", file.FilePath)
	}
	u := c.cfg.APIBase + "/file/bot" + c.cfg.Token + "/" + (&url.URL{Path: file.FilePath}).EscapedPath()
	b, mime, err := api.Get(ctx, c.cfg.HTTPClient, Platform, u, nil, converse.MaxFileSize)
	if err != nil {
		return nil, "", redact("download", err)
	}
	if f.MIMEType != "" {
		mime = f.MIMEType
	}
	return b, mime, nil
}
