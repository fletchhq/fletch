package ax

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// MaxAgentsLines is the line budget of the generated AGENTS.md block,
// markers included.
const MaxAgentsLines = 150

const (
	agentsEnd     = "<!-- fletch:end -->"
	agentsBeginAt = "<!-- fletch:begin"
	// DocsIndexFile is where Sync writes the docs index, under the app root.
	DocsIndexFile = ".fletch/docs.index.json"
	// MCPServerName is the server name in .mcp.json and in tool references.
	MCPServerName = "fletch"
)

// SyncInput is what `fletch ax sync` generates its files from.
type SyncInput struct {
	// Version is the Fletch version, such as "0.1.0-dev".
	Version string
	// Module is the app's module path, when known.
	Module string
	// Report is the app's `fletch ax inspect` document, when the app could
	// be inspected. Skills then list its elements and presets.
	Report *InspectReport
	// Docs are the bundled docs to index; nil skips the index.
	Docs fs.FS
	// Modular selects the guidance for the modular layout (`modules/`,
	// `bootstrap/`). Sync sets it when the app root has either.
	Modular bool
	// Modules are the names of the app's modules; Sync reads them from
	// modules/*/module.go when nil.
	Modules []string
}

// MarkerVersion is the release a version belongs to, as written in the
// AGENTS.md begin marker: "0.1.0-dev" gives "v0.1.0".
func MarkerVersion(version string) string {
	v, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	return "v" + v
}

// Topic is one generated skill.
type Topic struct {
	Name    string
	Trigger string
	Docs    []string
	Tools   []string
	Rules   []string
}

