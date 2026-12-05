package redis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
	goredis "github.com/redis/go-redis/v9"
)

func newBroker(t *testing.T, opts ...Option) (*Broker, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	b := New("redis://"+mr.Addr(), append([]Option{WithRetryDelay(100 * time.Millisecond)}, opts...)...)
	t.Cleanup(func() { b.Close() })
	return b, mr
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func TestConformance(t *testing.T) {
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker {
		t.Helper()

		b, _ := newBroker(t)
		return b
	})
}

func TestConformanceRealRedis(t *testing.T) {
	url := os.Getenv("FLETCH_TEST_REDIS_URL")
	if url == "" {
		t.Skip("FLETCH_TEST_REDIS_URL not set")
	}
	var n atomic.Int32
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker {
		t.Helper()

		b := New(url, WithPrefix(fmt.Sprintf("fletchtest:%d:%d:", time.Now().UnixNano(), n.Add(1))), WithRetryDelay(100*time.Millisecond))
		t.Cleanup(func() { b.Close() })
		return b
	})
}

func TestCompetingConsumersHandleEachMessageOnce(t *testing.T) {
	b, _ := newBroker(t)
	var mu sync.Mutex
	seen := map[string]int{}
	var a, c atomic.Int32
	for i, cnt := range []*atomic.Int32{&a, &c} {
		cancel, err := pubsub.SubscribeRaw(context.Background(), b, "jobs", func(_ context.Context, m *pubsub.RawMessage) error {
			mu.Lock()
			seen[string(m.Payload)]++
			mu.Unlock()
			cnt.Add(1)
			return nil
		}, pubsub.WithGroup("w"))
		if err != nil {
			t.Fatalf("member %d: %v", i, err)
		}
		t.Cleanup(cancel)
	}
	const n = 40
	for i := range n {
		if err := pubsub.PublishRaw(context.Background(), b, "jobs", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for a.Load()+c.Load() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != n {
		t.Fatalf("handled %d distinct messages, want %d", len(seen), n)
	}
	for k, v := range seen {
		if v != 1 {
			t.Fatalf("message %s handled %d times", k, v)
		}
	}
}

func TestHandlerErrorIsNotAckedAndRedelivered(t *testing.T) {
	b, mr := newBroker(t)
	var calls atomic.Int32
	done := make(chan struct{})
	cancel, err := pubsub.SubscribeRaw(context.Background(), b, "flaky", func(context.Context, *pubsub.RawMessage) error {
		if calls.Add(1) < 3 {
			return errors.New("boom")
		}
		close(done)
		return nil
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.PublishRaw(context.Background(), b, "flaky", []byte("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, done)
	if got := calls.Load(); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, _ := goredis.NewClient(&goredis.Options{Addr: mr.Addr()}).XPending(context.Background(), b.stream("flaky"), "g").Result(); p != nil && p.Count == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("entry was not acknowledged after success")
}

func TestMaxAttemptsDrops(t *testing.T) {
	b, _ := newBroker(t, WithMaxAttempts(2), WithRetryDelay(20*time.Millisecond))
	var calls atomic.Int32
	cancel, err := pubsub.SubscribeRaw(context.Background(), b, "bad", func(context.Context, *pubsub.RawMessage) error {
		calls.Add(1)
		return errors.New("always")
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	_ = pubsub.PublishRaw(context.Background(), b, "bad", []byte("x"))
	time.Sleep(1500 * time.Millisecond)
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestStaleEntryOfDeadMemberIsClaimed(t *testing.T) {
	b, mr := newBroker(t, WithAckWait(150*time.Millisecond))
	ctx := context.Background()
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	key := b.stream("crash")
	if err := raw.XGroupCreateMkStream(ctx, key, "g", "$").Err(); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRaw(ctx, b, "crash", []byte("orphan"), pubsub.WithID("o-1")); err != nil {
		t.Fatal(err)
	}
	res, err := raw.XReadGroup(ctx, &goredis.XReadGroupArgs{Group: "g", Consumer: "ghost", Streams: []string{key, ">"}, Count: 1, Block: -1}).Result()
	if err != nil || len(res) != 1 || len(res[0].Messages) != 1 {
		t.Fatalf("ghost read: %v %v", res, err)
	}
	got := make(chan *pubsub.RawMessage, 1)
	cancel, err := pubsub.SubscribeRaw(ctx, b, "crash", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil }, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if m := recv(t, got); m.ID != "o-1" || m.Group != "g" {
		t.Fatalf("%+v", m)
	}
}

func TestRetryIsSkippedAfterAnotherMemberAcks(t *testing.T) {
	runRetrySkippedAfterAnotherMemberAcks(t, func(t *testing.T) *Broker {
		t.Helper()

		b, _ := newBroker(t, WithAckWait(200*time.Millisecond), WithRetryDelay(2*time.Second))
		return b
	})
}

func TestRetryIsSkippedAfterAnotherMemberAcksRealRedis(t *testing.T) {
	url := os.Getenv("FLETCH_TEST_REDIS_URL")
	if url == "" {
		t.Skip("FLETCH_TEST_REDIS_URL not set")
	}
	runRetrySkippedAfterAnotherMemberAcks(t, func(t *testing.T) *Broker {
		t.Helper()

		b := New(url, WithPrefix(fmt.Sprintf("fletchtest:%d:", time.Now().UnixNano())), WithAckWait(200*time.Millisecond), WithRetryDelay(2*time.Second))
		t.Cleanup(func() { b.Close() })
		return b
	})
}

func runRetrySkippedAfterAnotherMemberAcks(t *testing.T, newB func(*testing.T) *Broker) {
	t.Helper()

	b := newB(t)
	ctx := context.Background()
	var aCalls, bCalls atomic.Int32
	failed := make(chan struct{})
	ca, err := pubsub.SubscribeRaw(ctx, b, "handoff", func(context.Context, *pubsub.RawMessage) error {
		if aCalls.Add(1) == 1 {
			close(failed)
		}
		return errors.New("a fails")
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer ca()
	if err := pubsub.PublishRaw(ctx, b, "handoff", []byte("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, failed)
	acked := make(chan struct{})
	cb, err := pubsub.SubscribeRaw(ctx, b, "handoff", func(context.Context, *pubsub.RawMessage) error {
		if bCalls.Add(1) == 1 {
			close(acked)
		}
		return nil
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer cb()
	recv(t, acked)
	time.Sleep(3 * time.Second)
	if a, bc := aCalls.Load(), bCalls.Load(); a != 1 || bc != 1 {
		t.Fatalf("member A ran %d times, B %d; want 1 and 1", a, bc)
	}
}

func TestRetryDoesNotStealFromMemberHoldingIt(t *testing.T) {
	runRetryDoesNotSteal(t, func(t *testing.T) *Broker {
		t.Helper()

		b, _ := newBroker(t, WithAckWait(time.Minute), WithRetryDelay(300*time.Millisecond))
		return b
	})
}

func TestRetryDoesNotStealFromMemberHoldingItRealRedis(t *testing.T) {
	url := os.Getenv("FLETCH_TEST_REDIS_URL")
	if url == "" {
		t.Skip("FLETCH_TEST_REDIS_URL not set")
	}
	runRetryDoesNotSteal(t, func(t *testing.T) *Broker {
		t.Helper()

		b := New(url, WithPrefix(fmt.Sprintf("fletchtest:%d:", time.Now().UnixNano())), WithAckWait(time.Minute), WithRetryDelay(300*time.Millisecond))
		t.Cleanup(func() { b.Close() })
		return b
	})
}

// runRetryDoesNotSteal has member A fail a message, then member B claim it
// and hold it unacknowledged past A's retry delay. A must drop its retry
// and leave B the owner.
func runRetryDoesNotSteal(t *testing.T, newB func(*testing.T) *Broker) {
	t.Helper()

	b := newB(t)
	ctx := context.Background()
	key := b.stream("held")
	owner := func() string {
		t.Helper()
		p, err := b.client.XPendingExt(ctx, &goredis.XPendingExtArgs{Stream: key, Group: "g", Start: "-", End: "+", Count: 10}).Result()
		if err != nil || len(p) != 1 {
			t.Fatalf("pending %v, %v", p, err)
		}
		return p[0].Consumer
	}
	var aCalls atomic.Int32
	failed := make(chan struct{})
	ca, err := pubsub.SubscribeRaw(ctx, b, "held", func(context.Context, *pubsub.RawMessage) error {
		if aCalls.Add(1) == 1 {
			close(failed)
		}
		return errors.New("a fails")
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer ca()
	if err := pubsub.PublishRaw(ctx, b, "held", []byte("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, failed)
	time.Sleep(50 * time.Millisecond)
	if owner() == "member-b" {
		t.Fatal("setup: B owns the entry before claiming it")
	}
	ids, err := b.client.XPendingExt(ctx, &goredis.XPendingExtArgs{Stream: key, Group: "g", Start: "-", End: "+", Count: 1}).Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.client.XClaimJustID(ctx, &goredis.XClaimArgs{Stream: key, Group: "g", Consumer: "member-b", Messages: []string{ids[0].ID}}).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if n := aCalls.Load(); n != 1 {
		t.Fatalf("member A ran %d times after B claimed the entry; want 1", n)
	}
	if got := owner(); got != "member-b" {
		t.Fatalf("owner is %s, want member-b", got)
	}
}

func realRedis(t *testing.T, opts ...Option) *Broker {
	t.Helper()
	url := os.Getenv("FLETCH_TEST_REDIS_URL")
	if url == "" {
		t.Skip("FLETCH_TEST_REDIS_URL not set")
	}
	b := New(url, append([]Option{WithPrefix(fmt.Sprintf("fletchtest:%d:", time.Now().UnixNano()))}, opts...)...)
	t.Cleanup(func() { b.Close() })
	return b
}

func TestFailedBatchEntryDoesNotStealFromClaimer(t *testing.T) {
	b, _ := newBroker(t, WithAckWait(time.Minute), WithRetryDelay(300*time.Millisecond))
	runBatchSteal(t, b, 100*time.Millisecond, 1)
}

func TestFailedBatchEntryDoesNotStealFromClaimerRealRedis(t *testing.T) {
	runBatchSteal(t, realRedis(t, WithAckWait(time.Minute), WithRetryDelay(300*time.Millisecond)), 100*time.Millisecond, 1)
}

func TestBatchEntryClaimedByAnotherMemberIsSkipped(t *testing.T) {
	b, _ := newBroker(t, WithAckWait(time.Second), WithRetryDelay(300*time.Millisecond))
	runBatchSteal(t, b, 600*time.Millisecond, 0)
}

func TestBatchEntryClaimedByAnotherMemberIsSkippedRealRedis(t *testing.T) {
	runBatchSteal(t, realRedis(t, WithAckWait(time.Second), WithRetryDelay(300*time.Millisecond)), 600*time.Millisecond, 0)
}

// runBatchSteal has member A read two entries in one batch and block on the
// first for hold, while member B claims the second. When A gets to the
// second it fails at once; B must stay its owner. A runs the second
// wantRuns times: once while the claim may be too new to look for, never
// once A has held the batch for half the ack wait.
func runBatchSteal(t *testing.T, b *Broker, hold time.Duration, wantRuns int32) {
	t.Helper()

	ctx := context.Background()
	key := b.stream("batch")
	if err := b.client.XGroupCreateMkStream(ctx, key, "g", "$").Err(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"first", "second"} {
		if err := pubsub.PublishRaw(ctx, b, "batch", []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() []goredis.XPendingExt {
		t.Helper()
		p, err := b.client.XPendingExt(ctx, &goredis.XPendingExtArgs{Stream: key, Group: "g", Start: "-", End: "+", Count: 10}).Result()
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	started, release := make(chan struct{}), make(chan struct{})
	firstDone := make(chan struct{})
	var secondRuns atomic.Int32
	ca, err := pubsub.SubscribeRaw(ctx, b, "batch", func(_ context.Context, m *pubsub.RawMessage) error {
		if string(m.Payload) == "first" {
			close(started)
			<-release
			close(firstDone)
			return nil
		}
		secondRuns.Add(1)
		return errors.New("a fails")
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer ca()
	recv(t, started)
	p := pending()
	if len(p) != 2 || p[0].Consumer != p[1].Consumer {
		t.Fatalf("setup: A did not read both entries in one batch: %+v", p)
	}
	time.Sleep(50 * time.Millisecond)
	if err := b.client.XClaimJustID(ctx, &goredis.XClaimArgs{Stream: key, Group: "g", Consumer: "member-b", Messages: []string{p[1].ID}}).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(hold - 50*time.Millisecond)
	close(release)
	recv(t, firstDone)
	time.Sleep(100 * time.Millisecond)
	check := func(when string) {
		t.Helper()
		p := pending()
		if len(p) != 1 || p[0].Consumer != "member-b" {
			t.Fatalf("%s: pending %+v, want only the second entry owned by member-b", when, p)
		}
		if n := secondRuns.Load(); n != wantRuns {
			t.Fatalf("%s: A ran the claimed entry %d times, want %d", when, n, wantRuns)
		}
	}
	check("after A handled the batch")
	if wantRuns > 0 {
		time.Sleep(500 * time.Millisecond)
		check("after A's retry came due")
	}
}

func TestPatternsAreExact(t *testing.T) {
	b, _ := newBroker(t)
	got := make(chan string, 8)
	cancel, err := b.SubscribePattern(context.Background(), "a.*.c", func(_ context.Context, m *pubsub.RawMessage) error { got <- m.Topic; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	for _, topic := range []string{"a.b.c", "a.b.x.c", "a.b", "a.b.c.d"} {
		_ = pubsub.PublishRaw(context.Background(), b, topic, nil)
	}
	if v := recv(t, got); v != "a.b.c" {
		t.Fatal(v)
	}
	select {
	case v := <-got:
		t.Fatalf("unexpected %q", v)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := b.SubscribePattern(context.Background(), "a.>.b", nil); err == nil {
		t.Fatal("invalid pattern accepted")
	}
}

func TestGlobCharsInTopicAreLiteral(t *testing.T) {
	b, _ := newBroker(t)
	got := make(chan string, 4)
	cancel, err := b.SubscribePattern(context.Background(), "x[1].>", func(_ context.Context, m *pubsub.RawMessage) error { got <- m.Topic; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	_ = pubsub.PublishRaw(context.Background(), b, "x1.a", nil)
	_ = pubsub.PublishRaw(context.Background(), b, "x[1].a", nil)
	if v := recv(t, got); v != "x[1].a" {
		t.Fatal(v)
	}
}

func TestEnvelopeRoundTrip(t *testing.T) {
	b, _ := newBroker(t)
	got := make(chan *pubsub.RawMessage, 1)
	cancel, _ := b.Subscribe(context.Background(), "env", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil })
	defer cancel()
	err := pubsub.PublishRaw(context.Background(), b, "env", []byte(`{"a":1}`),
		pubsub.WithID("id-1"), pubsub.WithMeta("k", "v"), pubsub.WithTrace("00-abc-def-01"))
	if err != nil {
		t.Fatal(err)
	}
	m := recv(t, got)
	if m.ID != "id-1" || m.Topic != "env" || string(m.Payload) != `{"a":1}` || m.Meta["k"] != "v" || m.Trace != "00-abc-def-01" || m.PublishedAt.IsZero() || m.Group != "" {
		t.Fatalf("%+v", m)
	}
}

func TestCancelStopsGroupReader(t *testing.T) {
	b, _ := newBroker(t)
	var n atomic.Int32
	cancel, err := pubsub.SubscribeRaw(context.Background(), b, "stop", func(context.Context, *pubsub.RawMessage) error { n.Add(1); return nil }, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	cancel()
	time.Sleep(400 * time.Millisecond)
	_ = pubsub.PublishRaw(context.Background(), b, "stop", nil)
	time.Sleep(400 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("delivered after cancel")
	}
	done := make(chan struct{})
	go func() { b.Close(); close(done) }()
	recv(t, done)
}

func TestDescribeRedactsAndReports(t *testing.T) {
	b := New("redis://alice:s3cret@cache.internal:6380/2")
	d := b.Describe()
	if d.Provider != "pubsub.redis" || !slices.Contains(d.Capabilities, pubsub.CapGroups) || !slices.Contains(d.Capabilities, pubsub.CapPatterns) {
		t.Fatalf("%+v", d)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "s3cret") || strings.Contains(v, "alice") {
			t.Fatalf("%s leaks credentials: %q", k, v)
		}
	}
	if d.Settings["auth"] != pubsub.Redacted || d.Settings["addr"] != "cache.internal:6380" || d.Settings["db"] != "2" {
		t.Fatalf("%v", d.Settings)
	}
	if err := New("not a url ::").Publish(context.Background(), pubsub.NewRawMessage(context.Background(), "t", nil)); err == nil {
		t.Fatal("bad URL accepted")
	}
}

func TestConstructorDoesNoIO(t *testing.T) {
	start := time.Now()
	b := New("redis://203.0.113.1:6379")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("constructor did I/O")
	}
	b.Close()
}
