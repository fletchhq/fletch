// Package mail is Fletch's outbound email contract with an in-process outbox
// for development and tests and an SMTP sender. It depends on nothing outside
// the standard library.
package mail

import (
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
	"strings"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// ErrInvalidMessage is wrapped by every validation failure.
var ErrInvalidMessage = errors.New("mail: invalid message")

// Message is one outbound email. At least one of Text and HTML is required.
type Message struct {
	From    string            `json:"from"`
	To      []string          `json:"to,omitempty"`
	CC      []string          `json:"cc,omitempty"`
	BCC     []string          `json:"bcc,omitempty"`
	Subject string            `json:"subject,omitempty"`
	Text    string            `json:"text,omitempty"`
	HTML    string            `json:"html,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Description is what a Mailer reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Mailer sends email. Implementations must not do I/O in their constructors.
type Mailer interface {
	// Send validates and delivers m.
	Send(ctx context.Context, m Message) error
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// Validate checks addresses, recipients, the body, and header injection.
func (m Message) Validate() error {
	if strings.TrimSpace(m.From) == "" {
		return fmt.Errorf("%w: missing From", ErrInvalidMessage)
	}
	if _, err := parseAddr(m.From); err != nil {
		return fmt.Errorf("%w: From: %v", ErrInvalidMessage, err)
	}
	if len(m.To)+len(m.CC)+len(m.BCC) == 0 {
		return fmt.Errorf("%w: no recipients", ErrInvalidMessage)
	}
	for _, list := range [][]string{m.To, m.CC, m.BCC} {
		for _, a := range list {
			if _, err := parseAddr(a); err != nil {
				return fmt.Errorf("%w: recipient %q: %v", ErrInvalidMessage, a, err)
			}
		}
	}
	if m.Text == "" && m.HTML == "" {
		return fmt.Errorf("%w: empty body", ErrInvalidMessage)
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return fmt.Errorf("%w: newline in Subject", ErrInvalidMessage)
	}
	for k, v := range m.Headers {
		if k == "" || strings.ContainsAny(k, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%w: bad header %q", ErrInvalidMessage, k)
		}
	}
	return nil
}

func parseAddr(s string) (*netmail.Address, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("newline in address")
	}
	return netmail.ParseAddress(s)
}

func (m Message) clone() Message {
	c := m
	c.To = append([]string(nil), m.To...)
	c.CC = append([]string(nil), m.CC...)
	c.BCC = append([]string(nil), m.BCC...)
	if m.Headers != nil {
		c.Headers = make(map[string]string, len(m.Headers))
		for k, v := range m.Headers {
			c.Headers[k] = v
		}
	}
	return c
}
