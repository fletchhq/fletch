package pubsub_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
)

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for message")
		panic("unreachable")
	}
}

func raw(fn func([]byte)) pubsub.Handler {
	return func(_ context.Context, m *pubsub.RawMessage) error {
		fn(m.Payload)
		return nil
	}
}

func TestFanOutPreservesOrder(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	chs := [3]chan string{make(chan string, 10), make(chan string, 10), make(chan string, 10)}
	for _, ch := range chs {
		cancel, err := b.Subscribe(ctx, "t", raw(func(p []byte) { ch <- string(p) }))
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
	}
	for i := range 5 {
		if err := pubsub.PublishRaw(ctx, b, "t", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	for _, ch := range chs {
		for i := range 5 {
			if got := recv(t, ch); got != fmt.Sprint(i) {
				t.Fatalf("got %q want %d", got, i)
			}
		}
	}
}

func TestTopicsAreIsolated(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	var n atomic.Int32
	cancel, _ := b.Subscribe(ctx, "a", raw(func([]byte) { n.Add(1) }))
	defer cancel()
	_ = pubsub.PublishRaw(ctx, b, "b", []byte("x"))
	done := make(chan struct{})
	c2, _ := b.Subscribe(ctx, "a", raw(func([]byte) { close(done) }))
	defer c2()
	_ = pubsub.PublishRaw(ctx, b, "a", []byte("y"))
	recv(t, done)
	if n.Load() > 1 {
		t.Fatal("received message from another topic")
	}
}

func TestCancelStopsDeliveryAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	var n atomic.Int32
	cancel, _ := b.Subscribe(ctx, "t", raw(func([]byte) { n.Add(1) }))
	cancel()
	cancel()
	for range 10 {
		_ = pubsub.PublishRaw(ctx, b, "t", []byte("x"))
	}
	time.Sleep(20 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("delivered %d after cancel", n.Load())
	}
}

func TestCancelFromInsideHandlerAndSlowSubscriber(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	var cancel func()
	got := make(chan struct{}, 1)
	var err error
	cancel, err = b.Subscribe(ctx, "t", raw(func([]byte) {
		cancel()
		got <- struct{}{}
	}))
	if err != nil {
		t.Fatal(err)
	}
	block := make(chan struct{})
	c2, _ := b.Subscribe(ctx, "t", raw(func([]byte) { <-block }))
	defer c2()
	fast := make(chan string, 1)
	c3, _ := b.Subscribe(ctx, "t", raw(func(p []byte) { fast <- string(p) }))
	defer c3()

	done := make(chan struct{})
	go func() {
		for range 100 {
			_ = pubsub.PublishRaw(ctx, b, "t", []byte("m"))
		}
		close(done)
	}()
	recv(t, done)
	recv(t, got)
	recv(t, fast)
	close(block)
}

func TestContextCancelUnsubscribes(t *testing.T) {
	b := pubsub.Memory()
	ctx, stop := context.WithCancel(context.Background())
	var n atomic.Int32
	if _, err := b.Subscribe(ctx, "t", raw(func([]byte) { n.Add(1) })); err != nil {
		t.Fatal(err)
	}
	stop()
	time.Sleep(20 * time.Millisecond)
	_ = pubsub.PublishRaw(context.Background(), b, "t", []byte("x"))
	time.Sleep(20 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("delivered after context cancel")
	}
	if _, err := b.Subscribe(ctx, "t", raw(func([]byte) {})); err == nil {
		t.Fatal("Subscribe on canceled context succeeded")
	}
	if err := pubsub.PublishRaw(ctx, b, "t", nil); err == nil {
		t.Fatal("Publish on canceled context succeeded")
	}
}

func TestPayloadIsCopiedPerSubscriber(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	ch := make(chan []byte, 2)
	for range 2 {
		c, _ := b.Subscribe(ctx, "t", raw(func(p []byte) { p[0] = 'X'; ch <- p }))
		defer c()
	}
	in := []byte("abc")
	_ = pubsub.PublishRaw(ctx, b, "t", in)
	recv(t, ch)
	recv(t, ch)
	if string(in) != "abc" {
		t.Fatal("subscriber mutated publisher's slice")
	}
}

type order struct {
	ID    int    `json:"id"`
	Email string `json:"email"`
}

func TestTypedTopic(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	topic := pubsub.NewTopic[order]("orders")
	bound := pubsub.Bind(b, topic)

	type subscriber interface {
		Subscribe(ctx context.Context, fn func(order)) (func(), error)
	}
	var live subscriber = bound

	ch := make(chan order, 2)
	cancel, err := live.Subscribe(ctx, func(o order) { ch <- o })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := bound.Publish(ctx, order{ID: 1, Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.Publish(ctx, b, topic, order{ID: 2}); err != nil {
		t.Fatal(err)
	}
	_ = pubsub.PublishRaw(ctx, b, "orders", []byte("not json"))
	if got := recv(t, ch); got.ID != 1 || got.Email != "a@example.com" {
		t.Fatalf("got %+v", got)
	}
	if got := recv(t, ch); got.ID != 2 {
		t.Fatalf("got %+v", got)
	}
	if topic.Name() != "orders" {
		t.Fatal("name")
	}
	if err := pubsub.Publish(ctx, b, pubsub.NewTopic[chan int]("bad"), make(chan int)); err == nil {
		t.Fatal("unencodable message accepted")
	}
}

func TestConcurrentUse(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	var wg sync.WaitGroup
	var got atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				c, _ := b.Subscribe(ctx, "t", raw(func([]byte) { got.Add(1) }))
				_ = pubsub.PublishRaw(ctx, b, "t", []byte("x"))
				c()
			}
		}()
	}
	wg.Wait()
}

func TestDescribe(t *testing.T) {
	if got := pubsub.Memory().Describe().Provider; got != "pubsub.memory" {
		t.Fatal(got)
	}
}

func TestConformance(t *testing.T) {
	pubsubtest.RunDriverSuite(t, func(*testing.T) pubsub.Broker { return pubsub.Memory() })
}
