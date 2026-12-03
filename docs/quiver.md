# Quiver v2

Quiver is Fletch's job queue and works without Fletch: `github.com/fletchhq/fletch/quiver` is stdlib-only, and each storage backend is a module of its own. This page is the reference; [jobs-and-schedule.md](jobs-and-schedule.md) is the short app-level guide.

| Module | Storage | Notes |
|---|---|---|
| `quiver` | Memory (`quiver.Memory()`) | Tests and single-process development. No other process sees its jobs. |
| `quiver/sqlite` | SQLite, pure Go (`modernc.org/sqlite`, `CGO_ENABLED=0`) | The default of an app with a SQLite database. |
| `quiver/postgres` | Postgres 14+ over `pgxpool` | `FOR UPDATE SKIP LOCKED` claims, `LISTEN/NOTIFY` wakeups, native `EnqueueTx`. |
| `quiver/sqs` | Amazon SQS (`aws-sdk-go-v2`) | Long polling, visibility-timeout heartbeats, FIFO unique keys, DLQ; pair it with `WithOutbox` for transactional enqueues. |
| `quiver/goqite` | Deprecated | Delegates to `quiver/sqlite`; use that instead. |

River is not supported: its driver module was removed in v1.5.

## Standalone

```go
db, _ := sql.Open("sqlite", "file:jobs.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
q := sqlite.New(db, quiver.WithConcurrency(8))          // quiver/sqlite
// q, _ := postgres.NewQueue(pool, nil, quiver.WithConcurrency(8))  // quiver/postgres

quiver.Handle(q, func(ctx context.Context, job *quiver.Job[SendDigest]) error { ... })
quiver.Enqueue(ctx, q, SendDigest{UserID: 7})
q.Run(ctx) // blocks until ctx is done, then waits for running handlers
```

Tables are created on first use. To own them in your migrations, run `sqlite.SchemaSQL()` or `postgres.SchemaSQL()` and call the driver's `Migrate`, or pass `postgres.WithoutAutoMigrate()`. `quiver/sqlite` takes the `*sql.DB` you give it and registers no driver itself.

In a Fletch app the queue is already built: with `fletch.WithDB` on SQLite the default is `quiver/sqlite`; give `fletch.WithQuiver(q)` any other.

## Jobs

A job type is a struct with `Kind() string`. Optional `Defaults() quiver.JobDefaults` sets `Queue`, `Priority` (1 runs first, default 2), `MaxAttempts`, `Timeout`, `Backoff`, `UniqueKey`, and `UniqueFor`; options to `Enqueue` override them.

```go
type SendDigest struct{ UserID int64 }

func (SendDigest) Kind() string { return "send_digest" }
func (SendDigest) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{Queue: "mail", Priority: 2, MaxAttempts: 5, Timeout: time.Minute}
}
```

`fletch make job <module> <name>` writes this shape and registers the handler.

Handlers are `func(ctx, *quiver.Job[T]) error` with `quiver.Handle`, or a struct with `Work(ctx, *quiver.Job[T]) error` with `quiver.HandleWorker`. The `*quiver.Job[T]` carries `Args`, `ID`, `Queue`, `Attempt`, `MaxAttempts`, `Tags`, and `Meta`.

| Handler returns | Effect |
|---|---|
| `nil` | Completed. |
| an error, or a panic | Retried with backoff until `MaxAttempts`, then failed. |
| `quiver.Discard(err)` | Failed now; remaining attempts are not used. |
| `quiver.Snooze(d)` | Runs again after `d`; the attempt does not count. |

Handlers must be idempotent: delivery is at-least-once.

## Enqueueing

```go
id, err := quiver.Enqueue(ctx, q, SendDigest{UserID: 7},
	quiver.OnQueue("mail"), quiver.In(time.Hour), quiver.Tags("digest"), quiver.Meta("tenant", "acme"),
	quiver.Unique("digest:7", quiver.UniqueFor(24*time.Hour)))
```

- `Unique(key)` returns the live job's ID while a job with that key is pending or running; `UniqueFor(d)` keeps the key for `d` after the job completes, counted from completion, not from the enqueue.
- `quiver.EnqueueTx(ctx, q, tx, args)` joins a transaction: a `*nock.Transaction`, a `*sql.Tx`, or on `quiver/postgres` a `pgx.Tx`. The job exists only if the transaction commits.
- `quiver.EnqueueMany(ctx, q, quiver.NewEnqueueItem(a), quiver.NewEnqueueItem(b))` stores a batch in one round trip (`SendMessageBatch` on SQS).
- A driver without transactions, such as SQS, gets `EnqueueTx` from `quiver.WithOutbox(db)`: jobs are written to a `quiver_outbox` table in your transaction and relayed to the driver after commit. A row that cannot be decoded, or that fails to store on 10 relays, is dead-lettered (`dead_lettered_at`, `last_error`) and logged at error level so later jobs keep flowing.

