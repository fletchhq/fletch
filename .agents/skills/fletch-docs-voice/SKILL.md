---
name: fletch-docs-voice
description: Use when writing, updating, or reviewing Fletch or Fletch ecosystem documentation pages.
---

# Fletch Documentation Voice & Standards

Read `references/examples.md` for frontmatter, section, tabbed-code, and callout templates before drafting a new page.

## Voice

- Write in a direct, warm, practical, code-first style inspired by Laravel's docs.
- Open every page with one plain sentence that states what the page covers and names the Go import path in backticks.
- Frame features around the concrete pain Fletch removes ("Fletch removes those moving parts") rather than abstract promises.
- Tie design choices back to Fletch invariants when relevant: `CGO_ENABLED=0`, zero Node on the 99% path, zero reflection, and the modular monolith layout.
- Avoid marketing superlatives, hype, and emoji. Rarely use "simply" or "just".
- Run a `humanizer` pass on every new or edited page to strip AI-sounding prose: staged openers, "not X, it's Y" contrasts, forced triads, stock filler, dash overuse, and hollow one-line closers.

## Page Structure

- Include YAML frontmatter on docs-site pages with `title`, `description`, `seoTitle`, `ogTitle`, `ogSubtitle`, `ogImageAlt`, `package` or `packages`, and optional `badge` or `offline`.
- Start conceptual pages with `## Introduction` explaining the problem the feature removes.
- Follow with task-oriented `##` sections. Open each section with an imperative one-liner ("Scaffold a new project...", "Run `fletch gen`...") and place a fenced code block immediately after.
- Follow a progressive path: show the common case first, then options and escape hatches later.
- Use tabbed fences for multi-file examples (`tab="path/or/label"`).
- Use GitHub-style callouts sparingly: `> [!NOTE]`, `> [!TIP]`, `> [!WARNING]`, and `> [!DIAGNOSTIC]` (or `> [!DIAGNOSTIC: W0302]`). Always format diagnostic codes inline in backticks.
- Keep API docs lean. Point readers to `pkg.go.dev` via frontmatter `package`/`packages` (for the sidebar link) and concise summary tables on reference pages instead of sprawling generated API listings.

## Benchmarks & History

- Report current measured performance and clear comparisons only.
- Never reference internal wave numbers, milestones, sprint numbers, or RFC IDs.

## Terminology

| Use | Never use |
| --- | --- |
| `Fletch`, `Crest` (`.crest`), `Quiver`, `Nock`, `Sight`, `Tally`, `Pulse`, `Static`, `AI Kit` | Informal nicknames or uncapitalized module names in prose |
| `fletch gen` | `fletch generate` |
| `AGENTS.md` | `CLAUDE.md` |
| `CGO_ENABLED=0`, zero-Node default | Vague "pure native" or "no JS" claims |

## Reference

- Templates, frontmatter, callouts, and before/after rewrites: `references/examples.md`

## Done when

- [ ] The page opens with one plain sentence naming the topic and its Go import path in backticks.
- [ ] Frontmatter (on docs-site pages) includes `title`, `description`, `seoTitle`, `ogTitle`, `ogSubtitle`, `ogImageAlt`, and `package`/`packages` where applicable.
- [ ] Task sections lead with an imperative one-liner followed immediately by code, ordered common-case first.
- [ ] Multi-file snippets use `tab="..."` fences, callouts are sparse, and diagnostic codes are in backticks.
- [ ] API surface links to `pkg.go.dev` rather than duplicating full signatures.
- [ ] Terminology matches the table (`fletch gen`, `AGENTS.md`, exact module names, Fletch invariants) and no internal wave/milestone/RFC references appear.
- [ ] A `humanizer` pass removed marketing language, emoji, "simply"/"just" padding, and AI-sounding phrasing.
