package mail_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/mail/mailtest"
)

func TestOutbox(t *testing.T) {
	mailtest.Run(t, func(*testing.T) mail.Mailer { return mail.Outbox() })
}

func TestOutboxRecordsCopies(t *testing.T) {
	o := mail.Outbox()
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	if err := o.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	msg.To[0] = "changed@example.com"
	got := o.Messages()
	if len(got) != 1 || got[0].To[0] != "b@example.com" {
		t.Fatalf("messages = %+v", got)
	}
	got[0].To[0] = "mutated@example.com"
	if o.Messages()[0].To[0] != "b@example.com" {
		t.Fatal("Messages exposes internal state")
	}
	o.Reset()
	if len(o.Messages()) != 0 {
		t.Fatal("Reset did not clear")
	}
	if o.Describe().Provider != "mail.outbox" {
		t.Fatal("provider")
	}
}

type fakeSMTP struct {
	addr string
	mu   sync.Mutex
	data []string
	rcpt []string
	auth []string
}

func startSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTP{addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(l string) { _, _ = io.WriteString(c, l+"\r\n") }
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		up := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(up, "EHLO"):
			say("250-fake")
			say("250 AUTH PLAIN")
		case strings.HasPrefix(up, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.Fields(line)[2])
			s.mu.Lock()
			s.auth = append(s.auth, strings.ReplaceAll(string(raw), "\x00", "|"))
			s.mu.Unlock()
			say("235 ok")
		case strings.HasPrefix(up, "MAIL FROM"):
			say("250 ok")
		case strings.HasPrefix(up, "RCPT TO"):
			s.mu.Lock()
			s.rcpt = append(s.rcpt, line[len("RCPT TO:"):])
			s.mu.Unlock()
			say("250 ok")
		case up == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.data = append(s.data, b.String())
			s.mu.Unlock()
			say("250 queued")
		case up == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func smtpFor(t *testing.T, s *fakeSMTP, user, pass string) mail.Mailer {
	t.Helper()

	host, port, _ := net.SplitHostPort(s.addr)
	p, _ := strconv.Atoi(port)
	return mail.SMTP(mail.SMTPConfig{Host: host, Port: p, Username: user, Password: pass})
}

func TestSMTP(t *testing.T) {
	s := startSMTP(t)
	mailtest.Run(t, func(t *testing.T) mail.Mailer {
		t.Helper()
		return smtpFor(t, s, "u", "super-secret-pw")
	})
}

func TestSMTPWireFormat(t *testing.T) {
	s := startSMTP(t)
	m := smtpFor(t, s, "user", "hunter2")
	msg := mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, CC: []string{"c@example.com"},
		BCC: []string{"d@example.com"}, Subject: "Héllo", Text: "plain", HTML: "<b>html</b>",
		Headers: map[string]string{"X-Trace": "abc"},
	}
	if err := m.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.rcpt) != 3 {
		t.Fatalf("rcpt = %v", s.rcpt)
	}
	if len(s.auth) != 1 || s.auth[0] != "|user|hunter2" {
		t.Fatalf("auth = %v", s.auth)
	}
	body := s.data[0]
	for _, want := range []string{"From: a@example.com", "To: b@example.com", "Cc: c@example.com", "X-Trace: abc", "multipart/alternative", "text/plain", "text/html"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "d@example.com") {
		t.Error("BCC leaked into headers")
	}
}

func TestSMTPDescribeRedactsPassword(t *testing.T) {
	d := mail.SMTP(mail.SMTPConfig{Host: "smtp.example.com", Username: "u", Password: "topsecret"}).Describe()
	if d.Provider != "mail.smtp" || d.Settings["password"] != mail.Redacted || d.Settings["port"] != "587" {
		t.Fatalf("describe = %+v", d)
	}
	for _, v := range d.Settings {
		if strings.Contains(v, "topsecret") {
			t.Fatal("password leaked")
		}
	}
}

func TestSMTPFailures(t *testing.T) {
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	if err := mail.SMTP(mail.SMTPConfig{Host: "127.0.0.1", Port: 1}).Send(context.Background(), msg); err == nil {
		t.Fatal("expected dial error")
	}
	s := startSMTP(t)
	h, p, _ := net.SplitHostPort(s.addr)
	port, _ := strconv.Atoi(p)
	req := mail.SMTP(mail.SMTPConfig{Host: h, Port: port, RequireTLS: true})
	if err := req.Send(context.Background(), msg); err == nil {
		t.Fatal("RequireTLS accepted a plaintext server")
	}
}

func TestSMTPAttachments(t *testing.T) {
	s := startSMTP(t)
	m := smtpFor(t, s, "user", "hunter2")
	err := m.Send(context.Background(), mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, Subject: "Report", Text: "see attached",
		Attachments: []mail.Attachment{
			{Filename: "r.pdf", ContentType: "application/pdf", Data: []byte("%PDF-1.4 body")},
			{Filename: "blob.bin", Data: []byte{0xff, 0x00}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	body := s.data[len(s.data)-1]
	s.mu.Unlock()
	for _, want := range []string{
		"multipart/mixed", `filename=r.pdf`, "application/pdf", "Content-Transfer-Encoding: base64",
		"JVBERi0xLjQgYm9keQ==", `filename=blob.bin`, "application/octet-stream", "/wA=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
}

func TestSMTPRejectsBadAttachmentsBeforeConnecting(t *testing.T) {
	s := startSMTP(t)
	m := smtpFor(t, s, "user", "hunter2")
	for _, a := range []mail.Attachment{
		{Filename: "", Data: []byte("x")},
		{Filename: "a\r\nBcc: x@example.com", Data: []byte("x")},
		{Filename: "a.txt", ContentType: "bad type", Data: []byte("x")},
	} {
		err := m.Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t", Attachments: []mail.Attachment{a}})
		if !errors.Is(err, mail.ErrInvalidMessage) {
			t.Errorf("%+v: err = %v", a, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) != 0 {
		t.Fatalf("%d messages reached the server", len(s.data))
	}
}
