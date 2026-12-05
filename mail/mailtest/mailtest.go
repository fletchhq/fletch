// Package mailtest is the conformance suite every mail.Mailer must pass.
package mailtest

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/mail"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private`)

func valid() mail.Message {
	return mail.Message{
		From:    "Fletch <noreply@example.com>",
		To:      []string{"user@example.com"},
		Subject: "Hello",
		Text:    "Hi there",
		HTML:    "<p>Hi there</p>",
		Headers: map[string]string{"X-Fletch-Test": "1"},
	}
}

// Run exercises a mailer from newMailer. Mailers that deliver over a network
// must be wired to a local test server by newMailer.
func Run(t *testing.T, newMailer func(*testing.T) mail.Mailer) {
	t.Helper()

	ctx := context.Background()

	t.Run("Send", func(t *testing.T) {
		if err := newMailer(t).Send(ctx, valid()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("TextOnlyAndHTMLOnly", func(t *testing.T) {
		m := newMailer(t)
		a := valid()
		a.HTML = ""
		b := valid()
		b.Text = ""
		for _, msg := range []mail.Message{a, b} {
			if err := m.Send(ctx, msg); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("CCAndBCCOnly", func(t *testing.T) {
		msg := valid()
		msg.To = nil
		msg.BCC = []string{"hidden@example.com"}
		if err := newMailer(t).Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Validation", func(t *testing.T) {
		m := newMailer(t)
		cases := map[string]func(*mail.Message){
			"missing from":       func(x *mail.Message) { x.From = "" },
			"bad from":           func(x *mail.Message) { x.From = "not an address" },
			"missing recipients": func(x *mail.Message) { x.To = nil },
			"bad recipient":      func(x *mail.Message) { x.To = []string{"nope"} },
			"empty body":         func(x *mail.Message) { x.Text, x.HTML = "", "" },
			"subject injection":  func(x *mail.Message) { x.Subject = "hi\r\nBcc: evil@example.com" },
			"header injection":   func(x *mail.Message) { x.Headers = map[string]string{"X-A": "b\r\nBcc: evil@example.com"} },
			"bad header name":    func(x *mail.Message) { x.Headers = map[string]string{"X:A": "b"} },
			"address injection":  func(x *mail.Message) { x.To = []string{"a@example.com\r\nRCPT TO:<evil@example.com>"} },
		}
		for name, mutate := range cases {
			msg := valid()
			mutate(&msg)
			if err := m.Send(ctx, msg); !errors.Is(err, mail.ErrInvalidMessage) {
				t.Errorf("%s: err = %v, want ErrInvalidMessage", name, err)
			}
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		c, cancel := context.WithCancel(ctx)
		cancel()
		if err := newMailer(t).Send(c, valid()); err == nil {
			t.Fatal("Send on canceled context succeeded")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		m := newMailer(t)
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 3 {
					if err := m.Send(ctx, valid()); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		d := newMailer(t).Describe()
		if d.Provider == "" {
			t.Fatal("empty provider")
		}
		for k, v := range d.Settings {
			if sensitive.MatchString(k) && v != mail.Redacted && v != "" {
				t.Errorf("setting %q leaks value %q", k, v)
			}
			if sensitive.MatchString(v) && v != mail.Redacted {
				t.Errorf("setting %q value %q looks like a secret", k, v)
			}
		}
	})
}
