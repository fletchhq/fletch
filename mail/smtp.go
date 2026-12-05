package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"sort"
	"strconv"
	"time"
)

// SMTPConfig configures the SMTP mailer.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	// ImplicitTLS dials TLS directly, as on port 465. Otherwise the client
	// upgrades with STARTTLS when the server offers it.
	ImplicitTLS bool
	// RequireTLS fails the send when the connection cannot be encrypted.
	RequireTLS bool
	// Timeout bounds dialing and the whole conversation. Default 30s.
	Timeout time.Duration
	// TLSConfig overrides the TLS settings, mainly for tests.
	TLSConfig *tls.Config
}

type smtpMailer struct{ cfg SMTPConfig }

// SMTP returns a mailer that delivers through an SMTP server over net/smtp.
// It connects on Send, not here.
func SMTP(cfg SMTPConfig) Mailer {
	if cfg.Port == 0 {
		cfg.Port = 587
		if cfg.ImplicitTLS {
			cfg.Port = 465
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &smtpMailer{cfg: cfg}
}

func (s *smtpMailer) Describe() Description {
	set := map[string]string{
		"host":         s.cfg.Host,
		"port":         strconv.Itoa(s.cfg.Port),
		"implicit_tls": strconv.FormatBool(s.cfg.ImplicitTLS),
		"require_tls":  strconv.FormatBool(s.cfg.RequireTLS),
	}
	if s.cfg.Username != "" {
		set["username"] = s.cfg.Username
	}
	if s.cfg.Password != "" {
		set["password"] = Redacted
	}
	return Description{Provider: "mail.smtp", Settings: set}
}

func (s *smtpMailer) Send(ctx context.Context, m Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.Validate(); err != nil {
		return err
	}
	if s.cfg.Host == "" {
		return fmt.Errorf("mail: smtp host not configured")
	}
	body, err := build(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return NotSent(fmt.Errorf("mail: dial %s: %w", addr, err))
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	tlsCfg := s.cfg.TLSConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{ServerName: s.cfg.Host, MinVersion: tls.VersionTLS12}
	}
	encrypted := false
	if s.cfg.ImplicitTLS {
		tc := tls.Client(conn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return NotSent(fmt.Errorf("mail: tls: %w", err))
		}
		conn, encrypted = tc, true
	}
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		conn.Close()
		return NotSent(fmt.Errorf("mail: smtp greeting: %w", err))
	}
	defer c.Close()
	if !encrypted {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return NotSent(fmt.Errorf("mail: starttls: %w", err))
			}
			encrypted = true
		}
	}
	if s.cfg.RequireTLS && !encrypted {
		return NotSent(fmt.Errorf("mail: server does not offer TLS and RequireTLS is set"))
	}
	if s.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)); err != nil {
			return NotSent(fmt.Errorf("mail: auth: %w", err))
		}
	}
	from, _ := netmail.ParseAddress(m.From)
	if err := c.Mail(from.Address); err != nil {
		return NotSent(fmt.Errorf("mail: MAIL FROM: %w", err))
	}
	for _, list := range [][]string{m.To, m.CC, m.BCC} {
		for _, r := range list {
			a, _ := netmail.ParseAddress(r)
			if err := c.Rcpt(a.Address); err != nil {
				return NotSent(fmt.Errorf("mail: RCPT TO %s: %w", a.Address, err))
			}
		}
	}
	w, err := c.Data()
	if err != nil {
		return NotSent(fmt.Errorf("mail: DATA: %w", err))
	}
	if _, err := w.Write(body); err != nil {
		return Uncertain(fmt.Errorf("mail: write body: %w", err))
	}
	if err := w.Close(); err != nil {
		err = fmt.Errorf("mail: end DATA: %w", err)
		var rejected *textproto.Error
		if errors.As(err, &rejected) {
			return NotSent(err)
		}
		return Uncertain(err)
	}
	// The server has accepted the message; a failed QUIT must not turn that
	// into an error a caller would retry.
	_ = c.Quit()
	return nil
}

func build(m Message) ([]byte, error) { return buildAt(m, time.Now()) }

func buildAt(m Message, date time.Time) ([]byte, error) {
	var b bytes.Buffer
	h := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	h("From", m.From)
	if len(m.To) > 0 {
		h("To", join(m.To))
	}
	if len(m.CC) > 0 {
		h("Cc", join(m.CC))
	}
	h("Subject", mime.QEncoding.Encode("utf-8", m.Subject))
	h("Date", date.Format(time.RFC1123Z))
	h("MIME-Version", "1.0")
	keys := make([]string, 0, len(m.Headers))
	for k := range m.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h(k, m.Headers[k])
	}

	ctype, cte, body, err := buildBody(m)
	if err != nil {
		return nil, err
	}
	if len(m.Attachments) == 0 {
		h("Content-Type", ctype)
		if cte != "" {
			h("Content-Transfer-Encoding", cte)
		}
		b.WriteString("\r\n")
		b.Write(body)
		return b.Bytes(), nil
	}
	mw := multipart.NewWriter(&b)
	h("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
	b.WriteString("\r\n")
	ph := textproto.MIMEHeader{"Content-Type": {ctype}}
	if cte != "" {
		ph.Set("Content-Transfer-Encoding", cte)
	}
	pw, err := mw.CreatePart(ph)
	if err != nil {
		return nil, err
	}
	_, _ = pw.Write(body)
	for _, a := range m.Attachments {
		mt, params, err := mime.ParseMediaType(a.MediaType())
		if err != nil {
			return nil, fmt.Errorf("%w: attachment %q: %v", ErrInvalidMessage, a.Filename, err)
		}
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(mt, params)},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return nil, err
		}
		writeBase64(pw, a.Data)
	}
	mw.Close()
	return b.Bytes(), nil
}

// buildBody renders the text and HTML of m as one MIME entity: its
// Content-Type, its Content-Transfer-Encoding ("" for none), and its body.
func buildBody(m Message) (ctype, cte string, body []byte, err error) {
	var b bytes.Buffer
	if m.Text != "" && m.HTML != "" {
		mw := multipart.NewWriter(&b)
		for _, p := range []struct{ typ, body string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
			pw, err := mw.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {p.typ + "; charset=utf-8"},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return "", "", nil, err
			}
			writeQP(pw, p.body)
		}
		mw.Close()
		return "multipart/alternative; boundary=" + mw.Boundary(), "", b.Bytes(), nil
	}
	typ, text := "text/plain", m.Text
	if m.HTML != "" {
		typ, text = "text/html", m.HTML
	}
	writeQP(&b, text)
	return typ + "; charset=utf-8", "quoted-printable", b.Bytes(), nil
}

// writeBase64 writes data as base64 in lines of 76 characters.
func writeBase64(w interface{ Write([]byte) (int, error) }, data []byte) {
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 76 {
		_, _ = w.Write([]byte(enc[:76] + "\r\n"))
		enc = enc[76:]
	}
	_, _ = w.Write([]byte(enc + "\r\n"))
}

func writeQP(w interface{ Write([]byte) (int, error) }, s string) {
	q := quotedprintable.NewWriter(w)
	_, _ = q.Write([]byte(s))
	q.Close()
}

func join(addrs []string) string {
	var b bytes.Buffer
	for i, a := range addrs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(a)
	}
	return b.String()
}
