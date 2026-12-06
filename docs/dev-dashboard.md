# Dev dashboard and local HTTPS

In dev mode (`fletch dev`, `serve --dev`, or `FLETCH_DEV=1`) the app serves a dashboard on its own loopback port. It shows what the app is doing and lets you act on it: browse and query the database, run commands, retry jobs, read mail, tail logs, and inspect values you dump from code. It is embedded in the binary: no CDN, no Node. It never runs in production mode and is never mounted on the app's router.

Where it listens: `127.0.0.1` on the app's port plus 1000, or `--dashboard-addr`, `FLETCH_DASHBOARD_ADDR`, `fletch.WithDevDashboard(fletch.DevDashboard{Addr: ...})`, in that order. A busy port moves it to the next free one. `--no-dashboard`, `FLETCH_NO_DASHBOARD=1`, or `DevDashboard{Disabled: true}` turn it off.

## Panels

The sidebar groups the panels as the table below does: App, Data, Runtime. Panels you add yourself come last, under Panels.

| Group | Panel | Shows and does |
| --- | --- | --- |
| App | Overview | App, versions, uptime, goroutines, memory, URLs, counts, every subsystem's provider, and a status strip for database, queue, mail, and TLS (`ok`, `warn`, `error`, or `off`). |
| App | Routes | Every route and mount with method, name, kind, and handler. Searchable; GET routes without parameters link to the app. |
| App | Config | The app's layered configuration, read-only: the environment, the files that were read, and a table of every value with its source (`default`, `yaml`, `credentials`, `dotenv`, `env`, `provider`) and env var. Searchable by path, source, or env var. Secrets show as `[REDACTED]` with a lock. Empty until the app passes its report to `fletch.WithConfigReport`. See [config.md](config.md). |
| Data | Database | SQLite and Postgres. Tables with row counts; a table view with columns, indexes, sorting, paging (50 rows by default, 200 at most), and a text filter; a SQL runner with history; and the migrations directory with a button that applies the pending migrations. |
| Data | Storage | Every disk of `app.StorageManager()` (a lone `WithStorage` store is the disk `default`): provider, capabilities, and redacted settings. Browse by prefix with breadcrumbs, 200 objects a page with Load more, and open an object for its metadata (size, type, modified, ETag, SHA-256, cache control), a preview (raster images inline, text up to 64 KiB, nothing for other types), a signed URL generator with a TTL and a Copy button, Download, and Delete with confirmation. Upload form up to 20 MiB with key and visibility. See [storage.md](storage.md). |
| Data | Static | The last static export from `github.com/fletchhq/static` (`fletch export`): target, URL, base, CSP strategy, and when it ran; page, file, redirect, and header-rule counts, total size, and timings; every diagnostic with its code, severity, path, and hint; and the exported pages, redirects, and header rules. Read from `.fletch/static/last-export.json`, so it shows "No static export yet" until the first export. |
| Data | Jobs | The queue provider, handlers, and schedules. For queues that can list jobs: a chip per queue with its counts and a Pause/Resume toggle, tabs for all, pending, running, dead, completed, and cancelled jobs, and a drawer with queue, priority, tags, meta, payload, and error. Retry a dead or cancelled job, cancel a pending or running one, delete a job, purge by state and kind or queue, or run a schedule now. See [quiver.md](quiver.md). |
| Data | Events | The pub/sub Bus live: provider, capabilities, subscriptions, the last 500 events (publish, deliver, decode errors, subscribe) with payload, metadata, trace, latency, and errors, and a Publish test event form. See [pubsub.md](pubsub.md). |
| Data | Mail | Every message the dev outbox received: HTML in a sandboxed frame (desktop and mobile widths), text, headers, the raw RFC 5322 source, and attachments (filename, type, size). Search, delete, clear. |
| Runtime | Requests | The last 200 requests, live. Each has query, redacted headers, remote address, request ID, and the panic and stack of a recovered panic. Clearable. |
| Runtime | Logs | The last 500 `slog` records of any level, plus `log.Printf` output, filtered by level and text. The app's own log output is unchanged. |
| Runtime | Dumps | Values sent with `fletch.Dump`, with file, line, function, and request. |
| Runtime | Commands | The app's commands with usage and flags. Run one and watch stdout and stderr stream live, with its exit code. `serve` and `work` cannot run here. |

The dashboard works from the keyboard: a "Skip to content" link comes first; rows that open a detail drawer (requests, routes, events, jobs, storage objects) take Tab, then Enter or Space; tab strips are tablists with arrow-key, Home, and End navigation; `?` lists the shortcuts.

`GET /api/config` returns `{configured, env, loaded_files, entries}` for the Config panel: each entry has `path`, `value`, `source`, `env_var`, `secret`, `required`, and `is_default`. The handler masks secrets itself before it encodes, so no raw secret is on the wire; with no report attached it returns `{"configured": false, "env": "", "loaded_files": [], "entries": []}`.

