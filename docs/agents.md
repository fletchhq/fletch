# Agents

Fletch splits stateful agent execution into four composable packages:

- `github.com/fletchhq/fletch/ai/agent`: agent runtime, durable threads, human-in-the-loop approvals, Quiver background turns, PubSub fan-out, audit hooks, and a CLI REPL. Depends only on Fletch's stdlib-only leaf modules (`ai`, `quiver`, `pubsub`, `router`, `audit`, `cli`).
- `github.com/fletchhq/fletch/ai/nock` (package `ainock`): SQLite and Postgres persistence for threads, messages, turns, run events, and approvals.
- `github.com/fletchhq/fletch/ai/agent/web`: HTTP and SSE handler supporting Vercel AI SDK `useChat` (`web.Vercel`) and AG-UI (`web.AGUI`).
- `github.com/fletchhq/fletch/ai/live` (package `ailive`): zero-Node Crest and Live chat UI with strict CSP compliance.

## Defining an agent (`ai/agent`)

Construct an agent once with `agent.New(name, model, opts...)`. A constructed `*agent.Agent` is immutable and safe to share across goroutines.

```go
store := ainock.Store(db)

assistant, err := agent.New("support", model,
	agent.WithInstructions("Answer billing questions and look up order status."),
	agent.WithTools(lookupOrder, refundCharge),
	agent.WithStore(store),
	agent.WithApprovals(agent.RequireApprovalFor("refund_charge")),
	agent.WithAudit(auditRecorder),
	agent.WithEvents(broker),
	agent.WithMaxSteps(10),
)
if err != nil {
	return err
}
```

### Configuration options

| Option | Purpose |
| --- | --- |
| `WithInstructions(s)` | Static system prompt for the agent. |
| `WithInstructionsFunc(fn)` | Per-turn dynamic system prompt builder. |
| `WithTools(ts...)` | Registers callable tools on the agent. |
| `WithSubAgents(as...)` | Exposes other `*agent.Agent` instances as tools. |
| `WithStore(s)` | Sets the `ThreadStore` (and optional `EventLog`) for durable threads and turns. |
| `WithMiddleware(mw...)` | Wraps model and turn execution (for example `agent.Summarize`). |
| `WithBudget(l...)` | Enforces token or cost limits on turns. |
| `WithGuardrails(g...)` | Runs input/output guardrails during execution. |
| `WithApprovals(p)` | Sets an `ApprovalPolicy`. Requires `WithStore`; `agent.New` returns an error at construction time if no `ThreadStore` is set. |
| `WithAudit(r)` | Writes structured audit events to an `audit.Recorder`. |
| `WithEvents(b)` | Publishes turn events to a `pubsub.Broker` for cross-node streaming. |
| `WithMaxSteps(n)` | Caps tool-call iterations per turn (`agent.DefaultMaxSteps = 10`). |
| `WithObserver(obs)` | Hooks turn and step telemetry. |

### Running turns

- Synchronous: `a.Run(ctx, threadID, in)` runs a turn to completion (or until an approval pause).
- Streaming: `a.Stream(ctx, threadID, in)` yields turn events as they happen.
- Resuming: `a.Resume(ctx, turnID)` continues a turn after pending approvals are resolved.
- Background (Quiver): `a.Enqueue(ctx, q, threadID, in, ...)`, `a.EnqueueTx(ctx, q, tx, threadID, in, ...)`, and `a.EnqueueResume(...)` run or resume turns on a Quiver worker.

## Durable threads, compaction, and replay

`ThreadStore` persists threads, messages, turns, and approvals. Turn updates use optimistic compare-and-swap on `Turn.Version` so concurrent writes cannot silently overwrite turn state.

- Use `agent.MemoryStore()` for tests and local development.
- Use `ainock.Store(db)` for SQLite or Postgres in real apps.
- Stores that also implement `EventLog` record per-turn run events so HTTP and Live clients can reconnect and replay missed output.
- Pass `agent.Summarize(after, summaryModel)` to `agent.WithMiddleware(...)` to compact older thread history once message count exceeds `after`.

## Human-in-the-loop approvals

Approvals pause a turn before executing gated tools and survive process restarts across synchronous runs, streams, and Quiver workers. Because paused state must be persisted, `agent.New` fails immediately if `WithApprovals` is configured without `WithStore`.

Define which tool calls require approval using `agent.RequireApprovalFor(names...)` or a custom `agent.ApprovalPolicyFunc`:

1. When a gated tool is called, the turn pauses and records pending approvals.
2. Compute an approval ID with `agent.ApprovalID(turn, callID)`.
3. Record a decision with `agent.Resolve(ctx, store, approvalID, decision)` using `agent.Approve()`, `agent.Reject(reason)`, or `agent.Edit(args)`. `Resolve` enforces optimistic CAS and records an audit event.
4. Check `agent.Ready(ctx, store, turn)` to see whether all pending approvals on the turn have been decided, then continue via `a.Resume(ctx, turnID)` or `a.EnqueueResume(...)`.

