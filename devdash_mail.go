package fletch

import (
	"bytes"
	"html"
	"io"
	"net/http"
	netmail "net/mail"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/mail"
)

// dashMail is one sent message in the mail panel, newest first. Its
// Attachments shadow the message's so the JSON lists them without their
// data; the raw source carries the bytes.
type dashMail struct {
	mail.OutboxEntry
	Attachments []dashAttachment `json:"attachments"`
}

// dashAttachment describes one attachment.
type dashAttachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int    `json:"size"`
}

// dashMailDetail is one message with its rendered source and headers.
type dashMailDetail struct {
	dashMail
	Raw string              `json:"raw"`
	All map[string][]string `json:"all_headers"`
}

func newDashMail(e mail.OutboxEntry) dashMail {
	atts := make([]dashAttachment, len(e.Attachments))
	for i, a := range e.Attachments {
		atts[i] = dashAttachment{Filename: a.Filename, ContentType: a.MediaType(), Size: len(a.Data)}
	}
	return dashMail{OutboxEntry: e, Attachments: atts}
}

// mailMatches reports whether q is in the subject or a recipient, case
// folded.
func mailMatches(e mail.OutboxEntry, q string) bool {
	if q == "" {
		return true
	}
	q = strings.ToLower(q)
	if strings.Contains(strings.ToLower(e.Subject), q) || strings.Contains(strings.ToLower(e.From), q) {
		return true
	}
	return slices.ContainsFunc(slices.Concat(e.To, e.CC, e.BCC), func(a string) bool {
		return strings.Contains(strings.ToLower(a), q)
	})
}

func (d *dashboard) mail(r *http.Request) (any, error) {
	out := map[string]any{"provider": d.app.mailer.Describe().Provider, "inbox": false, "messages": []dashMail{}, "total": 0}
	outbox, ok := d.app.mailer.(*mail.OutboxMailer)
	if !ok {
		return out, nil
	}
	sent := outbox.Entries()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	msgs := make([]dashMail, 0, len(sent))
	for i := len(sent) - 1; i >= 0; i-- {
		if mailMatches(sent[i], q) {
			msgs = append(msgs, newDashMail(sent[i]))
		}
	}
	out["inbox"], out["messages"], out["total"] = true, msgs, len(sent)
	return out, nil
}

// outboxEntry finds the message of the request's {id}, writing a 404 when
// the mailer has no dev outbox or no such message.
func (d *dashboard) outboxEntry(w http.ResponseWriter, r *http.Request) (*mail.OutboxMailer, mail.OutboxEntry, bool) {
	outbox, ok := d.app.mailer.(*mail.OutboxMailer)
	if !ok {
		dashError(w, http.StatusNotFound, "the mailer "+d.app.mailer.Describe().Provider+" has no dev inbox")
		return nil, mail.OutboxEntry{}, false
	}
	e, ok := outbox.Entry(r.PathValue("id"))
	if !ok {
		dashError(w, http.StatusNotFound, "no message "+r.PathValue("id"))
	}
	return outbox, e, ok
}

func (d *dashboard) mailDetail(w http.ResponseWriter, r *http.Request) {
	_, e, ok := d.outboxEntry(w, r)
	if !ok {
		return
	}
	raw, err := e.Raw()
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	detail := dashMailDetail{dashMail: newDashMail(e), Raw: string(raw), All: map[string][]string{}}
	if msg, err := netmail.ReadMessage(bytes.NewReader(raw)); err == nil {
		detail.All = msg.Header
	}
	if len(e.BCC) > 0 {
		detail.All["Bcc"] = []string{strings.Join(e.BCC, ", ")}
	}
	writeDashJSON(w, http.StatusOK, detail)
}

// mailPreviewCSP sandboxes a mail preview even when it is opened on its
// own: no scripts, forms, or plugins; remote images and styles load as in
// a mail client.
const mailPreviewCSP = "sandbox; default-src 'none'; img-src data: http: https:; style-src 'unsafe-inline' http: https:; font-src data: http: https:; frame-ancestors 'self'; base-uri 'none'; form-action 'none'"

// mailHTML serves a message's HTML body for a sandboxed preview frame.
func (d *dashboard) mailHTML(w http.ResponseWriter, r *http.Request) {
	_, e, ok := d.outboxEntry(w, r)
	if !ok {
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", mailPreviewCSP)
	h.Set("Content-Type", "text/html; charset=utf-8")
	if e.HTML == "" {
		_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><pre style=\"white-space:pre-wrap;font:14px/1.5 system-ui\">")
		_, _ = io.WriteString(w, html.EscapeString(e.Text))
		return
	}
	_, _ = io.WriteString(w, e.HTML)
}

func (d *dashboard) mailDelete(w http.ResponseWriter, r *http.Request) {
	outbox, e, ok := d.outboxEntry(w, r)
	if !ok {
		return
	}
	outbox.Delete(e.ID)
	writeDashJSON(w, http.StatusOK, map[string]any{"ok": true, "id": e.ID})
}

func (d *dashboard) mailClear(w http.ResponseWriter, _ *http.Request) {
	outbox, ok := d.app.mailer.(*mail.OutboxMailer)
	if !ok {
		dashError(w, http.StatusNotFound, "the mailer "+d.app.mailer.Describe().Provider+" has no dev inbox")
		return
	}
	outbox.Reset()
	writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
