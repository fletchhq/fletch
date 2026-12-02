# Multi-node

Running more than one app instance needs five things: sticky routing for Live sessions, a shared pub/sub backend, shared sessions and cache, a shared job queue, and a deploy check that tells you what a rollout does to open sessions. Each is a `fletch.With*` option; nothing else in the app changes.

## Sticky session routing

A Live session keeps its state in the memory of one node. Route every request of a session to that node:

- **Cookie affinity** (preferred): the load balancer sets its own affinity cookie on the first response and routes on it. It covers the page load, the WebSocket upgrade, and the SSE+POST fallback.
- **IP affinity**: works without cookie support but groups users behind one NAT onto one node. Use it only when cookie affinity is not available.

Affinity is a placement hint, not a correctness requirement. When a node dies or a session lands elsewhere, the client rejoins, the new node has no session for it, and a page that implements `Recover(*live.Ctx, live.Recovery) error` rebuilds its state from the client's last signals and form values. Pages without `Recover` mount fresh. Keep anything that must survive failover in `Recover` or in the database.

Bound memory per node with `live.WithMaxSessions`, `live.WithMaxDetached`, and `live.WithGrace`.

## SSE+POST fallback

Where a proxy blocks WebSocket upgrades, the client falls back to server-sent events for server frames and `POST` for client events. The fallback needs HTTP/2 or newer end to end: over HTTP/1.1 each browser allows about six connections per host, and one open SSE stream per tab uses them up. Turn on HTTP/2 at the load balancer, disable response buffering for the event stream path, and use the same affinity rule as for WebSockets. A POST that reaches the wrong node is answered like a rejoin, so `Recover` applies here too.

## Distributed pub/sub

`fletch.WithPubSub(broker)` takes any `pubsub.Broker`. Without one the in-memory broker only reaches subscribers in the same process.

| | `pubsub/pgnotify` | `pubsub/nats` |
| --- | --- | --- |
| Needs | Postgres you already run | A NATS server with JetStream |
| Delivery | `NOTIFY` carries a pointer; the payload lives in a table | JetStream stream with per-topic subjects |
| Catch-up | A listener that reconnects reads the table from its last `seq`; a poll (default 30s) covers a missed notification | JetStream replay from the last sequence |
| Payload size | Not bound by the 8000-byte `NOTIFY` limit | Server `max_payload` |
| Best for | Small and medium fan-out, zero extra infrastructure | High fan-out, many topics, many nodes |

```go
broker := pgnotify.New(os.Getenv("DATABASE_URL"),
	pgnotify.WithRetention(24*time.Hour))
app := fletch.New(fletch.WithPubSub(broker))
```

```go
broker := nats.New("nats://nats:4222", nats.WithStream("fletch"), nats.WithMaxAge(time.Hour))
```

Start with `pgnotify`; move to `nats` when notification volume or node count makes Postgres the bottleneck. Both pass the same `pubsubtest` conformance suite, so the swap is one line.

## Shared sessions and cache

Auth sessions and cached values must not live in one node's memory:

```go
sessions := authredis.New(authredis.URL(os.Getenv("REDIS_URL")))
cache := cacheredis.New(cacheredis.URL(os.Getenv("REDIS_URL")))
app := fletch.New(fletch.WithSessions(sessions), fletch.WithCache(cache))
```

Both use a key prefix (default `fletch:`); give each app its own with `Prefix` when they share a Redis. Live session state is not stored there: it stays on the node that holds the session.

## Distributed jobs

`quiver/river` keeps jobs in Postgres 17 as River jobs, so every node can enqueue and work the same queue:

```go
q, err := river.Open(os.Getenv("DATABASE_URL"),
	river.WithQuiverOptions(quiver.WithConcurrency(8)))
app := fletch.New(fletch.WithQuiver(q))
```

Periodic schedules (`quiver.Every`) use the `quiver_schedules` lease table: each occurrence fires on exactly one worker and missed occurrences are skipped, so running a worker on every node is safe. Differences from `quiver/goqite` (R17):

- Payloads are stored as `jsonb`; valid JSON comes back equal but re-formatted, other payloads come back byte for byte.
- Job IDs are River's decimal ids, not random hex.
- A running job is `running`, a waiting retry is `retryable`, a buried job is `discarded`. Acked jobs are deleted.
- The quiver engine, not River's producer, claims jobs. Never start River workers on the quiver queue; use another River queue for River-native work.
- `QueuePause` is not honoured by the engine.

Handlers must be idempotent on either backend: a job runs again after a crash.

## Deploy gating with `fletch state plan`

A rollout restarts nodes, and open sessions move to a new build. `fletch state plan` tells you, per Live component, what happens to them:

| Class | Meaning |
| --- | --- |
| `resume` | State shape and template unchanged. Sessions continue. |
| `rerender` | State shape unchanged, template changed. Sessions re-render their slots in place and keep their state. |
| `remount` | State shape changed, or the component was added or removed. Sessions mount again (through `Recover` when the page has it). |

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

The command exits 1 when any component would remount. `--json` prints the same plan for scripts and agents, `--baseline <file>` compares against another manifest, and the `state_plan` tool returns it over `fletch inspect state_plan --json` or MCP. Without a baseline every component reports `remount` and the output says to write one. Remounts are not forbidden: they are a decision. Ship them in a quiet window, or give the page a `Recover` so the reset is invisible, then record a new baseline after the rollout.
