# Converse (`ai/converse`)

`github.com/fletchhq/fletch/ai/converse` connects an `agent.Agent` to chat platforms over HTTP webhooks. Incoming messages are acknowledged immediately and processed on a Quiver queue, with optional identity linking and tool-approval workflows shared across connectors.

## Wiring a Bot

Create a bot with `converse.New`, attach one or more connectors, and mount its webhook routes on a Fletch router:

```go
bot, err := converse.New(
	"support",
	converse.Agent(a),
	converse.Connect(
		web.New(userFunc),
		slack.New(slack.Config{ /* ... */ }),
	),
	converse.WithQueue(q),
	converse.WithStore(ainock.Links(db)),
)
if err != nil {
	return err
}

bot.Mount(r)
```

`bot.Mount(r)` registers `POST /converse/<connector>` for each attached connector. Pass `converse.WithPrefix(p)` to change the route prefix.

### Options

- `converse.Agent(*agent.Agent)`: static agent for all incoming turns.
- `converse.Select(func(ctx context.Context, in *converse.Incoming) *agent.Agent)`: pick an agent dynamically per incoming message.
- `converse.Connect(...converse.Connector)`: attach one or more platform connectors.
- `converse.WithQueue(quiver.Queue)`: Quiver queue used to run turns asynchronously.
- `converse.WithStore(converse.LinkStore)`: storage for platform-to-app identity links (`converse.MemoryLinks()` for development/tests, `ainock.Links(db)` for SQLite/Postgres via `converse_links`).
- `converse.WithPrefix(string)`: override the default `/converse` route prefix.
- `converse.Link(*converse.Linker)`: enable signed identity-linking URLs.
- `converse.WithIdentity(func(ctx context.Context, appUser string) context.Context)`: attach the resolved application user to the turn context before the agent runs.

## Ack-Then-Process and Queueing

Chat webhooks have tight response deadlines (often 3 seconds or less). When a webhook arrives, `ai/converse` verifies the request, acknowledges it immediately, and enqueues a `converse.TurnJob` on Quiver.

- **Deduplication**: turns are deduplicated by platform message ID across `converse.DedupeWindow` (`24h`), so webhook retries do not run the same turn twice.
- **Rate limits**: when a connector returns a `429` as `*converse.RateLimitError`, the worker snoozes the job using `RetryAfter` instead of burning retries immediately.

## Connectors

Each connector lives in its own package under `ai/converse/<platform>`.

### Web (`ai/converse/web`)

```go
c := web.New(userFunc, web.OutboxSize(n))
```

Accepts JSON `POST` requests from the browser and serves replies from a pollable outbox. Because your application already authenticates HTTP requests via `userFunc`, no identity link is required.

The outbox is single-process in-memory storage. For multi-replica chat deployments, use `ai/live` or `ai/agent/web` instead.

### Slack (`ai/converse/slack`)

```go
c := slack.New(slack.Config{ /* ... */ })
```

Handles the Slack Events API (`app_mention` and `message.im`) and the Interactivity URL. Incoming requests are verified with `X-Slack-Signature` within a 5-minute `Tolerance`. Replies post through `chat.postMessage`, and tool approvals render as Block Kit buttons.

### GitHub (`ai/converse/github`)

```go
c := github.New(github.Config{ /* ... */ })
```

Handles GitHub Issue and Issue comment webhooks verified with `X-Hub-Signature-256`. Replies are posted back as issue comments, and approvals use text commands (`/approve`, `/reject`, `/edit`).

### Telegram (`ai/converse/telegram`)

```go
c := telegram.New(telegram.Config{ /* ... */ })
```

Handles Telegram webhooks verified against the `secret_token` configured via `setWebhook`. Replies go through the Bot API, and tool approvals render as inline keyboard buttons.

## Optional Connector Capabilities

Connectors implement the base `converse.Connector` interface and can opt into extra capabilities:

- `Editor`: edit a previously posted reply in place.
- `Reactor`: add platform reactions (for example `ReactSeen`).
- `Typing`: send typing indicators while a turn runs.
- `FileReceiver`: accept uploaded files up to `converse.MaxFileSize` (`10 << 20`, 10 MiB).
- `Approvals`: render native approval controls (such as Slack Block Kit or Telegram inline keyboards).

## Identity Linking

When an agent needs to act on behalf of a known application user on Slack, GitHub, or Telegram, configure a `Linker` and a `LinkStore`:

```go
linker, err := converse.NewLinker(secret, baseURL, converse.LinkTTL(15*time.Minute))
```

- `converse.DefaultLinkTTL` is `15m`.
- The linker generates signed URLs that bind a platform user to an authenticated user in your app, persisting the mapping in `converse.MemoryLinks()` or `ainock.Links(db)`.
- Pair `converse.Link(linker)` with `converse.WithIdentity(fn)` to inject the linked `appUser` into the turn `context.Context`.
- With a `Linker` configured, an unlinked user who messages the bot gets a signed link URL, and one who tries to decide a pending approval gets `converse.ErrNotLinked`.
- `linker.Handler(store, appUser)` serves the confirmation page; `linker.URL(platform, platformUser)` builds the signed URL.

## Approvals

Tool approvals work across all connectors:

- **Native buttons**: Slack renders Block Kit actions and Telegram renders inline keyboards through the `Approvals` capability.
- **Text commands**: every connector supports `/approve`, `/reject`, and `/edit` referencing the approval's short ID from `converse.ShortRef`.

## Testing (`ai/converse/conversetest`)

`github.com/fletchhq/fletch/ai/converse/conversetest` drives the full webhook-to-Quiver-to-reply loop in unit tests without hitting external APIs:

```go
fake := conversetest.Fake()
bot, err := converse.New(
	"support",
	converse.Agent(a),
	converse.Connect(fake),
	converse.WithQueue(q),
	converse.WithStore(converse.MemoryLinks()),
)
if err != nil {
	t.Fatal(err)
}

conversetest.Deliver(t, bot, q,
	conversetest.Incoming("hello", conversetest.From("u1"), conversetest.In("c1", "t1")),
)
conversetest.Drain(t, q)
conversetest.AssertSent(t, fake, "Hi")
```

Additional helpers:

- `conversetest.Press(t, bot, q, act)` (returns `error`): simulate a native approval button click.
- `conversetest.TextOnly(fake)`: wrap a fake connector with optional capabilities stripped so you can test text-only fallback paths (such as `/approve`, `/reject`, and `/edit`).
