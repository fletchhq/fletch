// Package ses is a mail.Mailer that sends through the Amazon SES v2 HTTP API.
// It signs requests with AWS Signature V4 over net/http, resolves credentials
// from the AWS chain (environment, ECS task role, EC2 IMDSv2), and depends
// only on the mail contract and the standard library.
package ses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fletchhq/fletch/mail"
)

var errRedirect = errors.New("ses: refusing to follow redirect")

// Option configures a Mailer.
type Option func(*Mailer)

// Region sets the signing region and default endpoint. Default: AWS_REGION,
// then AWS_DEFAULT_REGION, then us-east-1.
func Region(r string) Option { return func(m *Mailer) { m.region = r } }

// Endpoint overrides the API base URL, for tests or VPC endpoints.
func Endpoint(u string) Option { return func(m *Mailer) { m.endpoint = strings.TrimRight(u, "/") } }

// Credentials sets a fixed access key ID and secret access key.
func Credentials(accessKey, secretKey string) Option {
	return func(m *Mailer) { m.accessKey, m.secretKey = accessKey, secretKey }
}

// SessionToken sets the session token that goes with temporary Credentials.
func SessionToken(t string) Option { return func(m *Mailer) { m.sessionToken = t } }

// WithCredentialsProvider sets where credentials come from. Without it or
// Credentials the Mailer uses DefaultCredentials.
func WithCredentialsProvider(p CredentialsProvider) Option {
	return func(m *Mailer) { m.provider = p }
}

// ConfigurationSet sends every message through an SES configuration set.
func ConfigurationSet(name string) Option { return func(m *Mailer) { m.configSet = name } }

// HTTPClient sets the client used for requests.
func HTTPClient(c *http.Client) Option { return func(m *Mailer) { m.client = c } }

// Mailer sends mail through Amazon SES.
type Mailer struct {
	region, endpoint, configSet string
	accessKey, secretKey        string
	sessionToken                string
	provider                    CredentialsProvider
	client                      *http.Client
	now                         func() time.Time
}

var _ mail.Mailer = (*Mailer)(nil)

// New returns a Mailer. It does no I/O.
func New(opts ...Option) *Mailer {
	m := &Mailer{now: time.Now}
	for _, o := range opts {
		o(m)
	}
	if m.region == "" {
		m.region = firstEnv("AWS_REGION", "AWS_DEFAULT_REGION")
	}
	if m.region == "" {
		m.region = "us-east-1"
	}
	if m.endpoint == "" {
		m.endpoint = "https://email." + m.region + ".amazonaws.com"
	}
	if m.provider == nil {
		if m.accessKey != "" || m.secretKey != "" {
			m.provider = StaticCredentials(m.accessKey, m.secretKey, m.sessionToken)
		} else {
			m.provider = CachedCredentials(DefaultCredentials())
		}
	}
	if m.client == nil {
		m.client = &http.Client{Timeout: 30 * time.Second}
	}
	return m
}

func (m *Mailer) httpClient() *http.Client {
	if m.client.CheckRedirect != nil {
		return m.client
	}
	c := *m.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	return &c
}

// APIError is a non-success response from SES.
type APIError struct {
	Status  int
	Type    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" && e.Type == "" {
		return fmt.Sprintf("ses: unexpected status %d", e.Status)
	}
	return fmt.Sprintf("ses: %d %s: %s", e.Status, e.Type, e.Message)
}

type body struct {
	Data    string `json:"Data"`
	Charset string `json:"Charset,omitempty"`
}

type request struct {
	From             string   `json:"FromEmailAddress"`
	Destination      dest     `json:"Destination"`
	ReplyTo          []string `json:"ReplyToAddresses,omitempty"`
	Content          content  `json:"Content"`
	ConfigurationSet string   `json:"ConfigurationSetName,omitempty"`
}

type dest struct {
	To  []string `json:"ToAddresses,omitempty"`
	Cc  []string `json:"CcAddresses,omitempty"`
	Bcc []string `json:"BccAddresses,omitempty"`
}

type content struct {
	Simple *simple `json:"Simple,omitempty"`
	Raw    *raw    `json:"Raw,omitempty"`
}

type simple struct {
	Subject body `json:"Subject"`
	Body    struct {
		Text *body `json:"Text,omitempty"`
		HTML *body `json:"Html,omitempty"`
	} `json:"Body"`
	Headers []header `json:"Headers,omitempty"`
}

type header struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

type raw struct {
	Data []byte `json:"Data"`
}

func (m *Mailer) buildRequest(msg mail.Message, date time.Time) (request, error) {
	r := request{
		From:             msg.From,
		Destination:      dest{To: msg.To, Cc: msg.CC, Bcc: msg.BCC},
		ConfigurationSet: m.configSet,
	}
	headers := map[string]string{}
	for k, v := range msg.Headers {
		if strings.EqualFold(k, "Reply-To") {
			r.ReplyTo = []string{v}
			continue
		}
		headers[k] = v
	}
	if len(msg.Attachments) > 0 {
		data, err := buildRaw(msg, headers, date)
		if err != nil {
			return r, err
		}
		r.Content.Raw = &raw{Data: data}
		r.ReplyTo = nil
		return r, nil
	}
	s := &simple{Subject: body{Data: msg.Subject, Charset: "UTF-8"}}
	if msg.Text != "" {
		s.Body.Text = &body{Data: msg.Text, Charset: "UTF-8"}
	}
	if msg.HTML != "" {
		s.Body.HTML = &body{Data: msg.HTML, Charset: "UTF-8"}
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s.Headers = append(s.Headers, header{k, headers[k]})
	}
	r.Content.Simple = s
	return r, nil
}

