# Multi-node

Running more than one app instance needs five things: sticky routing for Live sessions, a shared pub/sub backend, shared sessions and cache, a shared job queue, and a deploy check that tells you what a rollout does to open sessions. Each is a `fletch.With*` option; nothing else in the app changes.

## Sticky session routing

A Live session keeps its state in the memory of one node. Route every request of a session to that node:

- **Cookie affinity** (preferred): the load balancer sets its own affinity cookie on the first response and routes on it. It covers the page load, the WebSocket upgrade, and the SSE+POST fallback.
- **IP affinity**: works without cookie support but groups users behind one NAT onto one node. Use it only when cookie affinity is not available.

Affinity is a placement hint, not a correctness requirement. When a node dies or a session lands elsewhere, the client rejoins, the new node has no session for it, and a page that implements `Recover(*live.Ctx, live.Recovery) error` rebuilds its state from the client's last signals and form values. Pages without `Recover` mount fresh. Keep anything that must survive failover in `Recover` or in the database.

Bound memory per node with `live.WithMaxSessions`, `live.WithMaxDetached`, and `live.WithGrace`.

## SSE+POST fallback

Where a proxy blocks WebSocket upgrades, the client falls back to server-sent events for server frames and `POST` for client events. The stream itself is opened by a `POST` to the page with `Accept: text/event-stream`, and the join (signed session ID, signals, form values) is its JSON body, so none of it reaches URLs or access logs. `fletch.MountLive` registers the `POST` next to the page's `GET`. The fallback needs HTTP/2 or newer end to end: over HTTP/1.1 each browser allows about six connections per host, and one open SSE stream per tab uses them up. Turn on HTTP/2 at the load balancer, disable response buffering for the page path's `text/event-stream` responses, and use the same affinity rule for the `POST`s as for the page and WebSockets. An event `POST` that reaches a node without its stream gets `410` (W6011); the client then rejoins, so `Recover` applies here too.

## Distributed pub/sub

`fletch.WithPubSub(broker)` takes any `pubsub.Broker`. Without one the in-memory broker only reaches subscribers in the same process.

| | `pubsub/postgres` | `pubsub/nats` |
| --- | --- | --- |
| Needs | Postgres you already run | A NATS server with JetStream |
| Delivery | `NOTIFY` carries a pointer; the payload lives in a table | JetStream stream with per-topic subjects |
| Catch-up | A listener that reconnects reads the table from its last `seq`; a poll (default 30s) covers a missed notification | JetStream replay from the last sequence |
| Payload size | Not bound by the 8000-byte `NOTIFY` limit | Server `max_payload` |
| Best for | Small and medium fan-out, zero extra infrastructure | High fan-out, many topics, many nodes |

```go
broker := postgres.New(os.Getenv("DATABASE_URL"), // github.com/fletchhq/fletch/pubsub/postgres
	postgres.WithRetention(24*time.Hour))
app := fletch.New(fletch.WithPubSub(broker))
```

```go
broker := nats.New("nats://nats:4222", nats.WithStream("fletch"), nats.WithMaxAge(time.Hour))
```

The full broker reference, including SNS and Redis, is [pubsub.md](pubsub.md). Start with `pubsub/postgres`; move to `nats` when notification volume or node count makes Postgres the bottleneck. Both pass the same `pubsubtest` conformance suite, so the swap is one line.

## Shared sessions and cache

Auth sessions and cached values must not live in one node's memory:

```go
sessions := authredis.New(authredis.URL(os.Getenv("REDIS_URL")))
cache := cacheredis.New(cacheredis.URL(os.Getenv("REDIS_URL")))
app := fletch.New(fletch.WithSessions(sessions), fletch.WithCache(cache))
```

Both use a key prefix (default `fletch:`); give each app its own with `Prefix` when they share a Redis. Live session state is not stored there: it stays on the node that holds the session.

## Distributed jobs

