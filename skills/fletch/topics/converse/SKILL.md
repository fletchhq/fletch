---
name: converse
description: "Use when wiring a Fletch agent to Slack, GitHub, Telegram, or web chat webhooks, configuring identity linking or tool approvals, or testing bots with conversetest."
---

# Converse (`ai/converse`)

Read when a change wires an `ai/agent` to Slack, GitHub, Telegram, or web chat webhooks, or tests a bot with `conversetest`.

`github.com/fletchhq/fletch/ai/converse` connects an `agent.Agent` to chat platforms over webhooks using Quiver ack-then-process execution.

## Core Setup
- Construct: `bot, err := converse.New("support", converse.Agent(a), converse.Connect(web.New(...), slack.New(...)), converse.WithQueue(q), converse.WithStore(ainock.Links(db)))`
- Mount routes: `bot.Mount(r)` registers `POST /converse/<connector>` (override with `converse.WithPrefix(p)`).
- Options: `converse.Agent(*agent.Agent)`, `converse.Select(func(ctx, *Incoming) *agent.Agent)`, `converse.Connect(...Connector)`, `converse.WithQueue(quiver.Queue)`, `converse.WithStore(LinkStore)` (`converse.MemoryLinks()` or `ainock.Links(db)`), `converse.WithPrefix(string)`, `converse.Link(*Linker)`, `converse.WithIdentity(func(ctx, appUser string) context.Context)`.

## Queueing and Retries
- Webhooks ack immediately and enqueue `converse.TurnJob` on Quiver.
- Platform message IDs deduplicate across `converse.DedupeWindow` (`24h`).
- `429` responses returning `converse.RateLimitError` snooze using `RetryAfter`.

## Connectors
- `ai/converse/web`: `web.New(userFunc, web.OutboxSize(n))` (JSON POST + poll outbox, no identity link needed, single-process only; use `ai/live` or `ai/agent/web` for multi-replica chat).
- `ai/converse/slack`: `slack.New(slack.Config{...})` (Events API `app_mention`/`message.im` + Interactivity URL, `X-Slack-Signature` 5m `Tolerance`, `chat.postMessage`, Block Kit approvals).
- `ai/converse/github`: `github.New(github.Config{...})` (Issues/Issue comments via `X-Hub-Signature-256`, comment replies, text approvals).
- `ai/converse/telegram`: `telegram.New(telegram.Config{...})` (`secret_token` from `setWebhook`, Bot API replies, inline keyboard approvals).
- Optional connector interfaces: `Editor`, `Reactor` (`ReactSeen`), `Typing`, `FileReceiver` (`MaxFileSize = 10 << 20`), `Approvals`.

## Identity Linking and Approvals
- `converse.NewLinker(secret, baseURL, converse.LinkTTL(d))` (`DefaultLinkTTL = 15m`) issues signed link URLs; persist links with `ainock.Links(db)` (`converse_links`) or `converse.MemoryLinks()`.
- With a `Linker`, unlinked users who message get a link URL; deciding an approval unlinked returns `converse.ErrNotLinked`. `linker.Handler(store, appUser)` serves the confirmation page.
- Approvals use native buttons on Slack (Block Kit) and Telegram (inline keyboard), plus `/approve`, `/reject`, `/edit` text commands with `converse.ShortRef` everywhere.

## Testing (`ai/converse/conversetest`)
- `fake := conversetest.Fake()`
- `conversetest.Deliver(t, bot, q, conversetest.Incoming("hello", conversetest.From("u1"), conversetest.In("c1", "t1")))`
- `conversetest.Press(t, bot, q, act)`, `conversetest.Drain(t, q)`, `conversetest.AssertSent(t, fake, "Hi")`, `conversetest.TextOnly(fake)`.

## Read next

- `fletch docs show converse`
- `fletch docs show agents`

## Done when

- [ ] Signing secrets, tokens, and link secrets come from config, never source.
- [ ] Production bots use `ainock.Links(db)` and a durable Quiver queue, not `MemoryLinks()` or the in-memory web outbox.
- [ ] Tests drive the bot with `conversetest`, never a live platform API.
