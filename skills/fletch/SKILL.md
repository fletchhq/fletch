---
name: fletch
description: "Use when working in a Go app built on Fletch (fletch.page), or with Crest, Nock, Quiver, or another Fletch module on its own."
---

# Fletch

Read when the code imports `fletch.page` or a module under it, or has `.crest` files.

This skill routes to one topic skill per task. Read the topic that matches the change before editing, and only that one unless the change crosses topics.

## First steps

- Pure Go: `CGO_ENABLED=0`, no Node on the default path.
- The CLI: `go install fletch.page/fletch@latest`. Apps on Fletch before v0.5.0 import `github.com/fletchhq/fletch`; v0.5.0 and later import `fletch.page`.
- In an app, `AGENTS.md` holds a generated block with the layout, commands, and tools of the Fletch version it pins. `fletch ax sync` rewrites that block and the topic skills under `.agents/skills/`.
- `fletch docs search "<words>"` searches the docs of the pinned version; `fletch docs show <topic>` prints one.
- Static sites (`fletch.page/static`): `fletch new <name> --site` scaffolds one; `fletch dev` reloads on `content/` edits; `fletch export --target <host>` writes `dist/`. See `fletch docs show cli-and-ax`.
- Split deploy (static site + Fletch backend): `fletch.WithStaticFrontend` serves Live pages at `/_fletch/live/*` to the site's origins; keep `FLETCH_BUILD_ID` (`fletch.BuildID()`) equal on both sides and run `fletch export --verify-backend`. See `fletch docs show deployment`.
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
| Images and image presets | [images-and-uploads](topics/images-and-uploads/SKILL.md) |
| CSS, JavaScript pipelines, Alpine.js, strict CSP | [alpine-and-assets](topics/alpine-and-assets/SKILL.md) |
| Crest element plugins | [crest-plugins](topics/crest-plugins/SKILL.md) |
| Several domains, tenant subdomains, custom domains, proxies | [hosting-and-domains](topics/hosting-and-domains/SKILL.md) |
| More than one node, deploys that touch Live state | [multi-node](topics/multi-node/SKILL.md) |

## Ecosystem modules

Admin panels, AI, custom domains, and billing live in their own repositories: `fletch.page/sight`, `fletch.page/aikit`, `fletch.page/domains`, and `fletch.page/tally`. Each ships its own skills and docs. When the app's `go.mod` requires one, `fletch ax sync` writes its skills to `.agents/skills/` beside these topics and lists them in `AGENTS.md`, and `fletch docs` serves its docs as `<module>/<topic>`, such as `fletch docs show sight/plugins`.

## Done when

- [ ] You read the topic skill for each area the change touches.
- [ ] Generated files were regenerated with `fletch gen`, not edited by hand.
- [ ] `fletch check --json` reports no new diagnostics and `go test ./...` passes.
