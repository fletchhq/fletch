---
name: live-components
description: "Use when building or changing a Live page or component: a .crest view with its Go state, actions, and signals."
---

# Live components

Read when a change touches a Live page, a Live component, or its `.crest` view.

## Rules

- A page is a Go type with `Mount(*live.Ctx) error` plus a `.crest` file of the same name in the same package; mount it with `fletch.MountLive(r, name, path, fn)`.
- Actions are methods taking `context.Context` and, optionally, one typed input pointer whose type has `Authorize`.
- Client-only state is `live.Local[T]`; state the server also reads is `live.Shared[T]`. Templates use them as `$name`.
- Lists need a key: `{for _, t := range c.Items key t.ID}`.
- Run `fletch gen` after editing a `.crest` file; never edit `_crest.go` by hand.
- Keep state that must survive a server restart in `Recover(*live.Ctx, live.Recovery)`.
- Alpine.js components inside a Live root talk to it through `$fletch`; see [alpine-and-assets](../alpine-and-assets/SKILL.md).

## Tools

- `fletch inspect components --json`, or components (MCP server "fletch")
- `fletch inspect routes --json`, or routes (MCP server "fletch")
- `fletch inspect live_state --json`, or live_state (MCP server "fletch")
- `fletch inspect last_error --json`, or last_error (MCP server "fletch")

## Docs

- `fletch docs show live-components`
- `fletch docs show crest-templates`

## Done when

- [ ] `fletch gen` ran after the last `.crest` edit and the generated `_crest.go` is committed.
- [ ] Every `{for}` has a stable `key`.
- [ ] Every action input type has `Authorize` or embeds `fletch.Public`.
- [ ] A `tk.Live(path)` test drives the changed interaction.
