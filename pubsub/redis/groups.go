package redis

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	goredis "github.com/redis/go-redis/v9"
)

type pending struct {
	raw      *pubsub.RawMessage
	attempts int
	due      time.Time
	// touched is when this member last reset the entry's idle time.
	touched time.Time
}

type groupSub struct {
	b        *Broker
	ctx      context.Context
	key      string
	group    string
	consumer string
	fn       pubsub.Handler
	retries  map[string]*pending
}

// SubscribeGroup joins the consumer group on topic's stream. The group is
// created, at the end of the stream, by its first member.
func (b *Broker) SubscribeGroup(ctx context.Context, topic, group string, fn pubsub.Handler) (func(), error) {
	if err := b.usable(ctx); err != nil {
		return nil, err
	}
	if group == "" {
		return nil, errors.New("redis: empty consumer group")
	}
	g := &groupSub{b: b, key: b.stream(topic), group: group, consumer: pubsub.NewID(), fn: fn, retries: map[string]*pending{}}
	if err := g.ensureGroup(ctx); err != nil {
		return nil, err
	}
	sctx, stop := context.WithCancel(ctx)
	g.ctx = sctx
	sub := &subscription{stop: stop}
	if !b.register(sub) {
		stop()
		return nil, errors.New("redis: closed")
	}
	go func() {
		defer b.wg.Done()
		defer b.unregister(sub)
		defer stop()
		g.run()
	}()
	return stop, nil
}

func (g *groupSub) ensureGroup(ctx context.Context) error {
	err := g.b.client.XGroupCreateMkStream(ctx, g.key, g.group, "$").Err()
	if err != nil && !strings.HasPrefix(err.Error(), "BUSYGROUP") {
		return err
	}
	return nil
}

func (g *groupSub) bg() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(g.ctx), 5*time.Second)
}

