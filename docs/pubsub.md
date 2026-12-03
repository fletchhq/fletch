# PubSub v2

`github.com/fletchhq/fletch/pubsub` is Fletch's in-app message bus. It is stdlib-only and works without Fletch; each distributed backend is a module of its own. In an app, `a.PubSub()` is always a `*pubsub.Bus` around the broker you chose.

| Module | Transport | Groups | Patterns | `PublishTx` |
|---|---|---|---|---|
| `pubsub` (`pubsub.Memory()`) | In process | yes | yes | with `WithOutbox` |
| `pubsub/postgres` | Postgres 14+ table, `LISTEN/NOTIFY` pointers, catch-up by sequence number | yes | yes | native: `pgx.Tx`, `*sql.Tx`, `*nock.Transaction` |
| `pubsub/nats` | NATS JetStream | durable queue consumers | native `*` and `>` | with `WithOutbox` |
| `pubsub/sns` | Amazon SNS, SQS queues, HTTPS webhook | one SQS queue per group | no | with `WithOutbox` |
| `pubsub/redis` | Redis Pub/Sub and Streams | Streams consumer groups | `PSUBSCRIBE` | with `WithOutbox` |
| `pubsub/pgnotify` | Deprecated alias of `pubsub/postgres` | | | |

## Topics and messages

A topic names a channel and fixes its payload type. Payloads travel as JSON.

```go
type OrderCreated struct{ ID int64 }

var Created = pubsub.NewTopic[OrderCreated]("orders.created")

err := pubsub.Publish(ctx, a.PubSub(), Created, OrderCreated{ID: 7},
	pubsub.WithMeta("tenant", "acme"))

cancel, err := pubsub.Subscribe(ctx, a.PubSub(), Created,
	func(ctx context.Context, m *pubsub.Message[OrderCreated]) error {
		// m.Data, m.ID, m.Topic, m.Meta, m.PublishedAt, m.Trace, m.Group
		return nil
	})
defer cancel()
```

`Subscribe` returns after the subscription is live: a message published afterwards reaches it. `cancel` is safe to call twice and from inside the handler. A canceled `ctx` also ends the subscription.

Publish options: `WithMeta`, `WithID`, `WithTrace`, `WithGroupID` and `WithDedupID` (FIFO hints for SNS and NATS). `pubsub.PublishRaw` and `pubsub.SubscribeRaw` take bytes and a `*pubsub.RawMessage` instead.

## Broadcast and consumer groups

A **broadcast** subscription sees every message published after it starts, on every replica. Use it for Live pages and cache invalidation. A handler error is reported, not retried.

A **consumer group** shares the messages among its members, so each message goes to one member of each group at a time, wherever it runs. Use it for domain events such as "send the receipt". A handler that returns an error has the message redelivered after a backoff; returning nil acknowledges it.

```go
pubsub.Subscribe(ctx, a.PubSub(), Created, sendReceipt, pubsub.WithGroup("billing"))
pubsub.Subscribe(ctx, a.PubSub(), Created, indexOrder, pubsub.WithGroup("search"))
```

Each group gets every message at least once; two members named `billing` split them. A message can reach a group more than once, for example after a member crashes before acknowledging it or a handler outlives the visibility timeout, so handlers must be idempotent. A group exists from its first subscription and receives messages committed after that, including ones from a transaction that was already open. Groups need a broker with the `groups` capability; otherwise `Subscribe` returns `pubsub.ErrUnsupported`.

## Wildcard patterns

```go
pubsub.SubscribePattern(ctx, a.PubSub(), "orders.*", fn)  // orders.created, not orders.eu.created
pubsub.SubscribePattern(ctx, a.PubSub(), "orders.>", fn)  // orders.created and orders.eu.created
```

Topics are split on `.`. `*` stands for exactly one segment and a final `>` for one or more. Every backend applies `pubsub.MatchPattern`, so the meaning is the same everywhere. Pattern subscriptions are broadcast; combining them with `WithGroup` returns `ErrUnsupported`. `pubsub.ValidatePattern` checks a pattern.

## Publishing in a transaction

`PublishTx` makes the message exist only if the transaction commits.

```go
tx, _ := db.BeginTx(ctx, nil)                  // *sql.Tx, *nock.Transaction, or pgx.Tx
_ = insertOrder(ctx, tx, o)
_ = pubsub.PublishTx(ctx, a.PubSub(), tx, Created, OrderCreated{ID: o.ID})
_ = tx.Commit()
```