The Storage panel's endpoints: `GET /api/storage/disks`; `GET /api/storage/objects?disk=&prefix=&delimiter=/&cursor=&limit=` (folders in `prefixes`, objects with full metadata, `next_cursor`); `GET /api/storage/object?disk=&key=` (metadata plus `preview_kind` of `image`, `text`, or `binary`, and `preview` text of at most 64 KiB); `GET /api/storage/object?...&raw=1` (the bytes); and the guarded `POST /api/storage/upload` (multipart with the text fields `disk`, `key`, `content_type`, `visibility` before the `file` part, or the raw object with those as query parameters; at most 20 MiB, else 413), `POST /api/storage/sign` (`{disk, key, ttl_seconds, method?, content_type?, max_size?}`; GET by default, PUT for an upload URL; at most 7 days; 400 when the disk cannot sign; a path-only URL is joined with the app's URL because the dashboard is on another port), and `DELETE /api/storage/object?disk=&key=`. Keys are validated like the store's own, so `..`, absolute, and empty parts are 400.

`raw=1` can never run an uploaded file's script on the dashboard's origin. Only `image/png`, `image/jpeg`, `image/gif`, and `image/webp` are sent inline; every other type, HTML and SVG included, is sent as `application/octet-stream` with `Content-Disposition: attachment`. Every raw response also carries `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'; sandbox`, and `Cross-Origin-Resource-Policy: same-origin`. The text preview is JSON and the page sets it with `textContent`.

`GET /api/static` returns `{"available": false, "path": ...}` (plus `error` for an unreadable report) before the first export, and the summary above once one exists.

`GET /api/panels` lists the panels; `/api/events` is a server-sent stream (`request`, `log`, `dump`, `mail`); the Events panel has its own, `/api/pubsub/stream`. Jobs, database, and commands have no push events and are refetched.

## fletch.Dump

```go
fletch.Dump(order, err)                    // anywhere
fletch.DumpCtx(r.Context(), order)         // also records the request ID
```

Both do nothing unless a dev dashboard is running: one atomic check, no formatting. Each value is kept as its type, its JSON (exported fields; absent for channels and funcs), and `%+v` text. The ring holds 200 entries.

## Security

The dashboard can run SQL and commands, so it is locked down:

- **Loopback only.** It binds to loopback and answers only `localhost`, `*.localhost`, `127.0.0.1`, and `[::1]` as `Host`. Any other `Host` gets 403, which blocks DNS rebinding. Behind `fletch proxy` it still sees a loopback `Host`.
- **CSRF token.** Each dashboard process mints one random token, returned in the `X-Fletch-CSRF-Token` header of every `/api/*` response and as `csrf_token` in the overview. Every `POST` or `DELETE` must send it as `X-Fletch-CSRF`, or it gets 403 with `"code": "csrf"`.
- **Origin checks.** A mutating request is refused when `Sec-Fetch-Site` is `cross-site` or `same-site`, or when `Origin` is not the request's own origin. Behind the proxy, the origin is `<X-Forwarded-Proto>://<X-Forwarded-Host>`, accepted only from a loopback peer. The dashboard never answers a CORS preflight.
- **CSP.** The page allows only same-origin scripts, no `eval`, no form posts, and no framing.
- **Mail HTML** is shown in an iframe with an empty `sandbox` and its own CSP: scripts never run.
- **Secrets are redacted** in the Requests panel: `Authorization` keeps its scheme, cookies keep only names, `X-Api-Key` is dropped.
- **Queries are not injectable by the UI.** Table, sort, and filter-column names must exist in the database and are quoted; filters are bound values. The SQL runner runs exactly what you type, so point the app at a development database.

## Custom panels

```go
fletch.New(fletch.WithDevDashboard(fletch.DevDashboard{
	Panels: []fletch.DevPanel{{
		ID:    "flags",
		Title: "Feature flags",
		Data:  func(r *http.Request) (any, error) { return flags.All(), nil },
	}},
}))
```

The data is served at `/api/flags` and shown as a table when it is a list of objects, as JSON otherwise. IDs are lower-case letters, digits, and `-`, and cannot be `panels`, `events`, `config`, `database`, `logs`, or `dumps`. A panel is read-only and runs only in dev mode.

## Local HTTPS and DNS

Fletch ships a pure-Go local CA, so HTTPS works in development without `mkcert`, OpenSSL, or Node. The CA, leaf certificates, and the list of linked sites live in `~/.fletch` (`$FLETCH_HOME`, or `$FLETCH_TLS_DIR` / `--store-dir` for the CLI). The CA is created on first use and is trusted only after you run `fletch tls trust`.

### Mode A: `https://<app>.localhost`, no DNS

```sh
fletch tls trust          # once per machine
fletch dev --https        # https://shop.localhost:3000
```