// Topics are the generated skills, in AGENTS.md order.
var Topics = []Topic{
	{
		Name:    "live-components",
		Trigger: "Use when building or changing a Live page or component: a .crest view with its Go state, actions, and signals.",
		Docs:    []string{"live-components", "crest-templates"},
		Tools:   []string{"components", "routes", "live_state", "last_error"},
		Rules: []string{
			"A page is a Go type with `Mount(*live.Ctx) error` plus a `.crest` file of the same name in the same package; mount it with `fletch.MountLive(r, name, path, fn)`.",
			"Actions are methods taking `context.Context` and, optionally, one typed input pointer whose type has `Authorize`.",
			"Client-only state is `live.Local[T]`; state the server also reads is `live.Shared[T]`. Templates use them as `$name`.",
			"Lists need a key: `{for _, t := range c.Items key t.ID}`.",
			"Run `fletch gen` after editing a `.crest` file; never edit `_crest.go` by hand.",
			"Keep state that must survive a server restart in `Recover(*live.Ctx, live.Recovery)`.",
		},
	},
	{
		Name:    "multi-node",
		Trigger: "Use when running Fletch on more than one node, choosing a pub/sub or session backend, or gating a deploy on Live state changes.",
		Docs:    []string{"multi-node", "live-components"},
		Tools:   []string{"state_plan", "live_state", "jobs"},
		Rules: []string{
			"Route each Live session to one node (cookie or IP affinity); a session that lands elsewhere calls `Recover`.",
			"Fan out events across nodes with `pubsub/postgres` (Postgres, no extra infra, consumer groups) or `pubsub/nats` (JetStream, high fan-out).",
			"Share sessions and cache through `auth/redis` and `cache/redis`; run jobs on `quiver/postgres` or `quiver/sqs` so any node can work the queue.",
			"A restart or failover drops in-memory sessions; tabs rejoin through `Mount` + `Recover` whatever the plan says. `fletch state plan --fail-on-remount` flags state-shape changes that `Recover` may not handle.",
			"After a release record the baseline with `fletch state plan --write-manifest` and commit `.fletch/state-manifest.json`.",
		},
	},
	{
		Name:    "modules",
		Trigger: "Use when adding a feature, a module, or code that crosses modules: routes, handlers, services, views, jobs, events, or policies.",
		Docs:    []string{"modules"},
		Tools:   []string{"ax_inspect", "check"},
		Rules: []string{
			"Each domain is a vertical slice in `modules/<name>/` (`module.go`, `routes.go`, `handlers.go`, `service.go`, `schema.go`, `store.go`, `views/`, `jobs.go`, `events.go`, `policy.go`). Its `Register(a *fletch.App) error` adds routes, job handlers, and subscriptions; `bootstrap/app.go` mounts it with `app.Mount(...)`.",
			"Generate parts instead of copying: `fletch make module|handler|live|job|command|policy|migration|seeder <name>`.",
			"Other modules use a module's exported Service and events, never its `store.go`, `schema.go`, or tables; `fletch check` reports W0510 and W0511 for that, and W0512 for a module `bootstrap/app.go` does not mount.",
			"`fletch ax inspect modules` lists each module's tables, routes, job kinds, topics, policies, and whether it is mounted.",
		},
	},
	{
		Name:    "data-and-migrations",
		Trigger: "Use when changing the database schema, writing migrations, or querying data.",
		Docs:    []string{"data-and-migrations"},
		Tools:   []string{"schema", "query"},
		Rules: []string{
			"Each module declares its tables in `modules/<name>/schema.go` with the Nock schema DSL (shared ones in `database/schema.go`). Run `fletch db generate <name>` to diff them against `database/migrations/snapshot.json` and write a migration, then `fletch gen` to refresh `schema_gen.go`. Never edit an applied migration.",
			"Hand-written SQL (extensions, triggers, backfills) goes in `fletch make migration <name> --sql`; `db generate` never touches it. Each file has `-- +fletch up` and `-- +fletch down` sections.",
			"`fletch db migrate|rollback|status|fresh|seed` run the built-in migrator on SQLite and Postgres (`--dsn`, else `DATABASE_URL`, else `storage/app.db`); no external tool.",
			"Query with the typed builder over the `schema_gen.go` columns: `nock.Select`, `nock.Insert`, `nock.Update`, `nock.Delete`, `nock.All[T]`, `nock.One[T]`; `nock.Raw` is the escape hatch. Load relations with `nock.Preload`, never in a loop.",
			"Match errors with `errors.Is` against `nock.ErrNotFound`, `nock.ErrUniqueViolation`, and `nock.ErrForeignKey`.",
			"`modules/<name>/schema_gen.go` is generated and committed; `fletch check` reports W0513 when the schema and the snapshot differ.",
			"Use the `query` tool for read-only checks; it runs in a read-only transaction.",
		},
	},
	{
		Name:    "auth-and-inputs",
		Trigger: "Use when adding a route, a typed input, an action input, or any authorization rule.",
		Docs:    []string{"routing-and-auth"},
		Tools:   []string{"routes", "check"},
		Rules: []string{
			"Every typed input implements `Authorize(context.Context) error` or embeds `fletch.Public` (`router.Public` without the meta-module) to say on purpose that anyone may call it.",
			"Bind fields with tags: `path`, `query`, `form`, `json`, `validate`. Run `fletch gen` to write the `_bind.go` binder.",
			"`Authorize` that only returns nil is a smell (W0207); embed `fletch.Public` instead.",
			"Route names are unique; patterns start with `/` and a `{param}` fills a whole segment (W01xx).",
			"`fletch check --json` reports W02xx when an input has no `Authorize`.",
		},
	},
	{
		Name:    "jobs-and-schedule",
		Trigger: "Use when adding background jobs, retries, or periodic schedules.",
		Docs:    []string{"jobs-and-schedule"},
		Tools:   []string{"jobs", "logs"},
		Rules: []string{
			"A job's args type implements `Kind() string` on the struct value; register a worker with `quiver.Handle(q, func(ctx, job *quiver.Job[T]) error)`; return `quiver.Discard(err)` for failures a retry cannot fix and `quiver.Snooze(d)` to run later without using an attempt.",
			"Enqueue with `quiver.Enqueue(ctx, q, args, quiver.In(d))`, inside a transaction with `quiver.EnqueueTx`; typed schedules use `quiver.Schedule(q, name, spec, func() T)`, function schedules `quiver.Every(q, name, spec, fn)`.",
			"Workers must be idempotent: a job may run again after a crash.",
			"Tests move time with `tk.Clock.Advance` and run work with `tk.Jobs.RunDue(ctx)`; never sleep.",
			"`fletch jobs list|stats|retry|cancel|pause|resume` manages the queue from the app root; `fletch ax inspect jobs` lists the kinds with a handler and the schedules.",
		},
	},
	{
		Name:    "testing",
		Trigger: "Use when writing or running tests for routes, Live pages, jobs, events, or mail.",
		Docs:    []string{"testing"},
		Tools:   []string{"check", "last_error"},
		Rules: []string{
			"`testkit.New(t, ...)` builds an in-process app with in-memory fakes and a virtual clock; no port, Docker, or Node. An app that builds its own `*fletch.App` uses `testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {...})` and passes `d.Options()` to `fletch.New`.",
			"HTTP: `tk.Get`, `tk.PostJSON`, `tk.PostForm`. Live: `tk.Live(path)` then `Click`, `Fill`, `Submit`, and `Expect()`.",
			"Databases: `testkit.WithMigrations(os.DirFS(\"../../database/migrations\"))` gives each test its own migrated in-memory SQLite as `tk.DB`, and `tk.Nock` for the query builder; build the template once per package with `testkit.NewTemplate` and `testkit.WithTemplate`.",
			"`quiver.EnqueueTx` works in tests on a `tk.Nock` or `tk.DB` transaction; committed jobs run on the next `tk.Jobs.RunDue(ctx)`.",
			"Mail lands in `tk.Mail`; storage, cache, pub/sub, and sessions are `tk.Storage`, `tk.Cache`, `tk.PubSub`, and `tk.Sessions`.",
			"Run `go test ./...` and `fletch check --json` before calling a change done.",
		},
	},
	{
		Name:    "config-and-credentials",
		Trigger: "Use when adding a setting, reading config, handling a secret, or changing an environment.",
		Docs:    []string{"config"},
		Tools:   []string{"ax_inspect", "check"},
		Rules: []string{
			"Settings live in a typed struct in `config/` loaded with `config.Load[T]`; values come from `config/*.yaml`, `config/environments/<env>.yaml`, encrypted credentials, `.env`, and the environment, each layer over the last.",
			"Secrets go in encrypted credentials (`fletch credentials init|edit|show`) or the environment, typed as `config.Secret`; never in YAML or code. Commit `config/credentials.yaml.enc`, never `config/master.key`.",
			"`fletch config show` prints each value with its source (secrets masked); `fletch config check --json` validates the YAML, interpolation, and credentials; `fletch check` reports W06xx for config it cannot load.",
			"`fletch config env-example --write` refreshes `.env.example` after adding a setting.",
		},
	},
	{
		Name:    "storage",
		Trigger: "Use when storing files or uploads, adding a storage disk, or serving stored objects.",
		Docs:    []string{"storage"},
		Tools:   []string{"ax_inspect"},
		Rules: []string{
			"Named disks are configured in `config/storage.yaml` (or a `storage:` block in `config/app.yaml`); reach them with `app.StorageManager().Disk(name)`, the default with `app.Storage()`.",
			"Keys are relative and slash-separated; match `storage.ErrNotFound` and `storage.ErrInvalidKey` with `errors.Is`.",
			"`fletch storage ls|stat|put|get|rm|sign [--disk <name>]` manages objects from the CLI; `fletch ax inspect storage` lists the disks with their providers and redacted settings.",
		},
	},
	{
		Name:    "pubsub-and-events",
		Trigger: "Use when publishing or handling domain events, fanning out to Live pages, or choosing a pub/sub backend.",
		Docs:    []string{"pubsub"},
		Tools:   []string{"ax_inspect"},
		Rules: []string{
			"Declare a module's events in `events.go` as `pubsub.NewTopic[T](\"<module>.<event>\")`; publish with `pubsub.Publish(ctx, app.PubSub(), topic, evt)`, or `pubsub.PublishTx` inside a database transaction.",
			"`pubsub.Subscribe` delivers to every replica (Live, cache invalidation); add `pubsub.WithGroup(name)` so one replica per group handles a domain event. `pubsub.SubscribePattern` takes wildcards such as `orders.*`.",
			"Handlers take `(ctx, *pubsub.Message[T])` and must be idempotent; subscribe in the module's `Register`.",
			"`fletch ax inspect pubsub` lists the broker, its capabilities, and the subscribed topics and groups.",
		},
	},
	{
		Name:    "assets-and-styles",
		Trigger: "Use when changing CSS, Tailwind classes, JavaScript entry points, or static files.",
		Docs:    []string{"assets-and-images"},
		Tools:   []string{"ax_inspect", "check"},
		Rules: []string{
			"Sources live under `resources/` (`assets/` in older apps); templates reference them with `asset(\"css/app.css\")`. A missing file is W0401.",
			"`fletch assets build` fingerprints, minifies, and compresses them into `public/dist/` with a manifest; commit nothing in `public/dist/`.",
			"Tailwind v4 is pinned and SHA-256 checked; a stylesheet that starts with `@import \"tailwindcss\";` uses it.",
			"Never build class names from strings (`text-{color}-600`): Tailwind cannot see them.",
			"`fletch dev` swaps CSS in the browser without a reload; the production build fingerprints and compresses.",
		},
	},
	{
		Name:    "images-and-uploads",
		Trigger: "Use when showing images, adding image presets, or handling uploads.",
		Docs:    []string{"assets-and-images"},
		Tools:   []string{"ax_inspect"},
		Rules: []string{
			"Render images with `<f:img src=... preset=... alt=...>`; `preset` must be a defined preset name.",
			"Presets are Go values shared by `app.go` and `fletch.plugins.go`; add widths there, not in templates.",
			"Uploads go to the storage subsystem (`app.Storage()`); reference them with `images.Stored(key)`.",
		},
	},
	{
		Name:    "crest-plugins",
		Trigger: "Use when adding, configuring, or writing a Crest element plugin (<f:icon>, <f:img>, <f:markdown>, or your own).",
		Docs:    []string{"crest-plugins"},
		Tools:   []string{"ax_inspect", "check"},
		Rules: []string{
			"Plugins are listed in `fletch.plugins.go` (`//go:build fletchbuild`); the CLI builds `.fletch/bin/compiler` from it.",
			"Attributes are checked against the element's `ElementSpec` (W0331); static-only attributes need constants (W0332).",
			"Plugin output must be deterministic; `fletch check --cold-plugins` reports W0343.",
			"Artifacts go to `assets/gen/` and are committed.",
		},
	},
}

