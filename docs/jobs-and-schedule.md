# Jobs and schedules

Quiver is Fletch's job queue: at-least-once delivery, retries with backoff, and periodic schedules. The default is SQLite-backed (goqite) when the app has a SQLite database, and in-process otherwise.

## Defining a job

```go
type SendDigest struct{ UserID int64 }

func (SendDigest) Kind() string { return "send_digest" }

quiver.Handle(app.Quiver(), func(ctx context.Context, a SendDigest) error {
	return digest.Send(ctx, a.UserID)
})
```

`Kind` must be the same on every value, so implement it on the struct value.

## Enqueueing

```go
quiver.Enqueue(ctx, app.Quiver(), SendDigest{UserID: u.ID}, quiver.In(time.Hour), quiver.MaxAttempts(5))
```

Options: `quiver.In(d)`, `quiver.At(t)`, `quiver.MaxAttempts(n)`.

## Schedules

```go
every, _ := quiver.Cron("0 7 * * *")
quiver.Every(app.Quiver(), "daily-digest", every, func(ctx context.Context) error { ... })
```

`quiver.Interval(d)` runs on a fixed interval. A queue without periodic support returns `quiver.ErrNoPeriodic`.

## Rules

- Handlers must be idempotent: a job can run twice after a crash.
- Keep job args small and serializable; store large data and pass a key.
- With `fletch dev` running, the `jobs` tool lists queued, running, and failed jobs.

## Testing

`testkit` gives the app an in-memory queue on a virtual clock. Advance time and run due work on the test goroutine:

```go
tk.Clock.Advance(25 * time.Hour)
tk.Jobs.RunDue(ctx)
```
