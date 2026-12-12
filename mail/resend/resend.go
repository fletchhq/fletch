// Package resend is a mail.Mailer that sends through the Resend HTTP API.
// It depends only on the mail contract and the standard library.
package resend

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
	"unicode/utf8"

	"fletch.page/mail"
)

// DefaultEndpoint is Resend's send URL.
const DefaultEndpoint = "https://api.resend.com/emails"

var errNoKey = errors.New("resend: API key is not configured")

// Option configures a Mailer.
type Option func(*Mailer)

// APIKey sets the bearer token.
func APIKey(k string) Option { return func(m *Mailer) { m.apiKey = k } }

// Endpoint overrides the API URL.
func Endpoint(u string) Option { return func(m *Mailer) { m.endpoint = u } }

// HTTPClient sets the client used for requests.
func HTTPClient(c *http.Client) Option { return func(m *Mailer) { m.client = c } }

// Mailer sends mail through Resend.
type Mailer struct {
	apiKey, endpoint string
	domainsEndpoint  *string
	client           *http.Client
}

var _ mail.ReceiptMailer = (*Mailer)(nil)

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

var errRedirect = errors.New("resend: refusing to follow redirect")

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

// APIError is a non-success response from Resend.
type APIError struct {
	Status  int
	Name    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("resend: unexpected status %d", e.Status)
	}
	return fmt.Sprintf("resend: %d %s: %s", e.Status, e.Name, e.Message)
}

type payload struct {
	From        string            `json:"from"`
	To          []string          `json:"to,omitempty"`
	Cc          []string          `json:"cc,omitempty"`
	Bcc         []string          `json:"bcc,omitempty"`
	ReplyTo     string            `json:"reply_to,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	Text        string            `json:"text,omitempty"`
	HTML        string            `json:"html,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Attachments []attachment      `json:"attachments,omitempty"`
}

type attachment struct {
	Filename    string `json:"filename"`
	Content     []byte `json:"content"`
	ContentType string `json:"content_type"`
}

func buildPayload(msg mail.Message) payload {
	p := payload{
		From: msg.From, To: msg.To, Cc: msg.CC, Bcc: msg.BCC,
		Subject: msg.Subject, Text: msg.Text, HTML: msg.HTML,
	}
	for k, v := range msg.Headers {
		if strings.EqualFold(k, "Reply-To") {
			p.ReplyTo = v
			continue
		}
		if p.Headers == nil {
			p.Headers = map[string]string{}
		}
		p.Headers[k] = v
	}
	for _, a := range msg.Attachments {
		p.Attachments = append(p.Attachments, attachment{a.Filename, a.Data, a.MediaType()})
	}
	return p
}

func (m *Mailer) sendRequest(ctx context.Context, msg mail.Message) (*http.Request, error) {
	if err := msg.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.apiKey == "" {
		return nil, errNoKey
	}
	body, err := json.Marshal(buildPayload(msg))
	if err != nil {
		return nil, err
	}
	return m.request(ctx, http.MethodPost, m.endpoint, body)
}

func (m *Mailer) request(ctx context.Context, method, endpoint string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "fletch-mail-resend")
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	return req, nil
}

// Send validates and delivers msg. A Reply-To header is sent as Resend's
// reply_to field.
func (m *Mailer) Send(ctx context.Context, msg mail.Message) error {
	req, err := m.sendRequest(ctx, msg)
	if err != nil {
		return err
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return mail.NotSent(err)
		}
		return mail.HTTPError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var res struct {
		Name    string `json:"name"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &res)
	return apiFailure(resp.StatusCode, &APIError{Status: resp.StatusCode, Name: res.Name, Message: res.Message})
}

// Describe reports the configuration with the API key redacted.
func (m *Mailer) Describe() mail.Description {
	set := map[string]string{"endpoint": redactEndpoint(m.endpoint), "api_key": ""}
	if m.apiKey != "" {
		set["api_key"] = mail.Redacted
	}
	return mail.Description{Provider: "mail.resend", Settings: set}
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

func visibleASCII(s string) bool {
	for _, c := range s {
		if c < '!' || c > '~' {
			return false
		}
	}
	return true
}

// SendWithReceipt returns Resend's acceptance ID. An optional key must be
// at most 256 visible ASCII characters. Reuse it only for identical payloads
// within 24 hours. Reconcile conflicts before retrying: the original request
// may still be in flight or may have used a different payload.
func (m *Mailer) SendWithReceipt(ctx context.Context, msg mail.Message, opts mail.SendOptions) (mail.Receipt, error) {
	failed := mail.Receipt{Status: mail.DeliveryNotSent}
	key := opts.IdempotencyKey
	if len(key) > 256 || !visibleASCII(key) {
		return failed, errors.New("resend: invalid idempotency key")
	}
	for name := range msg.Headers {
		if strings.EqualFold(strings.TrimSpace(name), "Idempotency-Key") {
			return failed, fmt.Errorf("%w: use SendOptions for Idempotency-Key", mail.ErrInvalidMessage)
		}
	}
	req, err := m.sendRequest(ctx, msg)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			return failed, errors.New("resend: invalid send endpoint")
		}
		return failed, err
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
		// net/http otherwise treats keyed POST bodies as replayable.
		req.GetBody = nil
	}
	var ack struct{ ID string }
	err = m.doJSON(req, &ack)
	if err == nil {
		if strings.TrimSpace(ack.ID) == "" {
			return mail.Receipt{Status: mail.DeliveryUncertain}, mail.Uncertain(errors.New("resend: missing message ID"))
		}
		return mail.Receipt{MessageID: ack.ID, Status: mail.DeliverySent}, nil
	}
	if api, ok := err.(*APIError); ok {
		if api.Status == http.StatusConflict {
			err = mail.Uncertain(api)
		} else {
			err = apiFailure(api.Status, api)
		}
	} else {
		err = mail.HTTPError(err)
	}
	if !errors.Is(err, mail.ErrNotSent) {
		failed.Status = mail.DeliveryUncertain
	}
	return failed, err
}

// doJSON requires a bounded acknowledgement and never follows redirects,
// even when the supplied client normally allows them.
func (m *Mailer) doJSON(req *http.Request, out any) error {
	c := *m.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			return u.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		api := &APIError{Status: resp.StatusCode}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var res struct{ Name string }
		// Provider messages may echo credentials or message data. Only expose
		// known codes, including the two distinct idempotency conflicts.
		if json.Unmarshal(b, &res) == nil {
			switch res.Name {
			case "invalid_idempotent_request", "concurrent_idempotent_requests", "validation_error", "invalid_api_key", "rate_limit_exceeded", "not_found":
				api.Name = res.Name
			}
		}
		return api
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(b) > limit || !utf8.Valid(b) || json.Unmarshal(b, out) != nil {
		return errors.New("resend: invalid or oversized response")
	}
	return nil
}
