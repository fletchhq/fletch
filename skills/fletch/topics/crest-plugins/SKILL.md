---
name: crest-plugins
description: "Use when adding, configuring, or writing a Crest element plugin (<f:icon>, <f:img>, <f:markdown>, or your own)."
---

# Crest plugins

Read when a change adds, configures, or writes a Crest element plugin.

## Rules

- Plugins are listed in `fletch.plugins.go` (`//go:build fletchbuild`); the CLI builds `.fletch/bin/compiler` from it.
- Attributes are checked against the element's `ElementSpec` (W0331); static-only attributes need constants (W0332).
- Plugin output must be deterministic; `fletch check --cold-plugins` reports W0343.
- Artifacts go to `assets/gen/` and are committed.

## Registered elements

<!-- fletch:report elements -->
Run `fletch inspect ax_inspect --json` (section `elements`) to list them.
<!-- fletch:report-end -->

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show crest-plugins`

## Done when

- [ ] The plugin is listed in `fletch.plugins.go` and `fletch ax inspect elements` shows it.
- [ ] `fletch check --cold-plugins --json` reports no W0331, W0332, or W0343.