When a call is rejected, the agent feeds the rejection back to the model as the tool result `{"rejected":true,"reason":...}` so the model can respond or choose another action.

## Background turns with Quiver and PubSub

Register your agents with Quiver before starting workers:

```go
if err := agent.Register(q, assistant); err != nil {
	return err
}
```

`agent.Register` binds `agent.RunJob` (`agent.RunJobTimeout = 5m`, unique per turn). Enqueue turns from handlers with `a.Enqueue(ctx, q, threadID, in, ...)` or atomically inside a database transaction with `a.EnqueueTx(ctx, q, tx, threadID, in, ...)`.

Worker error handling maps AI errors to Quiver retry semantics:

- `ai.ErrRateLimited` with `RetryAfter` snoozes the job via `quiver.Snooze`.
- `*ai.GuardrailError` and `ai.ErrInvalidRequest` stop retries via `quiver.Discard`.

When `agent.WithEvents(broker)` is set, turn events publish to `agent.Topic(turn)` (`ai.turn.<id>`). Web handlers and Live views subscribed to that topic stream worker-executed turns across nodes.

## Audit events

When `agent.WithAudit(recorder)` is configured, the runtime records these event types:

- `tool.called`
- `approval.requested`
- `approval.resolved`
- `guardrail.tripped`
- `budget.stopped`

## Terminal REPL

`agent.Commands(agents...)` returns `cli.Command` definitions that add `ai chat [agent]` to your app CLI. The REPL streams model deltas, prints tool activity, prompts `y/n/e` (approve, reject, edit) when an approval pauses a turn, and accepts `--thread` to resume a stored thread.

## Persistence with Nock (`ai/nock`)

`github.com/fletchhq/fletch/ai/nock` (package `ainock`) backs `ThreadStore` and `EventLog` on SQLite and Postgres using five tables: `ai_threads`, `ai_messages`, `ai_turns`, `ai_turn_events`, and `ai_approvals`.

```go
store := ainock.Store(db)
```

Manage the schema in one of three ways:

- Include `ainock.Tables` (or `ainock.SchemaSource`) in your declarative Nock schema so `fletch db generate` produces versioned migrations alongside your app tables.
- Call `ainock.SQL(dialect)` to emit the DDL for a target SQL dialect.
- Call `ainock.CreateTables(ctx, db)` directly for tests or standalone binaries.

## HTTP streaming endpoints (`ai/agent/web`)

`github.com/fletchhq/fletch/ai/agent/web` exposes an agent over HTTP and SSE via `web.Handler(a, opts...)`. It defaults to `web.Vercel` (Vercel AI SDK `useChat`) and also supports `web.AGUI`.

Mount the handler under a path prefix with `http.StripPrefix`:

```go
r.Mount("/api/chat", http.StripPrefix("/api/chat", web.Handler(
	assistant,
	web.WithAuthorize(canApprove),
)))
```

Routes served by `web.Handler`:

| Method and path | Behavior |
| --- | --- |
| `POST /` | Starts a turn and streams events. |
| `GET /turns/{turn}/events` | Replays and follows turn events; honors `Last-Event-ID` on reconnect. |
| `POST /turns/{turn}/approvals/{call}` | Resolves a pending approval and streams the resumed turn. |

Available options: `web.WithAuthorize`, `web.WithThreadAccess`, and `web.WithShutdown`. Error responses follow RFC 9457 Problem Details.

## Zero-Node chat UI (`ai/live`)

`github.com/fletchhq/fletch/ai/live` (package `ailive`) provides a server-rendered Crest and Live chat interface with no Node toolchain.

```go
chatHandler := live.New(
	ailive.New(assistant, ailive.WithAuthorize(canApprove)),
	live.WithNonce(nonce),
)
```

- Built-in Crest components: `Chat`, `Message`, `ToolActivity`, and `ApprovalCard`.
- Delta streaming: batches model output into ~30 ms frames (`ailive.DefaultFrame = 30 * time.Millisecond`) and pushes `"ai:delta"` events for autoscroll hooks.
- Approvals: approve and reject Live actions are gated by `ailive.WithAuthorize`, returning `ailive.ErrForbidden` when denied.
- Reloads and multi-node workers: recovers in-progress or completed turns after a page reload from `EventLog`, and streams Quiver worker turns across nodes when `agent.WithEvents` is wired.
- Strict CSP: renders `ai-*` CSS classes with zero inline styles, zero inline scripts, and no `'unsafe-eval'` or `'unsafe-inline'`.
- Options: `WithAuthorize`, `WithActor`, `WithThread`, `WithThreadAccess`, `WithFrame`, `WithStart`, `WithResume`.
