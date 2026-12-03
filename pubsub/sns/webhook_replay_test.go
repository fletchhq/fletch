package sns_test

import (
	"context"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

func TestWebhookRejectsStaleAndReplayedNotifications(t *testing.T) {
	e := newEnv(t)
	got := make(chan *pubsub.RawMessage, 4)
	cancel, _ := e.b.Subscribe(context.Background(), "orders", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil })
	defer cancel()
	arn, _ := arnOf("orders")
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format("2006-01-02T15:04:05.000Z") }
	post := func(id, ts string) int {
		n := notification{"Type": "Notification", "MessageId": id, "TopicArn": arn, "Message": "{}", "Timestamp": ts}
		sign(t, n, "2")
		return postJSON(t, e.hook.URL, n).StatusCode
	}
	for _, c := range []struct{ name, ts string }{
		{"two hours old", at(-2 * time.Hour)},
		{"ten minutes ahead", at(10 * time.Minute)},
		{"no timestamp", ""},
		{"unparseable", "yesterday"},
	} {
		if code := post("stale-"+c.name, c.ts); code != 403 {
			t.Fatalf("%s: status %d, want 403", c.name, code)
		}
	}
	if code := post("once", at(-time.Minute)); code != 200 {
		t.Fatalf("fresh notification: status %d", code)
	}
	if m := recv(t, got); m.ID != "once" {
		t.Fatalf("got %+v", m)
	}
	if code := post("once", at(0)); code != 200 {
		t.Fatalf("replay: status %d, want 200 so SNS stops retrying", code)
	}
	select {
	case m := <-got:
		t.Fatalf("replayed notification delivered again: %+v", m)
	case <-time.After(200 * time.Millisecond):
	}
}