`quiver/postgres` keeps jobs in Postgres, so every node can enqueue and work the same queue. Workers claim with `SELECT ... FOR UPDATE SKIP LOCKED` and wake through `LISTEN/NOTIFY`, so an idle node picks up a new job without waiting for its poll interval:

```go
d, err := postgres.New(db.Pool()) // db from nock/postgres, or any *pgxpool.Pool
app := fletch.New(fletch.WithQuiver(quiver.New(d, quiver.WithConcurrency(8))))
```

Tables are created on first use; `postgres.SchemaSQL()` returns the DDL for apps that keep it in their own migrations. Periodic schedules use the `quiver_schedules` lease table: each occurrence fires on exactly one worker and missed occurrences are skipped, so running a worker on every node is safe. `quiver.EnqueueTx` takes a `pgx.Tx`, a `*sql.Tx`, or a `*nock.Transaction`.

`quiver/sqs` runs jobs on Amazon SQS. SQS has no transactions, schedules, or job listing, so pair it with a database:

```go
d, err := sqs.New(sqsClient, map[string]string{"default": defaultURL, "mail": mailURL}, sqs.WithDeadLetter(dlqURL))
pg, err := postgres.New(pool)
q := quiver.New(d, quiver.WithOutbox(db.StdDB()), quiver.WithScheduleDriver(pg))
```

See the `quiver/sqs` package docs for what SQS cannot do (priorities, ordering, delays past 15 minutes, and unique jobs outside FIFO queues).

Handlers must be idempotent on every backend: a job runs again after a crash.

## Deploy gating with `fletch state plan`

A Live session lives only in the memory of the process that holds it. Restarting that process, or failing over to another node, drops the session: every open tab rejoins, the node that answers has no session for it, and it runs `Mount` and then `Recover` with the client's last signals and form values. That happens on every restart, whatever class the plan below reports. Nothing resumes across a restart; `Recover` and the database are what carry state over.

`fletch state plan` answers a different question: per Live component, is the new build's state and template compatible with the build in the recorded baseline? That tells you whether the state that `Recover` gets from the client still fits the page, and how large a change a rollout is for open tabs:

| Class | Meaning |
| --- | --- |
| `resume` | State shape and template unchanged. `Recover` gets client state from an identical page. |
| `rerender` | State shape unchanged, template changed. `Recover` gets compatible state; the user sees the new markup. |
| `remount` | State shape changed, or the component was added or removed. Recovered values may not fit the new state; without a `Recover` that handles the old shape, treat open sessions as reset. |

Inside one running process a reconnecting client also reports `resume` (missed frames replayed) or `rerender` (a fresh render of the same session). Those are runtime outcomes of a reconnect to the node that still holds the session; they never happen across a restart or failover.

State shape is the struct's field names, types, tags, and embedded types, hashed; comments, formatting, and method bodies do not count. The template hash comes from the fingerprints in the generated `_crest.go`, or from the normalized `.crest` source when none exists.

Record a baseline from the build that is live, and commit it:

```
fletch state plan --write-manifest        # writes .fletch/state-manifest.json
```

`.fletch/` is gitignored except this file: add `!.fletch/state-manifest.json` after the ignore line. Then gate the deploy in CI:

```
fletch gen && fletch state plan --fail-on-remount
```

```
state plan: 3 components: 1 resume, 1 rerender, 1 remount
  resume    pages.Counter  state and template unchanged
  rerender  pages.TaskBoard  template changed, state unchanged
  remount   pages.Profile  state shape changed
```

The command exits 1 when any component would remount. `--json` prints the same plan for scripts and agents, `--baseline <file>` compares against another manifest, and the `state_plan` tool returns it over `fletch inspect state_plan --json` or MCP. Without a baseline every component reports `remount` and the output says to write one. Remounts are not forbidden: they are a decision. Ship them in a quiet window, or give the page a `Recover` that accepts the old shape so the reset is invisible, then record a new baseline after the rollout.
