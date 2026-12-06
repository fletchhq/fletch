Read when drafting or reviewing Fletch documentation pages and you need frontmatter, section, tabbed-code, callout, or voice examples.

## Frontmatter Template

Use `package` for a single Go module or `packages` when a page spans several. `badge` and `offline` are optional.

```yaml
---
title: "Crest Templates"
description: "Compile HTML templates to type-safe Go code with zero runtime reflection."
seoTitle: "Crest Templates · Fletch"
ogTitle: "Crest Templates"
ogSubtitle: "HTML-like templates compiled to zero-reflection Go"
ogImageAlt: "Crest template syntax compiled into Go functions"
package: "github.com/fletchhq/fletch/crest"
badge: "crest"
offline: "crest"
---
```

## Opening and Task Section Pattern

Open with one plain sentence naming the Go import path in backticks, state the pain removed in `## Introduction`, then lead each task section with an imperative line and immediate code.

````markdown
Crest (`github.com/fletchhq/fletch/crest`) is Fletch's standalone HTML template language.

## Introduction

Most Go web apps either fight `html/template` runtime errors or bolt on a Node build step for typed components. Fletch removes those moving parts by compiling `.crest` files to zero-reflection Go under `CGO_ENABLED=0`.

## Scaffold a New Project

Create a new project and start the local development server:

```sh
fletch new myapp
cd myapp
fletch dev
```
````

## Tabbed Multi-File Code Blocks

Use `tab="..."` on fenced blocks whenever an example spans multiple files or deployment targets.

````markdown
```go tab="modules/tasks/store.go"
package tasks

type Store struct {
    // module-scoped database handle
}
```

```crest tab="ui/layouts/app.crest"
<!doctype html>
<html>
  <head><slot:head /></head>
  <body><slot /><slot:scripts /></body>
</html>
```

```ini tab="systemd"
[Service]
ExecStart=/usr/local/bin/myapp serve
Restart=on-failure
```
````

## Callouts and Diagnostics

Use GitHub-style callouts sparingly, and format diagnostic codes inline in backticks (for example, `W0302`).

```markdown
> [!NOTE]
> Crest compiles without Node and links cleanly with `CGO_ENABLED=0`.

> [!TIP]
> Run `fletch gen` after editing `schema.go` or `.crest` files so generated code stays in sync.

> [!WARNING]
> Unscoped `Update` and `Delete` calls fail unless you attach a `Where` clause.

> [!DIAGNOSTIC: W0302]
> State what triggered `W0302` and the exact edit that resolves it.
```

## Voice Rewrites

| Avoid | Prefer |
| --- | --- |
| "Simply drop in this blazing-fast, game-changing template engine!" | "Crest (`github.com/fletchhq/fletch/crest`) compiles `.crest` templates into plain Go functions." |
| "It's not just a job runner, it's a complete background processing paradigm." | "Quiver (`github.com/fletchhq/fletch/quiver`) runs typed background jobs on SQLite, Postgres, or SQS." |
| "Just run `fletch generate` and edit `CLAUDE.md`." | "Run `fletch gen` and update `AGENTS.md`." |
| "Wave 3 cut render time per RFC-014." | "Crest compiles templates ahead of time with zero reflection at render time." |

## Done when

- [ ] Frontmatter matches the template fields and links `package` or `packages` to `pkg.go.dev`.
- [ ] The opener names the Go import path in backticks, and task sections open with an imperative line plus code.
- [ ] Multi-file examples use `tab="..."` fences and callouts use `[!NOTE]`, `[!TIP]`, `[!WARNING]`, or `[!DIAGNOSTIC]`.
- [ ] Every sentence passes a humanizer check with no superlatives, emoji, "simply"/"just" padding, or internal history.
