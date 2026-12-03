package sns_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

// poisonBroker refuses every message whose payload is "poison".
type poisonBroker struct {
	pubsub.Broker
	mu  sync.Mutex
	got []string
}

func (p *poisonBroker) Publish(ctx context.Context, msg *pubsub.RawMessage) error {
	if string(msg.Payload) == "poison" {
		return errors.New("broker rejects this message")
	}
	p.mu.Lock()
	p.got = append(p.got, string(msg.Payload))
	p.mu.Unlock()
	return p.Broker.Publish(ctx, msg)
}

func (p *poisonBroker) published() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

func TestOutboxPoisonRowsDoNotBlockLaterRows(t *testing.T) {
	db := openSQLite(t)
	ctx := context.Background()
	// A table made before attempts and dead-lettering existed.
	if _, err := db.Exec(`CREATE TABLE fletch_pubsub_outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, message TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	rows := []string{`{not json`}
	for i, p := range []string{"a", "poison", "b"} {
		raw, err := json.Marshal(&pubsub.RawMessage{ID: string(rune('1' + i)), Topic: "t", Payload: []byte(p), PublishedAt: time.Unix(1, 0)})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, string(raw))
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO fletch_pubsub_outbox (message) VALUES (?)`, r); err != nil {
			t.Fatal(err)
		}
	}
	broker := &poisonBroker{Broker: pubsub.Memory()}
	bus := pubsub.NewBus(broker, pubsub.WithOutbox(db, pubsub.WithOutboxInterval(time.Hour)))
	defer bus.Close()

	for i := 1; i < 10; i++ {
		if _, err := bus.RelayOutbox(ctx); err == nil {
			t.Fatalf("relay %d: no error while the poison row is retried", i)
		}
		if got := broker.published(); !slices.Equal(got, []string{"a"}) {
			t.Fatalf("after relay %d published %v, want [a]", i, got)
		}
	}
	if n, err := bus.RelayOutbox(ctx); err != nil || n != 1 {
		t.Fatalf("relay 10 = %d, %v; want the poison row dead-lettered and b published", n, err)
	}
	if got := broker.published(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("published %v", got)
	}
	var live, dead int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fletch_pubsub_outbox WHERE dead_lettered_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM fletch_pubsub_outbox WHERE dead_lettered_at IS NOT NULL AND last_error <> ''`).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if live != 0 || dead != 2 {
		t.Fatalf("live = %d, dead-lettered = %d; want 0 and 2", live, dead)
	}
	if n, err := bus.RelayOutbox(ctx); err != nil || n != 0 {
		t.Fatalf("relay after dead-lettering = %d, %v", n, err)
	}
}
