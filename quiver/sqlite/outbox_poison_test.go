package sqlite_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

// poisonDriver refuses any enqueue that includes a job with Meta n=poison
// and records the jobs it stored.
type poisonDriver struct {
	noTx
	mu     sync.Mutex
	stored []string
}

func (p *poisonDriver) check(jobs ...*quiver.RawJob) error {
	for _, j := range jobs {
		if j.Meta["n"] == "poison" {
			return errors.New("driver rejects this job")
		}
	}
	p.mu.Lock()
	for _, j := range jobs {
		p.stored = append(p.stored, j.Meta["n"])
	}
	p.mu.Unlock()
	return nil
}

func (p *poisonDriver) Enqueue(ctx context.Context, j *quiver.RawJob) error {
	if err := p.check(j); err != nil {
		return err
	}
	return p.noTx.Enqueue(ctx, j)
}

func (p *poisonDriver) EnqueueBatch(ctx context.Context, jobs []*quiver.RawJob) error {
	if err := p.check(jobs...); err != nil {
		return err
	}
	return p.noTx.EnqueueBatch(ctx, jobs)
}

func (p *poisonDriver) storedJobs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.stored)
}

func TestOutboxPoisonRowsDoNotBlockLaterJobs(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	// A table made before attempts and dead-lettering existed.
	if _, err := db.Exec(`CREATE TABLE quiver_outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, job TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quiver_outbox (job) VALUES ('{not json')`); err != nil {
		t.Fatal(err)
	}
	d := &poisonDriver{noTx: noTx{quiver.NewMemoryDriver()}}
	clk := quivertest.NewVirtualClock(quivertest.Start)
	q := quiver.New(d, quiver.WithOutbox(db), quiver.WithClock(clk.Now))
	q.HandleRaw("k", func(context.Context, *quiver.RawJob) error { return nil })
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "poison", "b"} {
		if _, err := q.EnqueueRawTx(ctx, tx, quiver.EnqueueItem{Kind: "k", Options: quiver.EnqueueOptions{Meta: map[string]string{"n": n}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for i := 1; i < 10; i++ {
		if _, err := q.RunDue(ctx); err == nil {
			t.Fatalf("relay %d: no error while the poison row is retried", i)
		}
		if got := d.storedJobs(); !slices.Equal(got, []string{"a"}) {
			t.Fatalf("after relay %d stored %v, want [a]", i, got)
		}
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatalf("relay 10: %v", err)
	}
	if got := d.storedJobs(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("stored %v", got)
	}
	var live, dead int
	if err := db.QueryRow(`SELECT COUNT(*) FROM quiver_outbox WHERE dead_lettered_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM quiver_outbox WHERE dead_lettered_at IS NOT NULL AND last_error <> ''`).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if live != 0 || dead != 2 {
		t.Fatalf("live = %d, dead-lettered = %d; want 0 and 2", live, dead)
	}
}
