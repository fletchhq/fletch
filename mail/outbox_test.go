package mail_test

import (
	"bytes"
	"context"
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
	o.Send(ctx, fmail.Message{From: "app@example.com", To: []string{"a@example.com"}, Text: "x"})
	if got := o.Entries(); len(got) != 1 || got[0].ID != "4" {
		t.Errorf("after Reset = %+v, want ID 4: IDs are never reused", got)
	}
}
