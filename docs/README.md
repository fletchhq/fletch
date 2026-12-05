# Fletch docs

These docs ship with the `github.com/fletchhq/fletch` module, so the copy in your module cache matches the version in your `go.mod`.

- `fletch docs` lists these topics and `fletch docs show <topic>` prints one.
- `fletch docs path` prints this directory for the Fletch version the app uses.
- `fletch docs search "keyed list"` searches them offline (BM25). `fletch ax sync` writes the index to `.fletch/docs.index.json`.
- Agents can call the `docs_search` tool: `fletch inspect docs_search --json` or MCP server "fletch".
- The docs of every `github.com/fletchhq` module in the app's `go.mod` join these as `<module>/<topic>`; see [Ecosystem modules](#ecosystem-modules).

| Doc | Covers |
| --- | --- |
| `quickstart.md` | Build a first feature end to end: module, Nock schema, typed form route, Crest view, test |
| `project-structure.md` | The modular monolith layout, top-level directories, and what `fletch check` enforces |
| `forms-and-uploads.md` | Typed binding for path, query, form, JSON and multipart inputs, validation, file uploads |
| `emails-and-mailers.md` | `mail`: the `Mailer` interface, Crest-rendered HTML, retries, the in-memory outbox and Mail panel |
| `alpine-and-live.md` | Alpine.js with Live: the `alpine` package, the `$fletch` bridge, CSP builds |
| `nock.md` | Nock database toolkit guide: schema DSL, migration generator, migrator, typed query builder |
| `deployment.md` | Production builds, graceful shutdown, readiness probes, migration locking, workers |
| `crest-templates.md` | `.crest` syntax, expressions, control flow, components, slots |
| `live-components.md` | Live pages: Mount, actions, signals, forms, recovery |
| `alpine.md` | Opt-in Alpine.js: `fletch.WithAlpine`, `<f:alpine />`, CSP and standard builds, the `$fletch` Live bridge |
| `hosting.md` | Multi-domain hosting: `Host` groups, parameter hosts, `*` and fallthrough, forwarded headers, `fletch routes --host`, `fletch ax inspect hosts`, `W0800`–`W0804`, `*.<app>.localhost` and `*.<site>.test` in dev |
| `routing-and-auth.md` | Router, typed inputs, `Authorize`, sessions |
| `authentication.md` | Sessions and devices, Argon2id + login throttling, social OAuth & Apple Sign In, TOTP, WebAuthn passkeys, audited impersonation, `fletch make auth`, and post-quantum readiness |
| `crest-plugins.md` | Element plugins, `fletch.plugins.go`, `ElementSpec` |
| `data-and-migrations.md` | Nock: declarative `schema.go`, `fletch db generate\|migrate\|rollback\|status\|fresh\|seed`, typed query builder, SQLite and Postgres |
| `modules.md` | The modular monolith layout, `fletch.Module`, `app.Mount`, `fletch make`, `fletch check` module boundaries |
| `config.md` | `fletch/config`: layered typed configuration, YAML and env overlays, interpolation, encrypted credentials, `fletch config` and `fletch credentials`, Config panel |
| `jobs-and-schedule.md` | Quiver jobs and schedules: the short app-level guide |
| `quiver.md` | Quiver v2 reference: drivers, typed jobs, unique and transactional enqueue, queues, middleware, schedules, `fletch jobs` |
| `assets-and-images.md` | Asset pipeline, Tailwind, images and presets |
| `testing.md` | `testkit`: in-process apps, Live driver, virtual clock |
| `cli-and-ax.md` | Every `fletch` command: `new`, `dev`, `build`, `make`, `gen`, `check`, `db`, `config`, `credentials`, `storage`, `jobs`, `upgrade`, `mod sync`, `tls`, `dns`, `link`, `proxy`, `ax`, `mcp`, `lsp`, `island`, `docs`; the terminal output and the app command line |
| `dev-dashboard.md` | v1.3 dev dashboard panels, `fletch.Dump`, its security model, custom panels, local HTTPS and `*.test` DNS |
| `storage.md` | Storage v2: multi-disk `Manager`, optional interfaces and helpers, `Disk`/`Memory`, signed local disks, S3/R2/MinIO/Spaces, `storage/blob`, `storage/variants`, `storagetest`, `fletch storage`, Storage panel |
| `pubsub.md` | PubSub v2: topics, broadcast and consumer groups, patterns, `PublishTx` and outbox, backends (memory, Postgres, NATS, SNS, Redis), Events panel |
| `multi-node.md` | Sticky routing, pub/sub and session backends, deploy gating |
| `benchmarks.md` | Measured numbers, Tier 3 island size budget |
| `security.md` | v1.0 security review, Autobahn conformance, fuzzing |
| `stability.md` | v1.0 semver guarantee, what is frozen, optional interfaces |

## Ecosystem modules

These modules live in their own repositories and ship their own docs and agent skills. They depend on Fletch's leaf modules; Fletch does not depend on them.

| Module | What it is | Docs and skill |
| --- | --- | --- |
| [`github.com/fletchhq/sight`](https://github.com/fletchhq/sight) | Sight: admin panels over Nock tables, plugins, `sighttest` (was `fletch/admin`) | `sight/sight`, `sight/plugins`; skill `sight` |
| [`github.com/fletchhq/aikit`](https://github.com/fletchhq/aikit) | AI SDK: providers, tools, MCP, agents, Converse bots, evals (was `fletch/ai`) | `aikit/ai`, `aikit/mcp`, `aikit/agents`, `aikit/converse`; skills `ai`, `mcp`, `agents`, `converse` |
| [`github.com/fletchhq/domains`](https://github.com/fletchhq/domains) | Custom domains: normalization, cached resolver, TLS ask, DNS verification (was `fletch/domains`) | `domains/domains`; skill `domains` |
| [`github.com/fletchhq/tally`](https://github.com/fletchhq/tally) | Billing: `tally/stripe` (was `fletch/billing/stripe`) | `tally/stripe`; skill `tally` |

`fletch docs list`, `fletch docs show <module>/<topic>`, `fletch docs search`, and `fletch mcp` read the docs of each one the app's `go.mod` resolves, from the module cache at the pinned version. `fletch ax sync` and `fletch upgrade` write their skills to `.agents/skills/`, list them in `AGENTS.md`, rewrite them in place when the module is upgraded, and remove them when it leaves `go.mod`. Skills without the `fletch:managed` marker are never touched.