// Send validates and delivers msg. A message with attachments goes as a raw
// MIME email; any other goes as a simple SES message. A Reply-To header
// becomes SES's ReplyToAddresses.
func (m *Mailer) Send(ctx context.Context, msg mail.Message) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req, err := m.buildRequest(msg, m.now())
	if err != nil {
		return err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	cred, err := m.provider.Retrieve(ctx)
	if err != nil {
		return mail.NotSent(err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint+"/v2/email/outbound-emails", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "application/json")
	hr.Header.Set("User-Agent", "fletch-mail-ses")
	sign(hr, cred, m.region, payload, m.now())
	resp, err := m.httpClient().Do(hr)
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
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &res)
	typ, _, _ := strings.Cut(resp.Header.Get("X-Amzn-ErrorType"), ":")
	return apiFailure(resp.StatusCode, &APIError{Status: resp.StatusCode, Type: typ, Message: res.Message})
}

// Describe reports the configuration with credentials redacted.
func (m *Mailer) Describe() mail.Description {
	set := map[string]string{"region": m.region, "endpoint": redactEndpoint(m.endpoint), "access_key": "", "secret_key": ""}
	if m.accessKey != "" {
		set["access_key"] = mail.Redacted
	}
	if m.secretKey != "" {
		set["secret_key"] = mail.Redacted
	}
	if m.sessionToken != "" {
		set["session_token"] = mail.Redacted
	}
	if m.configSet != "" {
		set["configuration_set"] = m.configSet
	}
	return mail.Description{Provider: "mail.ses", Settings: set}
}

func redactEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return "[redacted]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}

// buildRaw renders msg as a multipart/mixed MIME message. Bcc recipients are
// not written: SES takes them from the destination.
func buildRaw(msg mail.Message, extra map[string]string, date time.Time) ([]byte, error) {
	var b bytes.Buffer
	h := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	h("From", msg.From)
	if len(msg.To) > 0 {
		h("To", strings.Join(msg.To, ", "))
	}
	if len(msg.CC) > 0 {
		h("Cc", strings.Join(msg.CC, ", "))
	}
	h("Subject", mime.QEncoding.Encode("utf-8", msg.Subject))
	h("Date", date.Format(time.RFC1123Z))
	h("MIME-Version", "1.0")
	if v, ok := replyTo(msg); ok {
		h("Reply-To", v)
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h(k, extra[k])
	}
	mw := multipart.NewWriter(&b)
	h("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
	b.WriteString("\r\n")

	ctype, cte, bodyBytes, err := buildBody(msg)
	if err != nil {
		return nil, err
	}
	ph := textproto.MIMEHeader{"Content-Type": {ctype}}
	if cte != "" {
		ph.Set("Content-Transfer-Encoding", cte)
	}
	pw, err := mw.CreatePart(ph)
	if err != nil {
		return nil, err
	}
	_, _ = pw.Write(bodyBytes)
	for _, a := range msg.Attachments {
		mt, params, err := mime.ParseMediaType(a.MediaType())
		if err != nil {
			return nil, fmt.Errorf("%w: attachment %q: %v", mail.ErrInvalidMessage, a.Filename, err)
		}
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(mt, params)},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(a.Data)
		for len(enc) > 76 {
			_, _ = pw.Write([]byte(enc[:76] + "\r\n"))
			enc = enc[76:]
		}
		_, _ = pw.Write([]byte(enc + "\r\n"))
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func replyTo(msg mail.Message) (string, bool) {
	for k, v := range msg.Headers {
		if strings.EqualFold(k, "Reply-To") {
			return v, true
		}
	}
	return "", false
}

func buildBody(msg mail.Message) (ctype, cte string, out []byte, err error) {
	var b bytes.Buffer
	qp := func(w io.Writer, s string) {
		q := quotedprintable.NewWriter(w)
		_, _ = q.Write([]byte(s))
		q.Close()
	}
	if msg.Text != "" && msg.HTML != "" {
		mw := multipart.NewWriter(&b)
		for _, p := range []struct{ typ, body string }{{"text/plain", msg.Text}, {"text/html", msg.HTML}} {
			pw, err := mw.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {p.typ + "; charset=utf-8"},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return "", "", nil, err
			}
			qp(pw, p.body)
		}
		mw.Close()
		return "multipart/alternative; boundary=" + mw.Boundary(), "", b.Bytes(), nil
	}
	typ, text := "text/plain", msg.Text
	if msg.HTML != "" {
		typ, text = "text/html", msg.HTML
	}
	qp(&b, text)
	return typ + "; charset=utf-8", "quoted-printable", b.Bytes(), nil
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
