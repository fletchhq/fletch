package pubsub_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

func TestMatchPattern(t *testing.T) {
	for _, c := range []struct {
		pattern, topic string
		want           bool
	}{
		{"a.b", "a.b", true},
		{"a.b", "a.c", false},
		{"a.*", "a.b", true},
		{"a.*", "a", false},
		{"a.*", "a.b.c", false},
		{"*.b", "x.b", true},
		{"a.>", "a.b", true},
		{"a.>", "a.b.c", true},
		{"a.>", "a", false},
		{">", "a", true},
		{">", "a.b", true},
		{"*", "a", true},
		{"*", "a.b", false},
		{"a.*.c", "a.x.c", true},
		{"a.*.c", "a.x.d", false},
		{"a.>", "b.c", false},
	} {
		if got := pubsub.MatchPattern(c.pattern, c.topic); got != c.want {
			t.Errorf("MatchPattern(%q, %q) = %v, want %v", c.pattern, c.topic, got, c.want)
		}
	}
	for _, bad := range []string{"", "a.>.b", "a*.b", "a.b>"} {
		if pubsub.ValidatePattern(bad) == nil {
			t.Errorf("ValidatePattern(%q) accepted", bad)
		}
	}
	for _, ok := range []string{"a", "a.*", "a.>", "*.*", ">"} {
		if err := pubsub.ValidatePattern(ok); err != nil {
			t.Errorf("ValidatePattern(%q): %v", ok, err)
		}
	}
}

