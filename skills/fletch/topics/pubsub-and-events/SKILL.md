---
name: pubsub-and-events
description: "Use when publishing or handling domain events, fanning out to Live pages, or choosing a pub/sub backend."
---

# Pub/sub and events

Read when a change publishes or handles an event.

## Rules

- Declare a module's events in `events.go` as `pubsub.NewTopic[T]("<module>.<event>")`; publish with `pubsub.Publish(ctx, app.PubSub(), topic, evt)`, or `pubsub.PublishTx` inside a database transaction.
- `pubsub.Subscribe` delivers to every replica (Live, cache invalidation); add `pubsub.WithGroup(name)` so one replica per group handles a domain event. `pubsub.SubscribePattern` takes wildcards such as `orders.*`.
- Handlers take `(ctx, *pubsub.Message[T])` and must be idempotent; subscribe in the module's `Register`.
- `fletch ax inspect pubsub` lists the broker, its capabilities, and the subscribed topics and groups.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")

## Docs

- `fletch docs show pubsub`

## Done when

- [ ] Events that must match a write are published with `pubsub.PublishTx`.
- [ ] Domain handlers use a consumer group and are idempotent.
- [ ] A test asserts the event through `tk.PubSub`.