## Queues, heartbeats, retention

```go
q := sqlite.New(db,
	quiver.Queues(quiver.QueueConfig{Name: "critical", Concurrency: 4}, quiver.QueueConfig{Name: "bulk", Concurrency: 1}),
	quiver.WithVisibilityTimeout(30*time.Second), quiver.WithHeartbeat(10*time.Second),
	quiver.WithRetention(72*time.Hour))
```

Each queue is a lane with its own workers, so a flood of `bulk` jobs cannot starve `critical`. A running job's lease is renewed every heartbeat (default a third of the visibility timeout), so a slow job is not delivered twice; a worker that lost its lease cannot ack the job. Finished jobs are pruned after `WithRetention` (default 24h).

## Middleware and tracing

`quiver.Use(quiver.Recover(), quiver.Logger(slog.Default()))` wraps every handler; write your own as a `quiver.Middleware`. Tracing and metrics are an observer: `quiver.WithObserver(provider.QuiverObserver())` from `fletch/obs` (a Fletch app wires it for the default queue).

## Schedules

```go
daily, _ := quiver.CronIn("0 7 * * *", denver) // DST-safe
quiver.Schedule(q, "daily-digest", daily, func() SendDigest { return SendDigest{} })
quiver.Every(q, "cleanup", quiver.Interval(time.Hour), func(ctx context.Context) error { ... })
```

`Schedule` enqueues a real typed job each occurrence, with its defaults, retries, and history; `Every` runs a function without retries. An occurrence fires once across all processes sharing the store; missed occurrences are skipped. A queue without a schedule store returns `quiver.ErrNoPeriodic`.

## Drivers

A driver implements `quiver.Driver` and adds capability interfaces: `TxDriver`, `UniqueDriver`, `ScheduleDriver`, and `AdminDriver`. `q.Describe().Capabilities` lists them. The memory, `sqlite`, and `postgres` drivers have all four; SQS has unique keys and gets the rest from `WithOutbox` and a schedule store (`quiver.WithScheduleDriver`). Prove a new driver with `quivertest.RunDriverSuite`.

## Operating queues

**Work only some queues.** A worker process can serve a subset of the lanes:

```sh
./my-app work --queues=critical,mail      # or: fletch work --queues=critical,mail
```

Each named queue keeps its configured concurrency, or the default concurrency when it has no lane. `work` refuses the in-process queue because another process would see no jobs.

**From the command line.**

```sh
./my-app jobs list [--queue mail] [--state failed] [--limit 50] [--json]
./my-app jobs stats [--json]
./my-app jobs retry <id>      # failed or cancelled job runs again
./my-app jobs cancel <id>
./my-app jobs pause <queue>
./my-app jobs resume <queue>
```

`fletch jobs ...` in an app directory runs the same commands through the app binary. They need a queue shared between processes (`quiver/sqlite`, `quiver/postgres`).

**From code.** A queue is a `quiver.Manager`: `Jobs`, `Job`, `JobCounts`, `QueueStats`, `Retry`, `Cancel`, `Delete`, `Purge`, `PauseQueue`, `ResumeQueue`, `ScheduleStates`, `RunScheduleNow`. Without the `admin` capability they return `quiver.ErrNotManaged`.

**Herd Dev Dashboard.** The Jobs tab (`fletch dev`) shows a chip per queue with its pending, running, and dead counts and a Pause/Resume toggle; click a chip to filter by queue. Tabs: All, Pending, Running, Dead, Completed, Cancelled, and Scheduled. A job's drawer shows its queue, priority, attempts, times, tags, meta, payload, and error. Actions: Retry (dead or cancelled), Cancel (pending or running), Delete, Purge (by state, and by kind or queue), and Run now for a schedule. The API behind it is `/api/jobs`, `/api/jobs/{retry,cancel,delete,purge}`, `/api/jobs/queues/{name}/{pause,resume}`, and `/api/jobs/schedule/run`; every POST needs the dashboard's CSRF token.

## Testing

`testkit` gives an app an in-memory queue on a virtual clock: `tk.Clock.Advance(d)`, then `tk.Jobs.RunDue(ctx)` on the test goroutine.

## Moving from goqite

Change the import to `github.com/fletchhq/fletch/quiver/sqlite` and `goqite.New` to `sqlite.New`. The tables and v1 rows are unchanged and upgraded in place. The provider name in `fletch ax inspect` is now `quiver.sqlite`.
