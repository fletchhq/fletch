package pgnotify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
)

func TestConstructorDoesNoIO(t *testing.T) {
	b := New("postgres://u:p@203.0.113.1:1/db?sslmode=disable")
	if b.pool != nil {
		t.Fatal("constructor opened a pool")
	}
	start := time.Now()
	New("postgres://u:p@203.0.113.1:1/db")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("constructor blocked")
	}
}

func TestBadArgumentSurfacesOnStart(t *testing.T) {
	if err := New(42).Start(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if err := New("x", WithTable("bad name;")).Start(context.Background()); err == nil {
		t.Fatal("expected invalid table error")
	}
}

func TestDescribeRedactsDSN(t *testing.T) {
	d := New("postgres://user:hunter2@db.internal/app").Describe()
	if d.Provider != "pubsub.pgnotify" {
		t.Fatal(d.Provider)
	}
	if d.Settings["dsn"] != pubsub.Redacted {
		t.Fatalf("dsn not redacted: %v", d.Settings)
	}
	for _, v := range d.Settings {
		if strings.Contains(v, "hunter2") {
			t.Fatal("secret leaked")
		}
	}
}

func TestNotifyPayloadIsCompact(t *testing.T) {
	for _, topic := range []string{"orders", "", strings.Repeat("t", 20000)} {
		p := notifyPayload(topic, "abc", 1<<40)
		if len(p) >= 8000 {
			t.Fatalf("payload %d bytes", len(p))
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(p), &got); err != nil {
			t.Fatalf("%q %v", p, err)
		}
		for _, k := range []string{"topic", "id", "seq"} {
			if _, ok := got[k]; !ok {
				t.Fatalf("topic len %d: missing %q in %q", len(topic), k, p)
			}
		}
		if len(topic) < 100 {
			var tp string
			if err := json.Unmarshal(got["topic"], &tp); err != nil || tp != topic {
				t.Fatalf("topic %q != %q", tp, topic)
			}
		}
	}
}

func dsn(t *testing.T) string {
	t.Helper()
	d := os.Getenv("POSTGRES_DSN")
	if d == "" {
		if ciEnabled() {
			t.Fatal("POSTGRES_DSN not set in CI")
		}
		t.Skip("POSTGRES_DSN not set")
	}
	return d
}

func newBroker(t *testing.T, opts ...Option) *Broker {
	t.Helper()
	d := dsn(t)
	name := "t_" + newID()[:12]
	b := New(d, append([]Option{WithTable(name), WithChannel(name), WithReconnectDelay(300 * time.Millisecond)}, opts...)...)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = b.pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+b.tableSQL())
		b.Close()
	})
	return b
}

func TestConformance(t *testing.T) {
	dsn(t)
	pubsubtest.Run(t, func(t *testing.T) pubsub.Broker { return newBroker(t) })
}

func TestLazyStart(t *testing.T) {
	d := dsn(t)
	name := "t_" + newID()[:12]
	b := New(d, WithTable(name), WithChannel(name))
	defer func() {
		_, _ = b.pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+b.tableSQL())
		b.Close()
	}()
	ch := make(chan string, 1)
	cancel, err := b.Subscribe(context.Background(), "x", func(p []byte) { ch <- string(p) })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := b.Publish(context.Background(), "x", []byte("hi")); err != nil {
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
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(context.Background(), "x", nil); err == nil {
		t.Fatal("publish after close succeeded")
	}
}

func TestLargePayload(t *testing.T) {
	b := newBroker(t)
	big := []byte(strings.Repeat("0123456789abcdef", 4096*4)) // 256 KiB
	ch := make(chan []byte, 1)
	cancel, err := b.Subscribe(context.Background(), "big", func(p []byte) { ch <- p })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := b.Publish(context.Background(), "big", big); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if string(got) != string(big) {
			t.Fatalf("payload mismatch (%d bytes)", len(got))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
}

func TestReconnectCatchUp(t *testing.T) {
	b := newBroker(t, WithReconnectDelay(1500*time.Millisecond))
	ctx := context.Background()
	ch := make(chan string, 64)
	cancel, err := b.Subscribe(ctx, "r", func(p []byte) { ch <- string(p) })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := b.Publish(ctx, "r", []byte("0")); err != nil {
		t.Fatal(err)
	}
	if got := <-ch; got != "0" {
		t.Fatal(got)
	}

	// Kill the listener connection; the reconnect delay leaves a window in
	// which publishes only reach the table.
	tag, err := b.pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN%' AND query LIKE '%' || $1 || '%'`, b.channel)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("terminate listener: %v rows=%d", err, tag.RowsAffected())
	}
	for i := 1; i <= 5; i++ {
		if err := b.Publish(ctx, "r", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 5; i++ {
		select {
		case got := <-ch:
			if got != fmt.Sprint(i) {
				t.Fatalf("got %q want %d", got, i)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("missed event %d", i)
		}
	}
	select {
	case got := <-ch:
		t.Fatalf("duplicate %q", got)
	case <-time.After(300 * time.Millisecond):
	}
}

func ciEnabled() bool {
	ci := os.Getenv("CI")
	return strings.EqualFold(ci, "true") || ci == "1"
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
			if strings.Contains(fr.Function, ").Subscribe") {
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
	b := newBroker(t)
	for i := 0; i < 500; i++ {
		cancel, err := b.Subscribe(newFiringCtx(), "race", func([]byte) {})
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
				cancel, err := b.Subscribe(ctx, "race", func([]byte) {})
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
