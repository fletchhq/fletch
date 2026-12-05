---
name: fletch
description: "Use when working in a Go app built on Fletch (github.com/fletchhq/fletch), or with Crest, Nock, Quiver, or another Fletch module on its own."
---

# Fletch

Read when the code imports `github.com/fletchhq/fletch` or a module under it, or has `.crest` files.

This skill routes to one topic skill per task. Read the topic that matches the change before editing, and only that one unless the change crosses topics.

## First steps

- Pure Go: `CGO_ENABLED=0`, no Node on the default path.
- In an app, `AGENTS.md` holds a generated block with the layout, commands, and tools of the Fletch version it pins. `fletch ax sync` rewrites that block and the topic skills under `.agents/skills/`.
- `fletch docs search "<words>"` searches the docs of the pinned version; `fletch docs show <topic>` prints one.
- Before calling a change done: `fletch check --json` and `go test ./...`.

## Topics

| Task | Read |
| --- | --- |
| Live pages and components, `.crest` views, signals | [live-components](topics/live-components/SKILL.md) |
| Adding a feature or module, crossing module boundaries | [modules](topics/modules/SKILL.md) |
| Schema, migrations, queries, soft deletes | [data-and-migrations](topics/data-and-migrations/SKILL.md) |
| Routes, typed inputs, `Authorize`, sessions, OAuth, MFA, passkeys, JWT | [routes-and-auth](topics/routes-and-auth/SKILL.md) |
| Background jobs, retries, schedules | [jobs-and-schedule](topics/jobs-and-schedule/SKILL.md) |
| Domain events and pub/sub backends | [pubsub-and-events](topics/pubsub-and-events/SKILL.md) |
| Tests for routes, Live pages, jobs, mail | [testing](topics/testing/SKILL.md) |
| Settings, secrets, environments | [config-and-credentials](topics/config-and-credentials/SKILL.md) |
| Files, uploads, storage disks | [storage](topics/storage/SKILL.md) |
| LLM generation, streaming, structured output, tools, AI providers, failover, middleware, observability | [ai](topics/ai/SKILL.md) |
| MCP servers and clients (`ai/mcp`), RFC 9728 OAuth metadata, `mcptest` | [mcp](topics/mcp/SKILL.md) |
| Stateful agents (`ai/agent`), durable threads (`ai/nock`), approvals, HTTP/Live chat UI (`ai/live`) | [agents](topics/agents/SKILL.md) |
| Wiring agents to Web, Slack, GitHub, and Telegram webhooks (`ai/converse`), identity linking, approvals, `conversetest` | [converse](topics/converse/SKILL.md) |
| Images and image presets | [images-and-uploads](topics/images-and-uploads/SKILL.md) |
| CSS, JavaScript pipelines, Alpine.js, strict CSP | [alpine-and-assets](topics/alpine-and-assets/SKILL.md) |
| Crest element plugins | [crest-plugins](topics/crest-plugins/SKILL.md) |
| Back-office admin panels | [admin-dashboards](topics/admin-dashboards/SKILL.md) |
| Several domains, tenant subdomains, custom domains, proxies | [hosting-and-domains](topics/hosting-and-domains/SKILL.md) |
| More than one node, deploys that touch Live state | [multi-node](topics/multi-node/SKILL.md) |

## Done when

- [ ] You read the topic skill for each area the change touches.
- [ ] Generated files were regenerated with `fletch gen`, not edited by hand.
- [ ] `fletch check --json` reports no new diagnostics and `go test ./...` passes.
