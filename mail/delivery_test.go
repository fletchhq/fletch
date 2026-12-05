package mail_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/mail"
)

func TestDeliveryError(t *testing.T) {
	inner := errors.New("boom")
	ns := mail.NotSent(inner)
	un := mail.Uncertain(inner)
	if !errors.Is(ns, mail.ErrNotSent) || errors.Is(un, mail.ErrNotSent) {
		t.Fatal("ErrNotSent must match only DeliveryNotSent")
	}
	if !errors.Is(ns, inner) || !errors.Is(un, inner) || ns.Error() != "boom" {
		t.Error("the wrapped error is lost")
	}
	var de *mail.DeliveryError
	if !errors.As(fmt.Errorf("send: %w", un), &de) || de.State != mail.DeliveryUncertain {
		t.Errorf("errors.As: %+v", de)
	}
	if mail.DeliverySent.String() != "sent" || mail.DeliveryNotSent.String() != "not sent" || mail.DeliveryUncertain.String() != "uncertain" {
		t.Error("String")
	}
	if errors.Is(mail.ErrInvalidMessage, mail.ErrNotSent) {
		t.Error("validation errors are not delivery errors")
	}
}

// scriptedSMTP answers like fakeSMTP until fail names the step to break.
// Steps: "rcpt" answers 550, "data-end" answers 554 after the body,
// "drop-after-data" closes the connection after the body without replying,
// "quit" closes the connection at QUIT, "greeting" closes at once.
func scriptedSMTP(t *testing.T, fail string) mail.Mailer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if fail == "greeting" {
					return
				}
				r := bufio.NewReader(c)
				say := func(l string) { _, _ = io.WriteString(c, l+"\r\n") }
				say("220 fake")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					up := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(up, "RCPT") && fail == "rcpt":
						say("550 no such user")
					case up == "DATA":
						say("354 go")
						for {
							l, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if l == ".\r\n" {
								break
							}
						}
						switch fail {
						case "data-end":
							say("554 rejected")
						case "drop-after-data":
							return
						default:
							say("250 queued")
						}
					case up == "QUIT":
						if fail != "quit" {
							say("221 bye")
						}
						return
					case strings.HasPrefix(up, "EHLO"):
						say("250 fake")
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	return mail.SMTP(mail.SMTPConfig{Host: h, Port: port, Timeout: 2 * time.Second})
}

func TestSMTPDeliveryStates(t *testing.T) {
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	cases := []struct {
		fail string
		want mail.DeliveryState // 0: success
	}{
		{"greeting", mail.DeliveryNotSent},
		{"rcpt", mail.DeliveryNotSent},
		{"data-end", mail.DeliveryNotSent},
		{"drop-after-data", mail.DeliveryUncertain},
		{"quit", 0},
		{"", 0},
	}
	for _, c := range cases {
		t.Run(c.fail, func(t *testing.T) {
			err := scriptedSMTP(t, c.fail).Send(context.Background(), msg)
			if c.want == 0 {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			var de *mail.DeliveryError
			if !errors.As(err, &de) || de.State != c.want {
				t.Fatalf("err = %v, want state %v", err, c.want)
			}
			if got := errors.Is(err, mail.ErrNotSent); got != (c.want == mail.DeliveryNotSent) {
				t.Errorf("errors.Is(ErrNotSent) = %v", got)
			}
		})
	}
	var tp *textproto.Error
	if err := scriptedSMTP(t, "rcpt").Send(context.Background(), msg); !errors.As(err, &tp) || tp.Code != 550 {
		t.Errorf("SMTP reply code lost: %v", err)
	}
}

func TestSMTPRefusedAndInvalidAreDistinct(t *testing.T) {
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	err := mail.SMTP(mail.SMTPConfig{Host: "127.0.0.1", Port: 1}).Send(context.Background(), msg)
	if !errors.Is(err, mail.ErrNotSent) {
		t.Errorf("refused connection: %v", err)
	}
	err = scriptedSMTP(t, "").Send(context.Background(), mail.Message{})
	if !errors.Is(err, mail.ErrInvalidMessage) || errors.Is(err, mail.ErrNotSent) {
		t.Errorf("invalid message: %v", err)
	}
	s := startSMTP(t)
	h, p, _ := net.SplitHostPort(s.addr)
	port, _ := strconv.Atoi(p)
	err = mail.SMTP(mail.SMTPConfig{Host: h, Port: port, RequireTLS: true}).Send(context.Background(), msg)
	if !errors.Is(err, mail.ErrNotSent) {
		t.Errorf("RequireTLS: %v", err)
	}
}

func TestHTTPErrorClassification(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, refused := net.Dial("tcp", addr)
	if !errors.Is(mail.HTTPError(refused), mail.ErrNotSent) {
		t.Errorf("refused: %v", mail.HTTPError(refused))
	}
	if err := mail.HTTPError(io.ErrUnexpectedEOF); errors.Is(err, mail.ErrNotSent) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("broken connection: %v", err)
	}
	if mail.HTTPError(nil) != nil {
		t.Error("nil")
	}
}