// RenderAgentsBlock renders the generated AGENTS.md block, markers included.
func RenderAgentsBlock(in SyncInput) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("<!-- fletch:begin %s -->", MarkerVersion(in.Version))
	line("## Fletch")
	line("")
	mod := ""
	if in.Module != "" {
		mod = fmt.Sprintf(" (module `%s`)", in.Module)
	}
	line("This app uses Fletch %s%s. `fletch ax sync` writes this block; edit outside the markers.", in.Version, mod)
	line("")
	line("### Layout")
	line("")
	layout := []string{
		"`main.go` calls `bootstrap.App().Main(ctx)`; `bootstrap/app.go` loads `config/`, opens the Nock database, and mounts each module with `app.Mount(...)`",
		"`modules/<name>/`: one vertical slice with `module.go`, `routes.go`, `handlers.go`, `service.go`, `schema.go`, `schema_gen.go`, `store.go`, `views/`, `jobs.go`, `events.go`, `policy.go`, and tests",
		"`config/`: the typed config struct and `*.yaml` (`environments/<env>.yaml`, `storage.yaml`), encrypted `credentials.yaml.enc`",
		"`database/`: `migrations/` (SQL with `-- +fletch up|down`, `snapshot.json`), `seeders/`, optional shared `schema.go`",
		"`ui/`: shared UI: `ui/layouts/` page shells (`<slot:head>`, `<slot:scripts>`), `ui/components/` Crest primitives, `ui/partials/` app fragments such as the nav, `ui/emails/` Crest email templates (render with `mail.RenderHTML` from `mailer/`); domain views stay in `modules/<name>/views/`",
		"`commands/`: app commands (`commands_gen.go` is generated); `resources/`: CSS and JS; `public/`, `storage/`, `tests/`",
		"`fletch.plugins.go`: Crest plugins; `.fletch/`: local cache and `scaffold.json`, gitignored except `state-manifest.json`",
	}
	if !in.Modular {
		layout = []string{
			"Older layout: `cmd/<name>/main.go` or `main.go` calls `app.New().Main(ctx)`; `app/app.go`: `fletch.New(...)` with `With*` options; `fletch new` writes the modular layout",
			"`app/routes.go`: every route; `app/api/`: JSON handlers and their typed inputs",
			"`app/pages/`, `app/components/`: Live pages and components, `x.go` + `x.crest` (+ generated `x_crest.go`)",
			"`app/jobs/`: Quiver job args and workers; `app/presets/`: image presets; `app/commands/`: app commands",
			"`db/schema.sql`, `db/migrations/`, `db/models/` (generated)",
			"`assets/` (`app.css`, `js/`, `img/`, `icons/`, `static/`, `gen/`); `fletch.plugins.go`: Crest plugins",
			"`.fletch/`: local cache, gitignored except `state-manifest.json`; `data/`: local SQLite and uploads, gitignored",
		}
	}
	for _, l := range layout {
		line("- %s", l)
	}
	line("")
	line("### Conventions")
	line("")
	generated := "`_crest.go`, `_bind.go`, `schema_gen.go`, `commands_gen.go`"
	if !in.Modular {
		generated = "`_crest.go`, `_bind.go`, `db/models/`, `assets/gen/`"
	}
	for _, l := range []string{
		"Pure Go: `CGO_ENABLED=0`, no Node.",
		"Every typed input has `Authorize(ctx) error` or embeds `fletch.Public`.",
		"Generated files (" + generated + ") are committed. Run `fletch gen`; never edit them.",
		"Diagnostics share one shape (`code`, `severity`, `file`, `line`, `col`, `message`, `hint`, `fix`); every `--json` command reports failures as `{\"error\":{\"code\",\"message\",\"hint\"}}`.",
		"Before calling a change done: `fletch check --json` and `go test ./...`.",
	} {
		line("- %s", l)
	}
	line("")
	line("### Commands")
	line("")
	commands := []string{
		"`fletch dev`: run with rebuild on save, CSS swap, an error overlay, and the dev dashboard",
		"`fletch build [--json]`: generate, build assets, and compile the app with `CGO_ENABLED=0`; `fletch mod sync`: point go.mod at a local Fletch checkout",
		"`fletch make module|handler|live|job|command|policy|migration|seeder <name>`: generate a module or one of its parts",
		"`fletch db generate <name>`: migration from the schema diff; `fletch db migrate|rollback|status|fresh|seed [--json]`: built-in migrator",
		"`fletch gen`: Crest, Nock `schema_gen.go`, binders, and command wiring; `fletch gen openapi` writes `openapi.json`",
		"`fletch check --json`: route, auth, template, asset, module-boundary, schema-drift, OpenAPI, and config checks",
		"`fletch config show|check|env-example`, `fletch credentials init|edit|show`: layered config and encrypted secrets",
		"`fletch storage ls|stat|put|get|rm|sign [--disk <name>]`: the configured storage disks",
		"`fletch jobs list|stats|retry|cancel|pause|resume`: the job queue",
		"`fletch assets build`: the production asset build into `public/dist/`",
		"`fletch <app command> [args]`: run an app command (built-in `serve`, `migrate`, `work`, `routes`, or one from `commands/`); `fletch app <command>` when it shares a name with a fletch command; `fletch help` lists them",
	}
	if !in.Modular {
		commands[3] = "`fletch db diff <name>` (Atlas, from `db/schema.sql`); `fletch db migrate|status`; `fletch db generate` once the app declares Nock schemas"
	}
	commands = append(commands,
		"`fletch state plan [--fail-on-remount]`: what a deploy does to live sessions (see `multi-node` docs)",
		"`fletch island build <name>`: build a TinyGo island under `islands/` and check its size budget",
		"`fletch lsp`: the Crest language server for editors (wraps gopls); `fletch docs search \"<query>\"`: bundled docs for this version",
		"`fletch ax inspect [section] [--json]`: one of all, subsystems, routes, live, jobs, pubsub, storage, config, modules, schema, openapi, assets, images, elements, commands; `fletch ax sync` rewrites these files",
	)
	for _, l := range commands {
		line("- %s", l)
	}
	line("")
	line("### Tools")
	line("")
	line("Use the CLI form: it works the same in every client. The MCP tool of the same name is on server \"%s\" (`.mcp.json`).", MCPServerName)
	line("")
	line("| CLI | MCP | Needs | Returns |")
	line("| --- | --- | --- | --- |")
	for _, t := range Tools() {
		line("| `fletch inspect %s --json` | %s | %s | %s |", t.Name, mcpRef(t.Name), t.Needs, t.Summary)
	}
	if rep := in.Report; rep != nil || len(in.Modules) > 0 {
		line("")
		line("### Active setup")
		line("")
		if len(in.Modules) > 0 {
			line("- Modules: %s", codeList(in.Modules))
		}
		if rep != nil {
			names := make([]string, 0, len(rep.Subsystems))
			for name := range rep.Subsystems {
				names = append(names, name)
			}
			slices.Sort(names)
			parts := make([]string, len(names))
			for i, name := range names {
				parts[i] = name + "=" + rep.Subsystems[name].Provider
			}
			line("- Subsystems: %s", orNone(parts))
			if rep.Config != nil && rep.Config.Env != "" {
				line("- Config environment: `%s` (%d files)", rep.Config.Env, len(rep.Config.LoadedFiles))
			}
			if si := rep.Subsystems["storage"]; len(si.Disks) > 0 {
				disks := make([]string, len(si.Disks))
				for i, d := range si.Disks {
					disks[i] = "`" + d.Name + "` (" + d.Provider
					if d.Name == si.Default {
						disks[i] += ", default"
					}
					disks[i] += ")"
				}
				line("- Storage disks: %s", strings.Join(disks, ", "))
			}
			if rep.Jobs != nil && len(rep.Jobs.Kinds) > 0 {
				line("- Job kinds: %s", codeList(rep.Jobs.Kinds))
			}
			if rep.PubSub != nil && len(rep.PubSub.Topics) > 0 {
				line("- Pub/sub topics: %s", codeList(rep.PubSub.Topics))
			}
			tags := make([]string, len(rep.Elements))
			for i, e := range rep.Elements {
				tags[i] = "`<" + e.Tag + ">`"
			}
			line("- Elements: %s", orNone(tags))
			if rep.Images != nil {
				presets := make([]string, len(rep.Images.Presets))
				for i, p := range rep.Images.Presets {
					presets[i] = "`" + p.Name + "`"
				}
				line("- Image presets: %s", orNone(presets))
			}
			var cmds []string
			for _, c := range rep.Commands {
				if !c.BuiltIn && !c.Hidden {
					cmds = append(cmds, "`"+c.Name+"`")
				}
			}
			if len(rep.Commands) > 0 {
				line("- App commands: %s", orNone(cmds))
			}
		}
	}
	line("")
	line("### Skills")
	line("")
	for _, t := range Topics {
		line("- `.agents/skills/%s/SKILL.md`: %s", t.Name, t.Trigger)
	}
	line("%s", agentsEnd)
	return b.String()
}

