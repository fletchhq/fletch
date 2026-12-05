package mail_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
	"time"

	fmail "github.com/fletchhq/fletch/mail"
)

func TestOutboxEntries(t *testing.T) {
	ctx := context.Background()
	o := fmail.Outbox()
	changed := o.Changed()
	for _, subj := range []string{"one", "two", "three"} {
		if err := o.Send(ctx, fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, BCC: []string{"secret@example.com"}, Subject: subj, Text: "hi " + subj, HTML: "<p>hi</p>"}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-changed:
	default:
		t.Fatal("Changed was not closed by Send")
	}
	entries := o.Entries()
	if len(entries) != 3 || entries[0].ID != "1" || entries[2].ID != "3" || entries[1].SentAt.IsZero() {
		t.Fatalf("entries = %+v", entries)
	}
	changed = o.Changed()
	if !o.Delete("2") || o.Delete("2") || o.Delete("x") {
		t.Error("Delete did not report what it removed")
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("Changed was not closed by Delete")
	}
	if _, ok := o.Entry("2"); ok {
		t.Error("deleted entry still found")
	}
	e, ok := o.Entry("3")
	if !ok || e.Subject != "three" {
		t.Fatalf("Entry(3) = %+v, %v; IDs must not shift after a delete", e, ok)
	}
	raw, err := e.Raw()
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Subject") != "three" || msg.Header.Get("Bcc") != "" || strings.Contains(string(raw), "secret@example.com") {
		t.Errorf("raw headers = %v", msg.Header)
	}
	if d, _ := msg.Header.Date(); !d.Equal(e.SentAt.Truncate(time.Second)) {
		t.Errorf("Date = %v, want the send time %v", d, e.SentAt)
	}
	o.Reset()
	_ = o.Send(ctx, fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, Text: "x"})
	if got := o.Entries(); len(got) != 1 || got[0].ID != "4" {
		t.Errorf("after Reset = %+v, want ID 4: IDs are never reused", got)
	}
}

func TestOutboxAttachments(t *testing.T) {
	ctx := context.Background()
	o := fmail.Outbox()
	pdf := bytes.Repeat([]byte("%PDF-1.7 \x00\xff"), 20)
	att := []fmail.Attachment{
		{Filename: "invoice.pdf", ContentType: "application/pdf", Data: pdf},
		{Filename: "naïve notes.txt", Data: []byte("plain")},
	}
	if err := o.Send(ctx, fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, Subject: "Invoice", Text: "see attached", HTML: "<p>see attached</p>", Attachments: att}); err != nil {
		t.Fatal(err)
	}
	att[0].Data[0] = 'X'
	e, _ := o.Entry("1")
	if len(e.Attachments) != 2 || !bytes.Equal(e.Attachments[0].Data, bytes.Repeat([]byte("%PDF-1.7 \x00\xff"), 20)) || e.Attachments[1].MediaType() != "application/octet-stream" {
		t.Fatalf("recorded attachments = %+v; the outbox must keep its own copy", e.Attachments)
	}
	raw, err := e.Raw()
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if mt != "multipart/mixed" {
		t.Fatalf("Content-Type = %q", msg.Header.Get("Content-Type"))
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	body, err := mr.NextPart()
	if err != nil || !strings.HasPrefix(body.Header.Get("Content-Type"), "multipart/alternative; boundary=") {
		t.Fatalf("first part = %v, %v", body, err)
	}
	for i, want := range []struct{ ctype, name string }{{"application/pdf", "invoice.pdf"}, {"application/octet-stream", "naïve notes.txt"}} {
		p, err := mr.NextPart()
		if err != nil {
			t.Fatalf("attachment %d: %v", i, err)
		}
		data, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
		if p.Header.Get("Content-Type") != want.ctype || p.FileName() != want.name || !bytes.Equal(data, e.Attachments[i].Data) {
			t.Errorf("attachment %d = %v %q %d bytes", i, p.Header, p.FileName(), len(data))
		}
	}
	if _, err := mr.NextPart(); err != io.EOF {
		t.Errorf("extra part: %v", err)
	}
}

func TestAttachmentValidation(t *testing.T) {
	base := fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, Text: "x"}
	for name, a := range map[string]fmail.Attachment{
		"empty filename":   {Data: []byte("x")},
		"newline filename": {Filename: "a\r\nBcc: x@example.com", Data: []byte("x")},
		"bad content type": {Filename: "a.txt", ContentType: "text/", Data: []byte("x")},
		"injected type":    {Filename: "a.txt", ContentType: "text/plain\r\nX-Evil: 1", Data: []byte("x")},
	} {
		m := base
		m.Attachments = []fmail.Attachment{a}
		if err := m.Validate(); !errors.Is(err, fmail.ErrInvalidMessage) {
			t.Errorf("%s: Validate = %v", name, err)
		}
	}
}

type sendKey struct{}

func TestOutboxOnSend(t *testing.T) {
	o := fmail.Outbox()
	var got []string
	remove := o.OnSend(func(ctx context.Context, e fmail.OutboxEntry) {
		got = append(got, ctx.Value(sendKey{}).(string)+":"+e.ID+":"+e.Subject)
	})
	ctx := context.WithValue(context.Background(), sendKey{}, "req-7")
	msg := fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, Subject: "Hi", Text: "x"}
	if err := o.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if err := o.Send(ctx, fmail.Message{}); err == nil {
		t.Fatal("an invalid message was sent")
	}
	remove()
	_ = o.Send(ctx, msg)
	if len(got) != 1 || got[0] != "req-7:1:Hi" {
		t.Fatalf("hooks saw %v", got)
	}
}