func (g *groupSub) run() {
	defer g.leave()
	every := min(max(g.b.ackWait/2, 50*time.Millisecond), 5*time.Second)
	var lastClaim time.Time
	for g.ctx.Err() == nil {
		if time.Since(lastClaim) >= every {
			lastClaim = time.Now()
			g.claimStale()
		}
		g.runRetries()
		res, err := g.b.client.XReadGroup(g.ctx, &goredis.XReadGroupArgs{
			Group: g.group, Consumer: g.consumer, Streams: []string{g.key, ">"},
			Count: 16, Block: g.b.block,
		}).Result()
		if err != nil {
			if g.ctx.Err() != nil || errors.Is(err, goredis.Nil) {
				continue
			}
			if strings.Contains(err.Error(), "NOGROUP") {
				if e := g.ensureGroup(g.ctx); e == nil {
					continue
				}
			}
			slog.Warn("pubsub.redis: read group", "stream", g.key, "group", g.group, "error", err)
			select {
			case <-g.ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		for _, st := range res {
			for _, m := range st.Messages {
				if g.ctx.Err() != nil {
					return
				}
				g.deliver(m, 1)
			}
		}
	}
}

func (g *groupSub) message(m goredis.XMessage) *pubsub.RawMessage {
	data, _ := m.Values[streamField].(string)
	raw, err := decode([]byte(data))
	if err != nil {
		slog.Warn("pubsub.redis: undecodable stream entry", "stream", g.key, "id", m.ID, "error", err)
		g.ack(m.ID)
		return nil
	}
	raw.Group = g.group
	return raw
}

func (g *groupSub) ack(id string) {
	ctx, cancel := g.bg()
	defer cancel()
	if err := g.b.client.XAck(ctx, g.key, g.group, id).Err(); err != nil {
		slog.Warn("pubsub.redis: ack", "stream", g.key, "id", id, "error", err)
	}
}

// deliver runs the handler for stream entry m, which has been delivered
// attempt times including this one. It acknowledges on success and
// schedules a retry on error.
func (g *groupSub) deliver(m goredis.XMessage, attempt int) {
	raw := g.message(m)
	if raw == nil {
		return
	}
	g.handle(m.ID, raw, attempt)
}

func (g *groupSub) handle(id string, raw *pubsub.RawMessage, attempt int) {
	if g.ctx.Err() != nil {
		return
	}
	err := g.fn(g.ctx, raw.Clone())
	if err == nil {
		delete(g.retries, id)
		g.ack(id)
		return
	}
	if attempt >= g.b.maxAttempts {
		slog.Error("pubsub.redis: dropping message after max attempts", "topic", raw.Topic, "id", raw.ID, "group", g.group, "attempts", attempt, "error", err)
		delete(g.retries, id)
		g.ack(id)
		return
	}
	slog.Warn("pubsub.redis: handler error, will retry", "topic", raw.Topic, "id", raw.ID, "group", g.group, "attempt", attempt, "error", err)
	ctx, cancel := g.bg()
	defer cancel()
	// Resets the entry's idle time so other members do not claim a message this member is retrying.
	_ = g.b.client.XClaimJustID(ctx, &goredis.XClaimArgs{Stream: g.key, Group: g.group, Consumer: g.consumer, MinIdle: 0, Messages: []string{id}}).Err()
	now := time.Now()
	g.retries[id] = &pending{raw: raw, attempts: attempt, due: now.Add(backoff(g.b.retryDelay, attempt)), touched: now}
}

// stillOwned re-claims a retry's entry before it runs again, and reports
// false when another member has claimed or acknowledged it meanwhile.
// Another member can claim only after the ack wait of idle time, and its
// claim resets the idle time, so an entry idle for less than ours minus
// half the ack wait has been touched by someone else; an acknowledged
// entry is not pending and XCLAIM skips it.
func (g *groupSub) stillOwned(id string, p *pending) (owned, ok bool) {
	ctx, cancel := g.bg()
	defer cancel()
	minIdle := max(time.Since(p.touched)-g.b.ackWait/2, 0)
	ids, err := g.b.client.XClaimJustID(ctx, &goredis.XClaimArgs{Stream: g.key, Group: g.group, Consumer: g.consumer, MinIdle: minIdle, Messages: []string{id}}).Result()
	if err != nil {
		slog.Warn("pubsub.redis: reclaim before retry", "stream", g.key, "id", id, "error", err)
		return false, false
	}
	return len(ids) == 1, true
}

func (g *groupSub) runRetries() {
	now := time.Now()
	for id, p := range g.retries {
		if g.ctx.Err() != nil {
			return
		}
		if p.due.After(now) {
			continue
		}
		owned, ok := g.stillOwned(id, p)
		if !ok {
			continue
		}
		if !owned {
			delete(g.retries, id)
			continue
		}
		g.handle(id, p.raw, p.attempts+1)
	}
}

// claimStale takes over entries that another member read and never
// acknowledged for the ack wait, such as after it crashed.
func (g *groupSub) claimStale() {
	ctx, cancel := g.bg()
	defer cancel()
	list, err := g.b.client.XPendingExt(ctx, &goredis.XPendingExtArgs{
		Stream: g.key, Group: g.group, Idle: g.b.ackWait, Start: "-", End: "+", Count: 32,
	}).Result()
	if err != nil {
		return
	}
	for _, p := range list {
		if p.Consumer == g.consumer {
			continue
		}
		msgs, err := g.b.client.XClaim(ctx, &goredis.XClaimArgs{
			Stream: g.key, Group: g.group, Consumer: g.consumer, MinIdle: g.b.ackWait, Messages: []string{p.ID},
		}).Result()
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if g.ctx.Err() != nil {
				return
			}
			g.deliver(m, int(p.RetryCount)+1)
		}
	}
}

// leave removes this member from the group unless it still owns
// unacknowledged messages, which other members then claim.
func (g *groupSub) leave() {
	if len(g.retries) > 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(g.ctx), 2*time.Second)
	defer cancel()
	own, err := g.b.client.XPendingExt(ctx, &goredis.XPendingExtArgs{
		Stream: g.key, Group: g.group, Start: "-", End: "+", Count: 1, Consumer: g.consumer,
	}).Result()
	if err != nil || len(own) > 0 {
		return
	}
	_ = g.b.client.XGroupDelConsumer(ctx, g.key, g.group, g.consumer).Err()
}
