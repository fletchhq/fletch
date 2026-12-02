# quiver/river

`github.com/fletchhq/fletch/quiver/river` is a Postgres `quiver.Queue` and
`quiver.Periodic` that stores jobs as [River](https://riverqueue.com) jobs
through pgx v5. It is a separate Go module, pure Go (`CGO_ENABLED=0`), and
depends on `quiver` only.

```go
q, err := river.Open(os.Getenv("DATABASE_URL"),
	river.WithQuiverOptions(quiver.WithConcurrency(8)))
if err != nil { ... }
defer q.Close()
if err := q.Start(ctx); err != nil { ... } // optional: migrates now instead of on first use

quiver.Handle(q, sendEmail)
_ = quiver.Every(q, "digest", quiver.Interval(time.Hour), buildDigest)
go q.Run(ctx)
```

`New(pool, ...)` takes an app-owned `*pgxpool.Pool` instead. Neither
constructor does I/O. Options: `WithSchema`, `WithQueueName` (River queue,
default `quiver`), `WithSchedulesTable` (default `quiver_schedules`),
`WithoutMigrations`, `WithQuiverOptions`.

`river.River(q)` returns the River client behind the queue, for River-only
features: `InsertTx` inside an app transaction, unique jobs, `JobList`,
`JobCancel`. A job inserted that way into the queue's River queue is run by
the quiver handler for its kind.

## How it maps onto River

- Jobs are rows in River's `river_job`, created by River's own migrations
  (run on first use under an advisory lock; skip with `WithoutMigrations`).
  Inserts go through a River client, so River UI and River's APIs see them.
- The quiver engine claims and runs jobs, not River's producer. River fetches
  every job in a queue on the database clock and rescues stuck jobs after an
  hour; quiver needs per-kind delivery, a visibility lease, and an injectable
  clock. The River client is insert-only and is never started.
- Periodic schedules use a `quiver_schedules` lease table with the same
  compare-and-advance as `quiver/goqite`: each occurrence fires on one worker,
  and missed occurrences are skipped. River's own periodic jobs are not used.

## Differences from quiver/goqite (Blueprint R17)

These are real backend differences, not bugs:

1. **Payload bytes.** `river_job.args` is `jsonb`. A payload that is valid
   JSON comes back semantically equal but re-formatted by Postgres (key
   order, whitespace, duplicate keys dropped), so `json.Unmarshal` sees the
   same value but the bytes may differ. Non-JSON payloads (including empty)
   are stored base64-encoded, flagged in `metadata.quiver_encoding`, and come
   back byte-for-byte. goqite returns every payload byte-for-byte.
2. **Job IDs** are River's `bigint` ids as decimal strings, not the random
   hex ids goqite stores.
3. **Job states.** A claimed job is `running`; a failed one waiting for its
   backoff is `retryable`; a buried one is `discarded` with the error in
   `errors`. A future-dated job is `scheduled`. Acked jobs are deleted, as in
   goqite, so `completed` rows never appear and River's job cleaner is not
   needed for quiver jobs.
4. **Visibility lease.** A `running` job whose `attempted_at` is older than
   the visibility timeout is claimed again, as in goqite. River's rescuer and
   `JobTimeout` do not apply because River never works these jobs.
5. **Do not run River workers on the quiver queue.** A started River client
   working the same queue would fetch jobs of every kind and race the quiver
   engine. Use a different River queue for River-native workers.
6. **River queue controls.** `QueuePause` is not honoured: the engine keeps
   claiming from a paused queue. Priorities set through the escape hatch order
   claims (quiver itself inserts at River's default priority). `JobCancel`
   stops a job that is not running; a cancelled job is never claimed.
7. **Time.** The River client uses the quiver clock for `created_at` and
   `scheduled_at`, so `quiver.WithClock` drives both. goqite stores
   nanosecond integers; River stores `timestamptz`, which keeps microseconds.
