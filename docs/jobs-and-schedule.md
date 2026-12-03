# Jobs and schedules

Quiver is Fletch's job queue (full reference: [quiver.md](quiver.md)): at-least-once delivery, retries with backoff, discard and snooze, named queues with their own workers, priorities, unique and transactional enqueues, lease heartbeats, retention, middleware, and typed periodic schedules. The core is stdlib-only; storage is a `quiver.Driver`:

| Driver | Use |
|---|---|
| `quiver.Memory()` | Tests and single-process development (the default without a database). |
| `quiver/sqlite` | SQLite (the default with a SQLite database). |
| `quiver/postgres` | Postgres: `FOR UPDATE SKIP LOCKED` claims and `LISTEN/NOTIFY` wakeups. |
| `quiver/sqs` | Amazon SQS, paired with an outbox and a schedule store (see below). |

`q.Describe().Capabilities` lists what a queue can do: `tx`, `unique`, `schedule`, `admin`.

## Defining a job

```go
type SendDigest struct{ UserID int64 }

func (SendDigest) Kind() string { return "send_digest" }

// Optional per-type defaults; Enqueue options override them.
func (d SendDigest) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{Queue: "mail", MaxAttempts: 5, Timeout: time.Minute,
		UniqueKey: fmt.Sprint("digest:", d.UserID)}
}

quiver.Handle(app.Quiver(), func(ctx context.Context, job *quiver.Job[SendDigest]) error {
	return digest.Send(ctx, job.Args.UserID) // job.ID, job.Attempt, job.Meta, ...
})
```

A struct with `Work(ctx, *quiver.Job[T]) error` registers with `quiver.HandleWorker[T](q, w)`. `Kind` must be the same on every value, so implement it on the struct value.

A handler's result decides what happens next:

| Return | Effect |
|---|---|
| `nil` | Completed. |
| an error, or a panic | Retried with backoff (`JobDefaults.Backoff`, `quiver.Backoff[T]`, or `quiver.WithBackoff`) until `MaxAttempts`, then failed. |
| `quiver.Discard(err)` | Failed now, without using the remaining attempts. |
| `quiver.Snooze(d)` | Runs again after `d`; the attempt does not count. |

A payload that no longer decodes into `T` is discarded.

## Enqueueing

```go
id, err := quiver.Enqueue(ctx, app.Quiver(), SendDigest{UserID: u.ID},
	quiver.In(time.Hour), quiver.Priority(1), quiver.Tags("digest"), quiver.Meta("tenant", "acme"))
```

Options: `OnQueue(name)`, `Priority(1..4)` (1 runs first, default 2), `In(d)`, `At(t)`, `MaxAttempts(n)`, `Timeout(d)`, `Unique(key, UniqueFor(d))`, `Tags(...)`, `Meta(k, v)`.

- `Unique(key)` returns the existing job's ID while a job with that key is pending or running; `UniqueFor(d)` holds the key for `d` even after it completes.
- `quiver.EnqueueTx(ctx, q, tx, args)` enqueues inside a transaction: a `*nock.Transaction`, a `*sql.Tx`, or (on `quiver/postgres`) a `pgx.Tx`. The job exists only if the transaction commits.
- `quiver.EnqueueMany(ctx, q, quiver.NewEnqueueItem(a), quiver.NewEnqueueItem(b))` enqueues a batch in one round trip.

## Queues, heartbeats, retention, middleware

```go
q := sqlite.New(db,
	quiver.Queues(quiver.QueueConfig{Name: "critical", Concurrency: 4}, quiver.QueueConfig{Name: "bulk", Concurrency: 1}),
	quiver.WithVisibilityTimeout(30*time.Second), quiver.WithHeartbeat(10*time.Second),
	quiver.WithRetention(72*time.Hour),
	quiver.Use(quiver.Recover(), quiver.Logger(slog.Default())))
```

Each queue gets its own workers, so a flood of `bulk` jobs never starves `critical`. The default queue gets `WithConcurrency` workers unless it is listed. A running job's lease is renewed on every heartbeat, so a slow job is not delivered twice. Completed, failed, and cancelled jobs stay inspectable for the retention period.

## Schedules

```go
daily, _ := quiver.CronIn("0 7 * * *", denver)
quiver.Schedule(app.Quiver(), "daily-digest", daily, func() SendDigest { return SendDigest{} })
quiver.Every(app.Quiver(), "cleanup", quiver.Interval(time.Hour), func(ctx context.Context) error { ... })
```

`Schedule` enqueues a real typed job on each occurrence, with its defaults, retries, and history. `Every` runs a function once per occurrence, without retries. Each occurrence fires on one worker across every process sharing the store, and missed occurrences are skipped. A queue without a schedule store returns `quiver.ErrNoPeriodic`.

## Operations

Queues implement `quiver.Manager`: `Jobs`, `Job`, `JobCounts`, `QueueStats`, `Retry`, `Cancel`, `Delete`, `Purge`, `PauseQueue`, `ResumeQueue`, `ScheduleStates`, and `RunScheduleNow`. Without the `admin` capability the job methods return `quiver.ErrNotManaged`. From the command line, `./my-app jobs list|stats|retry|cancel|pause|resume` (also `fletch jobs ...`) and `./my-app work --queues=critical,mail` do the same for a shared queue. With `fletch dev` running, the Jobs tab of the dashboard and the `jobs` tool list, retry, cancel, and pause. See [quiver.md](quiver.md).

## Rules

- Handlers must be idempotent: a job can run twice after a crash.
- Keep job args small and serializable; store large data and pass a key.

## Testing

`testkit` gives the app an in-memory queue on a virtual clock. Advance time and run due work on the test goroutine:

```go
tk.Clock.Advance(25 * time.Hour)
tk.Jobs.RunDue(ctx)
```

A new driver proves itself with `quivertest.RunDriverSuite(t, factory)`.

## Retrying mail sends

`errors.Is(err, mail.ErrNotSent)` is true when a `Mailer` provably did not hand the message to the transport: dial, TLS, auth, or recipient failures, and API rejections with a 4xx status other than 408. A job can retry those without risking a duplicate. Anything else is `DeliveryUncertain` and the message may have been delivered: HTTP 5xx and 408 responses (a gateway can answer after the provider accepted the message), timeouts, broken connections, and drops after SMTP DATA. Retrying an uncertain send can duplicate the email, so retry it only if a duplicate is acceptable. `errors.As` to `*mail.DeliveryError` for the `State`. Validation errors (`mail.ErrInvalidMessage`) are neither.
