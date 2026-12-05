package pgnotify

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/jackc/pgx/v5"
)

func TestWrapperBuildsAPostgresBroker(t *testing.T) {
	b := New("postgres://u:hunter2@203.0.113.1:1/db", WithTable("legacy"), WithChannel("legacy"),
		WithRetention(time.Hour), WithReconnectDelay(time.Second), WithPollInterval(time.Second))
	d := b.Describe()
	if d.Provider != "pubsub.postgres" || d.Settings["table"] != "legacy" || d.Settings["dsn"] != pubsub.Redacted {
		t.Fatalf("%+v", d)
	}
	var _ pubsub.GroupDriver = b
}

func TestWrapperDelivers(t *testing.T) {
	dsn := os.Getenv("FLETCH_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	}
	name := "t_" + pubsub.NewID()[:12]
	b := New(dsn, WithTable(name), WithChannel(name))
	defer b.Close()
	ch := make(chan string, 1)
	cancel, err := b.Subscribe(context.Background(), "x", func(_ context.Context, m *pubsub.RawMessage) error {
		ch <- string(m.Payload)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.PublishRaw(context.Background(), b, "x", []byte("hi")); err != nil {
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
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	for _, tbl := range []string{name + "_deliveries", name + "_groups", name} {
		_, _ = conn.Exec(context.Background(), "DROP TABLE IF EXISTS "+pgx.Identifier{tbl}.Sanitize())
	}
}