`*.localhost` resolves to loopback by itself, so there is nothing to configure. The leaf covers `<app>.localhost`, `*.<app>.localhost` (for `tenant.<app>.localhost`), `localhost`, `127.0.0.1`, and `::1`. `./app serve --dev --https` (or `FLETCH_HTTPS=1`) does the same without `fletch dev`. The dashboard stays on plain `http://localhost:<port+1000>`. `--https` outside dev mode is an error.

### Mode B: `https://<app>.test` on port 443

```sh
fletch tls trust
sudo fletch dns setup     # once: *.test -> loopback
sudo fletch proxy         # leave running; loopback :80 and :443
fletch dev                # in each app, then:
fletch link               # https://shop.test and https://dashboard.shop.test
```

`fletch proxy` terminates TLS for every linked site, redirects HTTP to HTTPS, proxies WebSockets and server-sent events, and answers DNS for the TLD on `127.0.0.1:53535`. `fletch link` and `fletch unlink` take effect without restarting it. On macOS `dns setup` writes `/etc/resolver/test`, which covers every name; on Linux and Windows it writes a marked block into the hosts file, which must be redone after linking a new app. `fletch dns teardown` and `fletch tls untrust` undo both. [cli-and-ax.md](cli-and-ax.md) lists every flag.

| | Mode A | Mode B |
| --- | --- | --- |
| URL | `https://shop.localhost:3000` | `https://shop.test` |
| Needs root | No | Once for `dns setup`, and for `fletch proxy` on ports 80 and 443 |
| Extra process | No | `fletch proxy` |
| Several apps on one port | No | Yes |
| Dashboard URL | `http://localhost:4000` | `https://dashboard.shop.test` |

Notes:

- A leaf is minted only for `localhost`, `*.localhost`, `*.test`, and loopback addresses, so a stray client cannot fill the store.
- TLS advertises HTTP/1.1 only, so Live WebSockets never meet HTTP/2 extended CONNECT.
- The CA key stays on your machine in `~/.fletch/ca`. Anyone who can read it can mint certificates your browser trusts: do not share or commit that directory, and run `fletch tls untrust` if you stop using Fletch.

## ProGrade UI

The dev dashboard uses a monochrome limestone and graphite design system built with CSS `light-dark()`, hairline borders, Inter and JetBrains Mono typography, and tabular numerics. It runs under a strict CSP with no inline scripts or `eval`, and includes a theme toggle for `system`, `light`, and `dark`.

## Request timeline

Opening a request in the Request Detail drawer loads its correlated timeline from `GET /api/requests/{id}`. All events recorded with the same `request_id` appear together:

- SQL queries
- Logs and dumps
- Sent mail
- Queued Quiver jobs
- Outbound HTTP calls
- Cache operations
- Crest page render timings
- RBAC gate decisions

The drawer includes a time-in-handler breakdown bar and a Copy as cURL action.

## Query insights

The Queries view pulls aggregated query telemetry from `GET /api/query-insights`:

- **Slow queries:** flagged against `DevDashboard.SlowQuery` (default `100ms`).
- **Duplicate and N+1 detection:** queries are grouped by normalized shape (displaying badges such as `14× duplicate`) with formatted SQL and bound arguments.
- **Opt-in `EXPLAIN` plans:** `POST /api/queries/explain` returns the database plan for a recorded query. The endpoint is restricted to the dev-only loopback server, requires a CSRF token and same-origin request, accepts only a single read-only `SELECT` or `WITH` statement, reuses the recorded arguments inside a rolled-back read-only transaction, and never runs `ANALYZE`.

## Grouped exceptions

Panics and recorded errors are grouped at `GET /api/exceptions` by fingerprint (error type plus top application frame). Each group tracks occurrence count, first and last seen timestamps, linked request IDs, and stack traces that separate application frames from framework and standard-library frames. Clear recorded groups with `POST /api/exceptions/clear`.

## Telemetry watchers

All watchers have zero overhead when no dev dashboard is running. General recorded spans can be queried by kind at `GET /api/spans?kind=`.

| Subsystem | API | Notes |
| --- | --- | --- |
| Outbound HTTP | `fletch.ObserveTransport(rt http.RoundTripper) http.RoundTripper`<br>`fletch.WrapHTTPClient(c *http.Client) *http.Client` | Redacts credential query parameters. |
| Cache | `fletch.ObserveCache(c cache.Cache) cache.Cache` | Default cache is observed automatically; wrap custom `WithCache` stores. |
| Quiver jobs & schedules | `app.JobObserver() quiver.Observer` | Default queue is observed automatically; pass to `quiver.WithObserver` for custom queues. Schedule run history is served at `GET /api/schedule-runs`. |
| RBAC gate decisions | `app.GateObserver() fletch.DecisionObserver` | Wire with `policy.Observe(app.GateObserver())`. |
| Crest page renders | `router.WithRenderObserver(fn)` | Wired automatically on typed HTML and page routes (two `time.Now` calls, zero allocations). |
