---
name: multi-node
description: "Use when running Fletch on more than one node, choosing a pub/sub or session backend, or gating a deploy on Live state changes."
---

# Multi node

Read when the app runs, or will run, on more than one node.

## Rules

- Route each Live session to one node (cookie or IP affinity); a session that lands elsewhere calls `Recover`.
- Fan out events across nodes with `pubsub/postgres` (Postgres, no extra infra, consumer groups) or `pubsub/nats` (JetStream, high fan-out).
- Share sessions and cache through `auth/redis` and `cache/redis`; run jobs on `quiver/postgres` or `quiver/sqs` so any node can work the queue.
- Share login throttling across replicas with `auth.WithThrottleStore`, and auth handoff nonces with a `handoff.NonceStore` that has an atomic add-if-absent.
- A restart or failover drops in-memory sessions; tabs rejoin through `Mount` + `Recover` whatever the plan says. `fletch state plan --fail-on-remount` flags state-shape changes that `Recover` may not handle.
- After a release record the baseline with `fletch state plan --write-manifest` and commit `.fletch/state-manifest.json`.

## Tools

- `fletch inspect state_plan --json`, or state_plan (MCP server "fletch")
- `fletch inspect live_state --json`, or live_state (MCP server "fletch")
- `fletch inspect jobs --json`, or jobs (MCP server "fletch")

## Docs

- `fletch docs show multi-node`
- `fletch docs show live-components`

## Done when

- [ ] No in-process store (memory sessions, memory throttle, memory handoff nonces) is left where replicas must share state.
- [ ] `fletch state plan --fail-on-remount` passes, or each remount is handled in `Recover`.
- [ ] `.fletch/state-manifest.json` is updated after the release.
