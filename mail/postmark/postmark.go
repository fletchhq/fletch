// Package postmark is a mail.Mailer that sends through the Postmark HTTP API.
// It depends only on the mail contract and the standard library.
package postmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fletchhq/fletch/mail"
)

// DefaultEndpoint is Postmark's single-message send URL.
const DefaultEndpoint = "https://api.postmarkapp.com/email"

var errNoToken = errors.New("postmark: token is not configured")

// Option configures a Mailer.
type Option func(*Mailer)

// Token sets the server token sent as X-Postmark-Server-Token.
func Token(t string) Option { return func(m *Mailer) { m.token = t } }

// Endpoint overrides the API URL.
func Endpoint(u string) Option { return func(m *Mailer) { m.endpoint = u } }

// MessageStream selects a Postmark message stream. Postmark's default
// transactional stream is used when empty.
func MessageStream(s string) Option { return func(m *Mailer) { m.stream = s } }

// HTTPClient sets the client used for requests.
func HTTPClient(c *http.Client) Option { return func(m *Mailer) { m.client = c } }

// Mailer sends mail through Postmark.
type Mailer struct {
	token, endpoint, stream string
	client                  *http.Client
}

var _ mail.Mailer = (*Mailer)(nil)

// New returns a Mailer. It does no I/O.
func New(opts ...Option) *Mailer {
	m := &Mailer{endpoint: DefaultEndpoint}
	for _, o := range opts {
		o(m)
	}
	if m.client == nil {
		m.client = &http.Client{Timeout: 30 * time.Second}
	}
	return m
}

var errRedirect = errors.New("postmark: refusing to follow redirect")

// httpClient returns the configured client, failing closed on redirects unless
// the caller set their own CheckRedirect.
func (m *Mailer) httpClient() *http.Client {
	if m.client.CheckRedirect != nil {
		return m.client
	}
	c := *m.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	return &c
}

// APIError is a non-success response from Postmark.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("postmark: unexpected status %d", e.Status)
	}
	return fmt.Sprintf("postmark: %d (code %d): %s", e.Status, e.Code, e.Message)
}

type header struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

type payload struct {
	From          string       `json:"From"`
	To            string       `json:"To,omitempty"`
	Cc            string       `json:"Cc,omitempty"`
	Bcc           string       `json:"Bcc,omitempty"`
	ReplyTo       string       `json:"ReplyTo,omitempty"`
	Subject       string       `json:"Subject,omitempty"`
	TextBody      string       `json:"TextBody,omitempty"`
	HTMLBody      string       `json:"HtmlBody,omitempty"`
	Headers       []header     `json:"Headers,omitempty"`
	Attachments   []attachment `json:"Attachments,omitempty"`
	MessageStream string       `json:"MessageStream,omitempty"`
}

type attachment struct {
	Name        string `json:"Name"`
	Content     []byte `json:"Content"`
	ContentType string `json:"ContentType"`
}

func (m *Mailer) payload(msg mail.Message) payload {
	p := payload{
		From:          msg.From,
		To:            strings.Join(msg.To, ", "),
		Cc:            strings.Join(msg.CC, ", "),
		Bcc:           strings.Join(msg.BCC, ", "),
		Subject:       msg.Subject,
		TextBody:      msg.Text,
		HTMLBody:      msg.HTML,
		MessageStream: m.stream,
	}
	for k, v := range msg.Headers {
		if strings.EqualFold(k, "Reply-To") {
			p.ReplyTo = v
			continue
		}
		p.Headers = append(p.Headers, header{k, v})
	}
	sortHeaders(p.Headers)
	for _, a := range msg.Attachments {
		p.Attachments = append(p.Attachments, attachment{a.Filename, a.Data, a.MediaType()})
	}
	return p
}

func sortHeaders(h []header) {
	for i := 1; i < len(h); i++ {
		for j := i; j > 0 && h[j].Name < h[j-1].Name; j-- {
			h[j], h[j-1] = h[j-1], h[j]
		}
	}
}

// Send validates and delivers msg. A Reply-To header is sent as Postmark's
// ReplyTo field.
func (m *Mailer) Send(ctx context.Context, msg mail.Message) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.token == "" {
		return errNoToken
	}
	body, err := json.Marshal(m.payload(msg))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Postmark-Server-Token", m.token)
	resp, err := m.httpClient().Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return mail.NotSent(err)
		}
		return mail.HTTPError(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var res struct {
		ErrorCode int    `json:"ErrorCode"`
		Message   string `json:"Message"`
	}
	_ = json.Unmarshal(b, &res)
	if resp.StatusCode/100 != 2 || res.ErrorCode != 0 {
		return apiFailure(resp.StatusCode, &APIError{Status: resp.StatusCode, Code: res.ErrorCode, Message: res.Message})
	}
	return nil
}

// Describe reports the configuration with the token redacted.
func (m *Mailer) Describe() mail.Description {
	set := map[string]string{"endpoint": redactEndpoint(m.endpoint), "token": ""}
	if m.token != "" {
		set["token"] = mail.Redacted
	}
	if m.stream != "" {
		set["message_stream"] = m.stream
	}
	return mail.Description{Provider: "mail.postmark", Settings: set}
}

func redactEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return "[redacted]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}

// apiFailure classifies an HTTP error response: a 5xx or 408 may follow
// acceptance by the provider or a gateway, so it is uncertain; other
// rejections are not sent.
func apiFailure(status int, err error) error {
	if status == http.StatusRequestTimeout || status >= 500 {
		return mail.Uncertain(err)
	}
	return mail.NotSent(err)
}
