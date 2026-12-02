// Package pubsubtest is the conformance suite every pubsub.Broker must pass.
// Delivery is awaited with timeouts so distributed brokers pass as well as
// in-process ones.
package pubsubtest

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

const wait = 10 * time.Second

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private|dsn|nkey|seed`)

// Run runs the suite. newBroker must return a started broker with its own
// isolated state, and register any cleanup with t.Cleanup.
func Run(t *testing.T, newBroker func(t *testing.T) pubsub.Broker) {
	t.Helper()
	cases := []struct {
		name string
		fn   func(*testing.T, pubsub.Broker)
	}{
		{"FanOut", fanOut},
		{"TopicIsolation", topicIsolation},
		{"PerSubscriberOrder", perSubscriberOrder},
		{"CancelIdempotentAndStops", cancelIdempotent},
		{"CancelFromInsideCallback", cancelFromCallback},
		{"ContextCancelCleansUp", contextCancel},
		{"TypedTopic", typedTopic},
		{"Describe", describe},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.fn(t, newBroker(t)) })
	}
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatal("timed out waiting for message")
		panic("unreachable")
	}
}

func subscribe(t *testing.T, b pubsub.Broker, ctx context.Context, topic string, fn func([]byte)) func() {
	t.Helper()
	cancel, err := b.Subscribe(ctx, topic, fn)
	if err != nil {
		t.Fatalf("subscribe %q: %v", topic, err)
	}
	t.Cleanup(cancel)
	return cancel
}

func publish(t *testing.T, b pubsub.Broker, topic, payload string) {
	t.Helper()
	if err := b.Publish(context.Background(), topic, []byte(payload)); err != nil {
		t.Fatalf("publish %q: %v", topic, err)
	}
}

func fanOut(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	chs := make([]chan string, 3)
	for i := range chs {
		ch := make(chan string, 16)
		chs[i] = ch
		subscribe(t, b, ctx, "fan", func(p []byte) { ch <- string(p) })
	}
	publish(t, b, "fan", "hello")
	for i, ch := range chs {
		if got := recv(t, ch); got != "hello" {
			t.Fatalf("subscriber %d got %q", i, got)
		}
	}
}

func topicIsolation(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	a, other := make(chan string, 16), make(chan string, 16)
	subscribe(t, b, ctx, "iso.a", func(p []byte) { a <- string(p) })
	subscribe(t, b, ctx, "iso.b", func(p []byte) { other <- string(p) })
	publish(t, b, "iso.b", "for-b")
	publish(t, b, "iso.a", "for-a")
	if got := recv(t, a); got != "for-a" {
		t.Fatalf("topic a got %q", got)
	}
	if got := recv(t, other); got != "for-b" {
		t.Fatalf("topic b got %q", got)
	}
	select {
	case got := <-a:
		t.Fatalf("topic a received extra %q", got)
	case got := <-other:
		t.Fatalf("topic b received extra %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func perSubscriberOrder(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	const n = 50
	chs := [2]chan string{make(chan string, n), make(chan string, n)}
	for _, ch := range chs {
		subscribe(t, b, ctx, "order", func(p []byte) { ch <- string(p) })
	}
	for i := range n {
		publish(t, b, "order", fmt.Sprint(i))
	}
	for s, ch := range chs {
		for i := range n {
			if got := recv(t, ch); got != fmt.Sprint(i) {
				t.Fatalf("subscriber %d: got %q want %d", s, got, i)
			}
		}
	}
}

func cancelIdempotent(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	var n atomic.Int32
	cancel := subscribe(t, b, ctx, "cancel", func([]byte) { n.Add(1) })
	cancel()
	cancel()
	sentinel := make(chan string, 16)
	subscribe(t, b, ctx, "cancel", func(p []byte) { sentinel <- string(p) })
	for range 5 {
		publish(t, b, "cancel", "x")
	}
	for range 5 {
		recv(t, sentinel)
	}
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("delivered %d messages after cancel", n.Load())
	}
}

func cancelFromCallback(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	var cancel func()
	var mu sync.Mutex
	got := make(chan struct{}, 100)
	c, err := b.Subscribe(ctx, "selfcancel", func([]byte) {
		mu.Lock()
		c := cancel
		mu.Unlock()
		c()
		got <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cancel = c
	mu.Unlock()
	t.Cleanup(c)
	sentinel := make(chan string, 16)
	subscribe(t, b, ctx, "selfcancel", func(p []byte) { sentinel <- string(p) })
	publish(t, b, "selfcancel", "a")
	publish(t, b, "selfcancel", "b")
	recv(t, got)
	recv(t, sentinel)
	recv(t, sentinel)
}

func contextCancel(t *testing.T, b pubsub.Broker) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var n atomic.Int32
	if _, err := b.Subscribe(ctx, "ctx", func([]byte) { n.Add(1) }); err != nil {
		t.Fatal(err)
	}
	stop()
	time.Sleep(100 * time.Millisecond)
	sentinel := make(chan string, 16)
	subscribe(t, b, context.Background(), "ctx", func(p []byte) { sentinel <- string(p) })
	publish(t, b, "ctx", "x")
	recv(t, sentinel)
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("delivered after context cancel")
	}
	if _, err := b.Subscribe(ctx, "ctx", func([]byte) {}); err == nil {
		t.Fatal("Subscribe on canceled context succeeded")
	}
	if err := b.Publish(ctx, "ctx", nil); err == nil {
		t.Fatal("Publish on canceled context succeeded")
	}
}

type message struct {
	ID    int    `json:"id"`
	Email string `json:"email"`
}

func typedTopic(t *testing.T, b pubsub.Broker) {
	ctx := context.Background()
	topic := pubsub.NewTopic[message]("typed")
	bound := pubsub.Bind(b, topic)
	ch := make(chan message, 4)
	cancel, err := bound.Subscribe(ctx, func(m message) { ch <- m })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := bound.Publish(ctx, message{ID: 1, Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.Publish(ctx, b, topic, message{ID: 2}); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, ch); got.ID != 1 || got.Email != "a@example.com" {
		t.Fatalf("got %+v", got)
	}
	if got := recv(t, ch); got.ID != 2 {
		t.Fatalf("got %+v", got)
	}
}

func describe(t *testing.T, b pubsub.Broker) {
	d := b.Describe()
	if d.Provider == "" {
		t.Fatal("empty provider")
	}
	for k, v := range d.Settings {
		if sensitive.MatchString(k) && v != pubsub.Redacted && v != "" {
			t.Fatalf("setting %q is not redacted: %q", k, v)
		}
	}
}