func TestMemoryGroupKeepsMessagesUntilAMemberJoins(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	first := make(chan string, 4)
	cancel, err := pubsub.SubscribeRaw(ctx, b, "t", payloadsTo(first), pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_ = pubsub.PublishRaw(ctx, b, "t", []byte("while-away"))
	later := make(chan string, 4)
	c2, err := pubsub.SubscribeRaw(ctx, b, "t", payloadsTo(later), pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer c2()
	if got := recv(t, later); got != "while-away" {
		t.Fatalf("got %q", got)
	}
	select {
	case got := <-first:
		t.Fatalf("cancelled member got %q", got)
	default:
	}
}

func TestMemoryGroupMemberLeavingHandsBackItsQueue(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory()
	block := make(chan struct{})
	var slowGot atomic.Int32
	slow, err := pubsub.SubscribeRaw(ctx, b, "t", func(context.Context, *pubsub.RawMessage) error {
		slowGot.Add(1)
		<-block
		return nil
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	fast := make(chan string, 16)
	c2, _ := pubsub.SubscribeRaw(ctx, b, "t", payloadsTo(fast), pubsub.WithGroup("g"))
	defer c2()
	for _, p := range []string{"1", "2", "3", "4"} {
		_ = pubsub.PublishRaw(ctx, b, "t", []byte(p))
	}
	got := []string{recv(t, fast), recv(t, fast)}
	slow()
	close(block)
	got = append(got, recv(t, fast))
	slices.Sort(got)
	if slowGot.Load() != 1 || len(got) != 3 {
		t.Fatalf("slow handled %d, fast %v", slowGot.Load(), got)
	}
}

func TestMemoryGroupPublishRacingLastMemberCancelDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	for i := range 300 {
		b := pubsub.Memory()
		cancel, err := pubsub.SubscribeRaw(ctx, b, "t", func(context.Context, *pubsub.RawMessage) error { return nil }, pubsub.WithGroup("g"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 20 {
					_ = pubsub.PublishRaw(ctx, b, "t", []byte("x"))
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cancel()
		}()
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: Publish and cancel deadlocked", i)
		}
	}
}

func TestMemoryGroupRetryGivesUp(t *testing.T) {
	ctx := context.Background()
	b := pubsub.Memory(pubsub.WithGroupRetry(3, time.Millisecond))
	var n atomic.Int32
	cancel, _ := pubsub.SubscribeRaw(ctx, b, "t", func(context.Context, *pubsub.RawMessage) error {
		n.Add(1)
		return errors.New("no")
	}, pubsub.WithGroup("g"))
	defer cancel()
	_ = pubsub.PublishRaw(ctx, b, "t", []byte("x"))
	time.Sleep(100 * time.Millisecond)
	if n.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", n.Load())
	}
}

type noCaps struct{ pubsub.Broker }

func TestCapabilitiesAndUnsupported(t *testing.T) {
	ctx := context.Background()
	if got := pubsub.Capabilities(pubsub.Memory()); !slices.Equal(got, []string{pubsub.CapGroups, pubsub.CapPatterns}) {
		t.Fatalf("memory capabilities %v", got)
	}
	plain := noCaps{pubsub.Memory()}
	h := func(context.Context, *pubsub.RawMessage) error { return nil }
	if _, err := pubsub.SubscribeRaw(ctx, plain, "t", h, pubsub.WithGroup("g")); !errors.Is(err, pubsub.ErrUnsupported) {
		t.Fatalf("group on plain broker: %v", err)
	}
	if _, err := pubsub.SubscribePatternRaw(ctx, plain, "a.*", h); !errors.Is(err, pubsub.ErrUnsupported) {
		t.Fatalf("pattern on plain broker: %v", err)
	}
	if _, err := pubsub.SubscribePatternRaw(ctx, pubsub.Memory(), "a.*", h, pubsub.WithGroup("g")); !errors.Is(err, pubsub.ErrUnsupported) {
		t.Fatalf("group on a pattern: %v", err)
	}
	if err := pubsub.PublishRawTx(ctx, plain, nil, "t", nil); !errors.Is(err, pubsub.ErrNoTx) {
		t.Fatalf("tx on plain broker: %v", err)
	}
	bus := pubsub.NewBus(plain)
	if _, err := bus.SubscribeGroup(ctx, "t", "g", h); !errors.Is(err, pubsub.ErrUnsupported) {
		t.Fatalf("bus group: %v", err)
	}
	if err := pubsub.PublishRawTx(ctx, bus, nil, "t", nil); !errors.Is(err, pubsub.ErrNoTx) {
		t.Fatalf("bus tx: %v", err)
	}
	if d := bus.Describe(); d.Provider != "pubsub.memory" || len(d.Capabilities) != 0 {
		t.Fatalf("bus describe %+v", d)
	}
}

func TestBusMiddlewareAndTraceHooks(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var order []string
	mark := func(name string) pubsub.Middleware {
		return func(next pubsub.Handler) pubsub.Handler {
			return func(ctx context.Context, m *pubsub.RawMessage) error {
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				return next(ctx, m)
			}
		}
	}
	type spanKey struct{}
	bus := pubsub.NewBus(pubsub.Memory(),
		pubsub.Use(mark("bus1"), mark("bus2")),
		pubsub.WithTraceInjector(func(context.Context) string { return "injected" }),
		pubsub.WithTraceExtractor(func(ctx context.Context, trace string) context.Context {
			return context.WithValue(ctx, spanKey{}, "span:"+trace)
		}))
	got := make(chan string, 1)
	cancel, err := pubsub.SubscribeRaw(ctx, bus, "t", func(ctx context.Context, m *pubsub.RawMessage) error {
		got <- ctx.Value(spanKey{}).(string) + "|" + pubsub.TraceFromContext(ctx)
		return nil
	}, pubsub.WithMiddleware(mark("sub")))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	_ = pubsub.PublishRaw(ctx, bus, "t", []byte("x"))
	if g := recv(t, got); g != "span:injected|injected" {
		t.Fatalf("handler saw %q", g)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(order, ",") != "bus1,bus2,sub" {
		t.Fatalf("middleware order %v", order)
	}
}

func TestBusObserverSeesDecodeErrorsAndSubscriptions(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var kinds []pubsub.EventKind
	var decodeErr error
	bus := pubsub.NewBus(pubsub.Memory())
	remove := bus.Observe(func(r pubsub.EventRecord) {
		mu.Lock()
		defer mu.Unlock()
		kinds = append(kinds, r.Kind)
		if r.Kind == pubsub.EventDecodeError {
			decodeErr = r.Err
		}
	})
	done := make(chan struct{})
	cancel, err := pubsub.Subscribe(ctx, bus, pubsub.NewTopic[int]("n"), func(context.Context, *pubsub.Message[int]) error { return nil },
		pubsub.WithOnDecodeError(func(context.Context, *pubsub.RawMessage, error) { close(done) }))
	if err != nil {
		t.Fatal(err)
	}
	_ = pubsub.PublishRaw(ctx, bus, "n", []byte("nope"))
	recv(t, done)
	time.Sleep(10 * time.Millisecond)
	cancel()
	remove()
	_ = pubsub.PublishRaw(ctx, bus, "n", []byte("1"))
	mu.Lock()
	defer mu.Unlock()
	want := []pubsub.EventKind{pubsub.EventSubscribe, pubsub.EventPublish, pubsub.EventDecodeError, pubsub.EventUnsubscribe}
	if !slices.Equal(kinds, want) {
		t.Fatalf("kinds %v, want %v", kinds, want)
	}
	var derr *pubsub.DecodeError
	if !errors.As(decodeErr, &derr) {
		t.Fatalf("decode record error %v", decodeErr)
	}
	if subs := bus.Subscriptions(); len(subs) != 0 {
		t.Fatalf("subscriptions after cancel %v", subs)
	}
}

func payloadsTo(ch chan string) pubsub.Handler {
	return func(_ context.Context, m *pubsub.RawMessage) error {
		ch <- string(m.Payload)
		return nil
	}
}