func mcpRef(tool string) string { return fmt.Sprintf("%s (MCP server %q)", tool, MCPServerName) }

func codeList(s []string) string {
	parts := make([]string, len(s))
	for i, x := range s {
		parts[i] = "`" + x + "`"
	}
	return orNone(parts)
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// MergeAgents puts block into an AGENTS.md, replacing an earlier generated
// block and keeping every byte outside the markers. With no block yet, it
// appends one.
func MergeAgents(existing []byte, block string) ([]byte, error) {
	start := bytes.Index(existing, []byte(agentsBeginAt))
	if start < 0 {
		if bytes.Contains(existing, []byte(agentsEnd)) {
			return nil, errors.New("ax: AGENTS.md has " + agentsEnd + " but no begin marker")
		}
		out := slices.Clone(existing)
		if len(out) > 0 {
			if !bytes.HasSuffix(out, []byte("\n")) {
				out = append(out, '\n')
			}
			out = append(out, '\n')
		}
		return append(out, block...), nil
	}
	rel := bytes.Index(existing[start:], []byte(agentsEnd))
	if rel < 0 {
		return nil, errors.New("ax: AGENTS.md has a fletch:begin marker but no " + agentsEnd)
	}
	end := start + rel + len(agentsEnd)
	out := slices.Clone(existing[:start])
	switch rest := existing[end:]; {
	case bytes.HasPrefix(rest, []byte("\r\n")):
		out = append(append(out, strings.TrimSuffix(block, "\n")...), "\r\n"...)
		end += 2
	case bytes.HasPrefix(rest, []byte("\n")):
		out = append(out, block...)
		end++
	default:
		out = append(out, block...)
	}
	return append(out, existing[end:]...), nil
}

// AgentsBlock returns the generated block of an AGENTS.md, markers included.
func AgentsBlock(agents []byte) (string, bool) {
	start := bytes.Index(agents, []byte(agentsBeginAt))
	if start < 0 {
		return "", false
	}
	rel := bytes.Index(agents[start:], []byte(agentsEnd))
	if rel < 0 {
		return "", false
	}
	return string(agents[start : start+rel+len(agentsEnd)]), true
}

// RenderSkill renders one topic's SKILL.md.
func RenderSkill(t Topic, rep *InspectReport) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("---")
	line("name: %s", t.Name)
	line("description: %s", yamlString(t.Trigger))
	line("---")
	line("")
	line("# %s", strings.ToUpper(t.Name[:1])+strings.ReplaceAll(t.Name[1:], "-", " "))
	line("")
	line("Generated by `fletch ax sync`; it is rewritten on every sync.")
	line("")
	line("## Rules")
	line("")
	for _, r := range t.Rules {
		line("- %s", r)
	}
	switch t.Name {
	case "crest-plugins":
		line("")
		line("## Registered elements")
		line("")
		if rep == nil {
			line("Run `fletch inspect ax_inspect --json` (section `elements`) to list them.")
		} else {
			for _, e := range rep.Elements {
				line("- `<%s>` (%s): %s", e.Tag, e.Mode, attrList(e.Attrs))
			}
		}
	case "images-and-uploads":
		line("")
		line("## Image presets")
		line("")
		if rep == nil || rep.Images == nil {
			line("Run `fletch inspect ax_inspect --json` (section `images`) to list them.")
		} else {
			for _, p := range rep.Images.Presets {
				line("- preset `%s`: widths %s", p.Name, ints(p.Widths))
			}
			if len(rep.Images.Presets) == 0 {
				line("No presets are defined.")
			}
		}
	}
	line("")
	line("## Tools")
	line("")
	for _, name := range t.Tools {
		line("- `fletch inspect %s --json`, or %s", name, mcpRef(name))
	}
	line("")
	line("## Docs")
	line("")
	for _, d := range t.Docs {
		line("- `fletch docs search \"<words>\"`, or read `%s.md` under `fletch docs path`", d)
	}
	return b.String()
}

