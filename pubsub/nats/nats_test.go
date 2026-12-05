package nats

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
	"github.com/nats-io/nats-server/v2/server"
)

func startServer(t *testing.T) string {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	return s.ClientURL()
}

func TestConformance(t *testing.T) {
	url := startServer(t)
	var n atomic.Int32
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker {
		t.Helper()

		id := n.Add(1)
		b := New(url, WithStream("S"+string(rune('A'+id))), WithSubjectPrefix("t"+string(rune('a'+id))))
		if err := b.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close() })
		return b
	})
}

func TestLazyStartAndClose(t *testing.T) {
	b := New(startServer(t))
	ch := make(chan string, 1)
	cancel, err := b.Subscribe(context.Background(), "a b.c", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.PublishRaw(context.Background(), b, "a b.c", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != "hi" {
			t.Fatal(got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
	b.Close()
	if err := pubsub.PublishRaw(context.Background(), b, "x", nil); err == nil {
		t.Fatal("publish after close succeeded")
	}
}

func TestConstructorDoesNoIO(t *testing.T) {
	start := time.Now()
	b := New("nats://u:p@203.0.113.1:4222")
	if time.Since(start) > 100*time.Millisecond || b.conn != nil {
		t.Fatal("constructor did I/O")
	}
}

func TestDescribeRedacts(t *testing.T) {
	d := New("nats://alice:s3cret@host1:4222,nats://tok3n@host2:4222/x").Describe()
	if d.Provider != "pubsub.nats" {
		t.Fatal(d.Provider)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "s3cret") || strings.Contains(v, "alice") || strings.Contains(v, "tok3n") {
			t.Fatalf("%s leaks credentials: %q", k, v)
		}
	}
	if d.Settings["auth"] != pubsub.Redacted {
		t.Fatalf("%v", d.Settings)
	}
	if got := New("nats://host:4222").Describe().Settings["url"]; got != "nats://host:4222" {
		t.Fatal(got)
	}
}

func TestSubjectMapping(t *testing.T) {
	b := New("x")
	seen := map[string]string{}
	for _, topic := range []string{"", "a", "a.b", "a b", "a*", "a>", "%", "%25", "é", "orders/1", "a..b", "a.", ".a", "*", ">", "a.*"} {
		s := b.subject(topic)
		rest := strings.TrimPrefix(s, "fletch.pubsub.")
		if strings.ContainsAny(rest, "*> ") {
			t.Fatalf("%q -> %q has wildcards", topic, s)
		}
		if len(strings.Split(rest, ".")) != len(strings.Split(topic, ".")) || strings.Contains(rest, "..") || strings.HasSuffix(rest, ".") {
			t.Fatalf("%q -> %q: tokens do not follow segments", topic, s)
		}
		if prev, dup := seen[s]; dup {
			t.Fatalf("%q and %q collide on %q", topic, prev, s)
		}
		seen[s] = topic
		if got := b.topicOf(s); got != topic {
			t.Fatalf("topicOf(%q) = %q, want %q", s, got, topic)
		}
	}
	if got := b.patternSubject("orders.*.é.>"); got != "fletch.pubsub.orders.*.%C3%A9.>" {
		t.Fatal(got)
	}
	if a, b2 := durableName("billing team", "t"), durableName("billing_team", "t"); a == b2 || !strings.HasPrefix(a, "billing_team_") {
		t.Fatalf("durable names %q %q", a, b2)
	}
}

// firingCtx reports cancellation as soon as Subscribe registers its
// AfterFunc, as a context canceled during registration would.
type firingCtx struct {
	context.Context
	done  chan struct{}
	fired atomic.Bool
}

func newFiringCtx() *firingCtx {
	return &firingCtx{Context: context.Background(), done: make(chan struct{})}
}

func (c *firingCtx) Done() <-chan struct{} { return c.done }

func (c *firingCtx) Err() error {
	if c.fired.Load() {
		return context.Canceled
	}
	return nil
}

func (c *firingCtx) AfterFunc(f func()) func() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		fr, more := frames.Next()
		if !strings.HasPrefix(fr.Function, "context.") {
			if strings.Contains(fr.Function, ").consume") {
				c.fired.Store(true)
				go f()
				return func() bool { return false }
			}
			break
		}
		if !more {
			break
		}
	}
	return func() bool { return true }
}

func TestSubscribeConcurrentCancelNoRace(t *testing.T) {
	noop := func(context.Context, *pubsub.RawMessage) error { return nil }
	b := New(startServer(t))
	defer b.Close()
	for i := 0; i < 500; i++ {
		cancel, err := b.Subscribe(newFiringCtx(), "race", noop)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
		cancel()
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				ctx, cancelCtx := context.WithCancel(context.Background())
				go cancelCtx()
				cancel, err := b.Subscribe(ctx, "race", noop)
				if err == nil {
					cancel()
					cancel()
				}
				cancelCtx()
			}
		}()
	}
	wg.Wait()
}

func TestGroupsAcrossReplicasHandleEachMessageOnce(t *testing.T) {
	url := startServer(t)
	ctx := context.Background()
	var mu sync.Mutex
	seen := map[string]int{}
	for range 2 {
		b := New(url, WithStream("GRP"), WithSubjectPrefix("grp"), WithMemoryStorage())
		t.Cleanup(func() { b.Close() })
		cancel, err := pubsub.SubscribeRaw(ctx, b, "orders.paid", func(_ context.Context, m *pubsub.RawMessage) error {
			mu.Lock()
			seen[string(m.Payload)]++
			mu.Unlock()
			return nil
		}, pubsub.WithGroup("billing"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cancel)
	}
	pub := New(url, WithStream("GRP"), WithSubjectPrefix("grp"), WithMemoryStorage())
	t.Cleanup(func() { pub.Close() })
	const n = 40
	for i := range n {
		if err := pubsub.PublishRaw(ctx, pub, "orders.paid", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		got := len(seen)
		mu.Unlock()
		if got == n || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != n {
		t.Fatalf("handled %d of %d", len(seen), n)
	}
	for p, c := range seen {
		if c != 1 {
			t.Fatalf("message %s handled %d times", p, c)
		}
	}
}

func TestDedupID(t *testing.T) {
	b := New(startServer(t))
	defer b.Close()
	ctx := context.Background()
	ch := make(chan string, 4)
	cancel, err := pubsub.SubscribeRaw(ctx, b, "d", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	for _, p := range []string{"first", "dup"} {
		if err := pubsub.PublishRaw(ctx, b, "d", []byte(p), pubsub.WithDedupID("same")); err != nil {
			t.Fatal(err)
		}
	}
	_ = pubsub.PublishRaw(ctx, b, "d", []byte("next"))
	if got := <-ch; got != "first" {
		t.Fatal(got)
	}
	if got := <-ch; got != "next" {
		t.Fatalf("got %q; the duplicate was delivered", got)
	}
}