`pubsub/postgres` writes the message in the transaction itself. For any other broker, give the Bus an outbox: `pubsub.NewBus(broker, pubsub.WithOutbox(db))`. `PublishTx` then stores the message in an outbox table inside the transaction, and a relay publishes it to the broker after commit, at least once. Create the table with `pubsub.OutboxSchemaSQL(dialect)` or let the Bus create it inside your transaction on first use (on Postgres under a transaction-scoped advisory lock, so concurrent first uses and a one-connection pool are safe; a rollback undoes it and the next `PublishTx` creates it again). The relay runs while the Bus is started (an App starts it in `Start`); `Bus.RelayOutbox(ctx)` runs one pass. A row that cannot be decoded, or that fails to publish on `pubsub.WithOutboxMaxAttempts` relays in a row (default 10), is dead-lettered: it stays in the table with `dead_lettered_at` and `last_error` set, is logged at error level, and no longer holds up the rows behind it. Clear `dead_lettered_at` to retry it. `PublishTx` returns `pubsub.ErrNoTx` when neither path takes the transaction.

## Middleware, tracing, and decode errors

```go
bus := pubsub.NewBus(broker,
	pubsub.Use(pubsub.Recover(), pubsub.Logger(slog.Default())),
	pubsub.WithTraceInjector(func(ctx context.Context) string { return currentTraceparent(ctx) }),
	pubsub.WithTraceExtractor(func(ctx context.Context, trace string) context.Context { return startChildSpan(ctx, trace) }),
)
app := fletch.New(fletch.WithPubSub(bus))
```

- `Recover` turns a handler panic into an error with the stack, so the delivery goroutine survives and a group redelivers.
- `Logger` logs each delivery: debug on success, error on failure.
- `pubsub.WithMiddleware(...)` wraps one subscription; `pubsub.Use` wraps every one.
- The trace context rides in `Message.Trace` and `pubsub.TraceFromContext(ctx)`. Without an injector a publisher's trace comes from `pubsub.ContextWithTrace`.
- A message that does not decode as the subscription's type is never dropped silently. It is logged, or passed to `pubsub.WithOnDecodeError(func(ctx, raw, err))`, and counts as handled, because redelivering it cannot succeed.

## Live and TypedTopic

`pubsub.Bind(broker, topic)` returns a `TypedTopic[T]` whose `Publish(ctx, T)` and `Subscribe(ctx, func(T))` have the shape Live's pub/sub source expects, without Live importing `pubsub`. `Watch` hands you the envelope too.

## Backends

### Memory

`pubsub.Memory()` is the default: in process, ordered per subscriber, with groups and patterns. `WithGroupRetry(maxAttempts, delay)` sets the redelivery policy of its groups. Nothing outlives the process.

### Postgres

```go
b := postgres.New(pool)               // a DSN string or *pgxpool.Pool
bus := pubsub.NewBus(b)
```

Messages go into a backing table; `NOTIFY` carries a pointer, so payloads are not limited to 8000 bytes, and a listener that was disconnected catches up from the table by sequence number. Groups claim a deliveries table with `FOR UPDATE SKIP LOCKED`. Options: `WithTable`, `WithChannel`, `WithRetention`, `WithPollInterval`, `WithMaxAttempts`, `WithRetryDelay`, `WithVisibilityTimeout`. `SchemaSQL()` returns the DDL; `Prune` and `DeleteGroup` do maintenance. The DSN is never reported.

### NATS JetStream

```go
b := nats.New("nats://localhost:4222", nats.WithStream("APP"), nats.WithSubjectPrefix("app.events"))
```

Topics map to subjects under a prefix inside one stream, one token per `.` segment, so `*` and `>` are NATS's own. A broadcast subscriber has an ordered ephemeral consumer; a group is a durable consumer with explicit acks and a backoff on `Nak`. Options: `WithMaxAge`, `WithMemoryStorage`, `WithNATSOptions` (credentials, TLS), `WithMaxAttempts`, `WithRetryDelay`, `WithAckWait`.

### Amazon SNS

```go
b := sns.New(snsClient,
	sns.WithTopicARNs(map[string]string{"orders.created": "arn:aws:sns:us-east-1:123:orders-created"}),
	sns.WithSQS(sqsClient),
	sns.WithGroupQueues(map[string]string{"billing": billingQueueURL}))
```

Publish calls `sns:Publish` with the envelope in one `fletch` message attribute and the metadata as string attributes, so SNS filter policies can match them. It sets `Subject` to a SHA-256 digest of those attributes (`fletch-attrs:...`). FIFO topics take `WithGroupID` and `WithDedupID`. Messages come back two ways:

- **SNS to SQS fan-out** for consumer groups: one queue per group (`WithGroupQueues`, or `WithQueueResolver`), subscribed to the topic. Members long-poll, delete a message when the handler succeeds, and otherwise let it reappear after a backoff, so the queue's redrive policy moves poison messages to its dead-letter queue.
- **HTTPS webhook** for broadcast subscriptions: mount `b.WebhookHandler()` on a route SNS can reach. It verifies the AWS signature of every request and confirms subscriptions itself unless `WithAutoConfirm(false)`. The signing certificate must come from `https://sns.<region>.amazonaws.com/<name>.pem` (other domains with `WithCertDomains`) and chain to a trusted root (the system roots, or `WithWebhookRoots`); the subscription URL must be a `ConfirmSubscription` call on the same kind of host, and no request follows redirects. SNS does not sign message attributes, so the webhook uses them, envelope included, only when they match the digest in the signed `Subject`, as on messages this broker published. Otherwise the message has only signed fields: an empty `Meta`, no `Trace`, the SNS `MessageId` and `Timestamp`, and the body as sent.

SNS has no transactions: wrap the broker in a Bus with `WithOutbox`.

### Redis

```go
b := redis.New("redis://localhost:6379/0", redis.WithPrefix("myapp:"))
defer b.Close()
bus := pubsub.NewBus(b)
```

- **Broadcast** is Redis Pub/Sub: `PUBLISH` on `<prefix>t:<topic>` with the whole envelope as JSON, `SUBSCRIBE` to it.
- **Patterns** use `PSUBSCRIBE` with `*` and `>` turned into a Redis glob, then every message is checked with `pubsub.MatchPattern`, because a Redis `*` also matches dots.
- **Groups** are Redis Streams. `Publish` also appends the message to the capped stream `<prefix>s:<topic>` (`XADD ... MAXLEN ~`). Members call `XREADGROUP`, and `XACK` when the handler returns nil. After an error the member retries with exponential backoff; a message that a member read and never acknowledged, such as after a crash, is claimed by another member after the ack wait. A message that fails `MaxAttempts` times is dropped with an error log.

Options: `WithPrefix`, `WithMaxLen` (stream cap, default 10000), `WithRetryDelay` (1s), `WithMaxAttempts` (10), `WithAckWait` (30s), `WithClient` (a cluster or sentinel client), `WithRedisOptions`. Redis Pub/Sub delivers to connected subscribers only, so a broadcast subscriber that is offline misses messages; groups do not. The URL's credentials are never reported.

## Capabilities and inspection

`pubsub.Capabilities(b)` lists `groups`, `patterns`, `tx`, and `outbox`, as far as the broker under a Bus (and its outbox) can honour them. `fletch ax inspect` reports the PubSub subsystem with its provider, redacted settings, capabilities, and the topics, patterns, and consumer groups the app has subscribed to.

## Observing the bus

`bus.Observe(func(pubsub.EventRecord))` calls you for every publish, delivery, decode error, subscription, and unsubscription, with topic, group, ID, payload copy, metadata, trace, duration, error, and subscriber count. It runs on the publishing or delivering goroutine and must not block. `bus.Subscriptions()` lists live subscriptions. The dev dashboard is built on both.

## Dev dashboard: Events

The Events panel of the [dev dashboard](dev-dashboard.md) shows the Bus live:

- The provider, capability badges, and the active subscriptions.
- The last 500 events, newest first: time, kind, topic or pattern, delivery (`broadcast` or `group:<name>`), message ID, subscriber count, latency, and an error badge. Filter by kind (all, publish, deliver, decode errors, errors) and by text.
- A drawer per event with the pretty-printed JSON payload (cut at 64 KiB), metadata, trace ID, and the handler or decode error.
- **Publish test event**: a topic (with a list of known topics), a JSON payload, and optional metadata. It publishes through the app's own Bus, so the app's subscribers run.
- Pause, resume, and clear.

The API is `GET /api/pubsub` (`?topic=`, `?kind=`, `?q=`), the server-sent stream `GET /api/pubsub/stream`, and `POST /api/pubsub/publish` and `POST /api/pubsub/clear`, which carry the dashboard's CSRF token and same-origin checks like every other mutation.

## Testing a broker

`pubsubtest.RunDriverSuite(t, newBroker)` is the conformance suite: fan-out, ordering, cancel, envelope round trip, decode errors, and, when the broker reports them, groups (competing consumers, redelivery), patterns, and transactions (`pubsubtest.WithTx`). `newBroker` returns a started broker with isolated state.