func attrList(attrs []AttrInspect) string {
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		s := a.Name + " " + a.Type
		if a.Required {
			s += " (required)"
		}
		parts = append(parts, s)
	}
	return orNone(parts)
}

func ints(v []int) string {
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ", ")
}

func yamlString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// MergeMCPConfig adds the fletch server to a .mcp.json and keeps every
// other server and key.
func MergeMCPConfig(existing []byte) ([]byte, error) {
	cfg := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &cfg); err != nil {
			return nil, fmt.Errorf("ax: .mcp.json: %w", err)
		}
	}
	servers, _ := cfg["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers[MCPServerName] = map[string]any{"command": "fletch", "args": []string{"mcp"}}
	cfg["mcpServers"] = servers
	return marshal(cfg)
}

// ClaudeMD is the CLAUDE.md that points Claude Code at AGENTS.md.
const ClaudeMD = "@AGENTS.md\n"

// Sync writes AGENTS.md, CLAUDE.md (only when missing), the skills,
// .mcp.json, and the docs index under dir, and returns the files it wrote.
func Sync(dir string, in SyncInput) ([]string, error) {
	var wrote []string
	write := func(rel string, data []byte) error {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
		wrote = append(wrote, rel)
		return nil
	}
	read := func(rel string) ([]byte, error) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return b, err
	}

	if in.Modules == nil {
		in.Modules = appModules(dir)
	}
	if !in.Modular {
		in.Modular = len(in.Modules) > 0 || exists(filepath.Join(dir, "modules")) || exists(filepath.Join(dir, "bootstrap", "app.go"))
	}
	block := RenderAgentsBlock(in)
	if n := strings.Count(block, "\n"); n > MaxAgentsLines {
		return nil, fmt.Errorf("ax: generated AGENTS.md block is %d lines, over the %d-line budget", n, MaxAgentsLines)
	}
	old, err := read("AGENTS.md")
	if err != nil {
		return nil, err
	}
	agents, err := MergeAgents(old, block)
	if err != nil {
		return nil, err
	}
	if err := write("AGENTS.md", agents); err != nil {
		return nil, err
	}

	if _, err := os.Lstat(filepath.Join(dir, "CLAUDE.md")); errors.Is(err, fs.ErrNotExist) {
		if err := write("CLAUDE.md", []byte(ClaudeMD)); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	for _, t := range Topics {
		if err := write(".agents/skills/"+t.Name+"/SKILL.md", []byte(RenderSkill(t, in.Report))); err != nil {
			return nil, err
		}
	}

	oldMCP, err := read(".mcp.json")
	if err != nil {
		return nil, err
	}
	mcp, err := MergeMCPConfig(oldMCP)
	if err != nil {
		return nil, err
	}
	if err := write(".mcp.json", mcp); err != nil {
		return nil, err
	}

	if in.Docs != nil {
		ix, err := BuildDocIndex(in.Docs, in.Version)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(ix)
		if err != nil {
			return nil, err
		}
		if err := write(DocsIndexFile, b); err != nil {
			return nil, err
		}
	}
	return wrote, nil
}

// appModules lists the directories under dir/modules that hold a
// module.go, sorted.
func appModules(dir string) []string {
	entries, _ := os.ReadDir(filepath.Join(dir, "modules"))
	var out []string
	for _, e := range entries {
		if e.IsDir() && exists(filepath.Join(dir, "modules", e.Name(), "module.go")) {
			out = append(out, e.Name())
		}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
