---
name: jobs-and-schedule
description: "Use when adding background jobs, retries, or periodic schedules."
---

# Jobs and schedule

Read when a change adds or changes a background job or a schedule.

## Rules

- A job's args type implements `Kind() string` on the struct value; register a worker with `quiver.Handle(q, func(ctx, job *quiver.Job[T]) error)`; return `quiver.Discard(err)` for failures a retry cannot fix and `quiver.Snooze(d)` to run later without using an attempt.
- Enqueue with `quiver.Enqueue(ctx, q, args, quiver.In(d))`, inside a transaction with `quiver.EnqueueTx`; typed schedules use `quiver.Schedule(q, name, spec, func() T)`, function schedules `quiver.Every(q, name, spec, fn)`.
- Workers must be idempotent: a job may run again after a crash.
- Tests move time with `tk.Clock.Advance` and run work with `tk.Jobs.RunDue(ctx)`; never sleep.
- `fletch jobs list|stats|retry|cancel|pause|resume` manages the queue from the app root; `fletch ax inspect jobs` lists the kinds with a handler and the schedules.

## Tools

- `fletch inspect jobs --json`, or jobs (MCP server "fletch")
- `fletch inspect logs --json`, or logs (MCP server "fletch")

## Docs

- `fletch docs show jobs-and-schedule`
- `fletch docs show quiver`

## Done when

- [ ] Each new kind has a registered handler (`fletch ax inspect jobs` lists it).
- [ ] Jobs that must commit with a write use `quiver.EnqueueTx`.
- [ ] A test runs the job with `tk.Jobs.RunDue(ctx)`, including a retry or discard path.
