# Admin panels

`github.com/fletchhq/fletch/admin` builds back-office panels from typed Go definitions. A panel gives you an index with search, multi-column sort, filters, lenses, saved views, column toggles, pagination, and CSV export; a detail view with tabbed relation managers; create and edit forms; typed sync and queued actions; signed-token uploads; pure-SVG dashboard metrics; a `Cmd+K` command palette; and custom pages.

`admin` is an opt-in leaf module. It requires only other Fletch leaf modules and never pulls in root `github.com/fletchhq/fletch`. It builds pure Go with `CGO_ENABLED=0`, has no Node or npm build step, and ships with committed `*_crest.go` views and components. Its API is unfrozen in v1 (not in `testdata/api_freeze.txt`) and moves into [stability.md](stability.md) after real-world production usage.

## Panels and mounting

Create a panel with `admin.New(id, opts...)`, register resources, and mount it on a Fletch app or a standalone mux:

```go
panel := admin.New("admin",
	admin.WithBrand(admin.Brand{Name: "Meridian Supply"}),
	admin.WithPolicy(policy),           // *rbac.Policy, required
	admin.WithSubject(subjectForUser),  // func(ctx, userID) (rbac.Subject, error), required
	admin.WithTxAudit(admin.SQLAudit),  // audit rows commit with the write
	admin.WithMarkdown(renderMarkdown), // app-supplied sanitizing renderer
)
if err := panel.Register(ProductResource(), OrderResource(repo)); err != nil {
	return err
}
if err := fletch.MountAdmin(app, panel); err != nil { // serves /admin
	return err
}
```

`fletch.MountAdmin(app, panels...)` connects panels through structural interfaces (`AdminHost` and `AdminPanel`, with `Path`, `Handler`, `Adopt`, and `LiveHandlers()`), keeping root `fletch` free of an `admin` dependency. It hands each panel the app's Nock database, audit recorder, authenticator, and Alpine bundle unless the panel sets its own, validates every panel before mounting anything, and registers each panel's Live handlers with `app` so `App.EvictLiveBinding` ends sessions on logout and graceful shutdown closes them cleanly. Mount multiple panels on one app with `admin.WithPath("/partners")`.

### Panel options

| Option | Purpose |
| --- | --- |
| `WithPath(path)` | URL prefix for the panel (defaults to `/<id>`) |
| `WithBrand(admin.Brand{Name: ...})` | Panel display name and brand styling |
| `WithPolicy(*rbac.Policy)` | Required RBAC policy checked on every request and Live event |
| `WithSubject(fn)` | Required `func(ctx, userID) (rbac.Subject, error)` resolver |
| `WithDB(...)` | Nock database for repositories and default `NockState` |
| `WithAuth(...)` | Authenticator for standalone panels or overrides |
| `WithAudit(...)` | Audit recorder for standalone panels or overrides |
| `WithTxAudit(admin.SQLAudit)` | Writes audit records inside the database write transaction |
| `WithState(StateStore)` | Storage for saved views, column toggles, action runs, and upload ledger |
| `WithMarkdown(fn)` | App-supplied `func(string) (string, error)` sanitizing renderer for `Markdown` fields |
| `WithLoginURL(url)` | Redirect target for unauthenticated page requests |
| `WithCSRFSecret(...)` / `WithCSRFToken(...)` | CSRF source for standalone panels |
| `WithLiveOptions(...)` | Extra Live options; cannot override the event authorizer, CSRF token, session binding, layout, or SSE+POST transport |
| `WithDashboard(widgets...)` | Dashboard metrics and widgets |
| `WithNav(Group(...))` | Navigation groups and ordering |
| `WithClock(...)` | Clock override for tests |
| `WithQueue(...)` | Quiver queue for async actions |
| `WithPubSub(...)` | PubSub backend for live action progress across nodes |
| `WithStorage(...)` | `storage.Store` for `File` and `Image` fields |
| `WithImages(...)` | `images.Service` for `Image` fields |
| `WithImpersonation(im)` | Serves `POST <path>/_impersonation/exit` and its button in the impersonation banner |

Other panel methods: `panel.Register(resources...) error`, `panel.Permissions() []string` (every permission the panel checks), and `panel.InspectJSON() ([]byte, error)` (panel metadata for `fletch ax inspect admin`).

### Standalone mounting

Without Fletch, call `admin.Mount(mux, panels...)` on an `http.ServeMux`. It mounts each panel under its path and serves the shared Live and Alpine scripts once across all panels. For other routers, use `panel.Routes()` or `panel.Mount(r)` on a `router.Router`. A standalone panel must set `WithAuth` and a CSRF source (`WithCSRFSecret` or `WithCSRFToken`), and applies `admin.StrictCSP()`.

### Root Path on a Dedicated Host

To serve the admin panel at `/` on its own hostname, pass `admin.WithPath("/")` and mount it with `fletch.MountAdminHost`:

```go
fletch.MountAdminHost(app, "admin.example.com", panel)
```

Root-mounted panels emit clean single-slash URLs and scope the CSRF cookie to `/`. Reserved framework paths (`/healthz`, `/readyz`, `/metrics`, `/assets/`, and `/_fletch/*`) are preserved and never swallowed by the panel.

`admin.WithPath("/")` is rejected if passed to `fletch.MountAdmin(app, panel)` on a shared router, preventing the panel from shadowing your application's routes.

### Live transport

Panel pages talk to Live over SSE+POST only, never WebSocket. Every client write is a POST carrying the page's CSRF token. Live sessions bind to the authenticator's `BindingKey` (such as `auth.SessionCookie`), so logging out terminates active Live sessions.

## Resources, repositories, and fields

Define a resource from a Go row struct, an ID type, a repository, and fields:

```go
repo := admin.NockRepo[Product](Products, ProductID,
	admin.Scope(vendorScope),        // added to every query and write
	admin.Version(ProductUpdatedAt), // optimistic locking
)

admin.NewResource("products", repo,
	admin.Labels("Product", "Products"),
	admin.InGroup("Catalog"),
	admin.Icon("package"),
	admin.NavOrder(10),
).
	Key(func(p *Product) int64 { return p.ID }).
	Title(func(p *Product) string { return p.Name }).
	Fields(
		admin.Text("name", admin.Get(func(p *Product) string { return p.Name })).
			Col(ProductName).Required().Sortable().Searchable(),
		admin.Money("price_cents", admin.Get(func(p *Product) int64 { return p.PriceCents }), "USD").
			Col(ProductPrice).Min(0),
		admin.Money("cost_cents", admin.Get(func(p *Product) int64 { return p.CostCents }), "USD").
			Col(ProductCost).Can("product:see-cost").Sensitive(),
	)
```

A resource builder supports `.Key(fn)`, `.Title(fn)`, `.Fields(...)`, `.Filters(...)`, `.Lenses(...)`, `.Relations(...)`, `.Actions(...)`, `.Pages(...)`, and `.Cards(...)`.

Navigation options work on both resources and custom pages: `InGroup(name)`, `Icon(name)`, `NavOrder(n)`, `NavBadge(fn)`, `Hidden()`, and `Can(perm)`. Resources also take `Labels(singular, plural)`.

### Repositories

- `admin.NockRepo[T](table, idCol, opts...)` reads and writes through the panel's transaction.
  - `admin.Scope(fn)` adds a tenant or partner predicate to every query and write.
  - `admin.Unscoped()` marks a deliberately unscoped `NockRepo` and silences `W0708`.
  - `admin.Version(col)` turns on optimistic locking. The edit form reads the row and its version column in one statement, so a save cannot pair a stale row with a newer version.
- Custom repositories implement `admin.Repository[T, ID]` (`List`, `Find`) and, when writable, `admin.Writer[T, ID]` (`Create`, `Update`, `Delete`). A resource whose repository does not implement `Writer` is read-only and exposes no create, edit, or delete routes.

### Field kinds and modifiers

Core field kinds:

- Text and rich input: `Text`, `Textarea`, `Markdown` (rendered via `WithMarkdown`), `JSON`, `KeyValue`
- Numbers and money: `Number`, `Money` (integer minor units, exact decimal parsing, formatted with `admin.FormatMoney`)
- Choices and state: `Boolean`, `Toggle`, `Select`, `MultiSelect`, `Tags`, `Status` (read-only on forms unless `.Editable()`), `Badge`
- Dates: `Date`, `DateTime`
- Media: `File`, `Image` (see Signed-token uploads below)

Modifiers and server-side hooks:

- `admin.Get(fn)` extracts the field value from the row.
- `.Col(col)` binds the field to a Nock column for sorting, searching, and persistence.
- `.Required()`, `.Min(n)`, `.Sortable()`, `.Searchable()` configure validation and index behavior.
- `.Can(perm)` hides the field completely when unauthorized (never rendered or sent in payloads).
- `.CanEdit(perm)` makes the field read-only on forms when unauthorized.
- `.Sensitive()` omits the field from CSV exports and `Cmd+K` global search.
- `.AuditValues()` records before and after values in audit entries for this field.
- `.DependsOn(...)`, `.VisibleWhen(...)`, `.OptionsFunc(...)`, and `.DefaultFunc(...)` all run on the server. A submitted value outside the current server-computed options never saves.

## Relations

Register associations on a resource with `.Relations(...)`:

- `BelongsTo` renders an async searchable combobox backed by server-side search. Queries run through the target resource's RBAC policy and data `Scope`.
- `HasMany`, `HasManyVia`, and `BelongsToMany` render tabbed relation managers on detail views, and on edit views when `.Inline()` is set.

Relation managers support attaching and detaching existing rows, creating child records in a modal with the foreign key locked to the parent, and editing or deleting child rows inline. Every inline save and delete rechecks authorization, parent membership, and audit logging on the server.

## Filters, lenses, saved views, and CSV export

- **Filters**: register composable SQL filters with `.Filters(...)` using `SelectFilter`, `BooleanFilter`, `DateRangeFilter`, or custom filters.
- **Lenses**: register named preset queries with `.Lenses(...)`.
- **Saved views and column toggles**: users can save filter/sort combinations and toggle visible columns. Both persist per user in the panel's `StateStore`.
- **URL round-trip**: active filters, sort order, lens, and page number live in the URL and survive reloads and shared links.
- **CSV export**: streams formula-safe CSV. Leading `=`, `+`, `-`, `@`, `\t`, and `\r` characters are neutralized to block spreadsheet formula injection. Columns hidden by `Can` or marked `Sensitive` are omitted, and every export writes an audit record.

## Typed actions and async runs

Define typed actions with `Action[T, ID, In]` via `ActionBuilder` and attach them with `.Actions(...)`:

- **Scope**: `.Row()`, `.Bulk()`, or `.Both()`.
- **Input and confirmation**: typed modal input forms, `.Validate(...)`, `.Confirm(title, body)`, and `.When(...)` per-row availability checks.
- **Sync execution**: `.Run(...)` executes in a transaction; with `WithTxAudit`, the audit entry commits in the same transaction.
- **Async execution**: `.Queue(...)` dispatches work to Quiver (`WithQueue`). Pair it with `.JobKind(kind)` to link the action to its `quiver.Handle` for `fletch ax inspect admin` and `W0702` validation.

### Idempotency, transactions, and live progress

Every submission carries an idempotency run ID. Concurrent or repeated submits with the same run ID execute once.

When the Quiver driver supports transactions (`EnqueueTx`), the panel commits the run row, the job enqueue, and the audit entry atomically. With nontransactional queue drivers, the panel rolls back database writes if enqueue fails, and `RunMiddleware` snoozes briefly (up to 5s) when a worker picks up a job before the triggering transaction commits.

Inside a job handler, read run metadata with `RunFrom` / `RunMeta`, enqueue with `Enqueue`, and report live progress with `admin.Progress(ctx, ...)`. Progress updates fan out over `WithPubSub` into `live.Subscribe` (`WatchRun`) to update the run tray and toasts across single or multiple nodes, with automatic polling fallback when PubSub is absent.

Two-person approval workflows (for example, requiring a second operator to approve a payout) are built in application code using `admin`'s policy and action hooks; v1 does not include a built-in two-person approval primitive.

## Signed-token file and image uploads

`File` and `Image` fields render a dropzone UI wired to `WithStorage` (`storage.Store`) and `WithImages` (`images.Service`).

- Direct uploads work with `storage.Memory` and local disks.
- Presigned exact-size `PUT` uploads work with any `storage.UploadSigner` (such as `storage/s3`).

The browser never chooses or submits arbitrary storage keys. The server issues a signed upload token, validates uploaded magic bytes (rejecting MIME/content mismatches), records the upload in `admin_uploads`, and consumes the ledger entry atomically inside the record-save transaction. Call `SweepUploads` on a schedule to clean up orphaned uploads safely.

When using direct-to-S3 presigned uploads under a strict CSP, call `admin.CSPSources(...)` and include the returned origins in `connect-src`.

## Dashboard widgets and pure-SVG metrics

Attach widgets to the panel dashboard with `WithDashboard(...)`:

- `ValueMetric`: KPI total with period-over-period delta
- `TrendMetric`: pure-SVG line or bar chart
- `PartitionMetric`: pure-SVG donut or stacked breakdown
- `TableWidget`: compact tabular summary
- `WidgetOf`: custom widget wrapper

Nock query helpers cover common aggregations: `CountOf`, `SumOf`, and `TrendOf`.

Metric options and types: `.Ranges(...)`, `.LowerIsBetter()`, `.Help(...)`, `Range.Previous`, `RangeDef.Resolve`, `Bucket` (`Day`, `Week`, `Month`), and `Tone` (`Neutral`, `Info`).

Charts render on the server as accessible SVG (`role="img"`, `<title>`, `aria-label`) with zero JavaScript charting libraries. Each widget runs in isolation: if one widget query fails, that card shows an error state while the rest of the dashboard still renders. Custom dashboard integrations can hook into `Panel.MountDashboard` and `Panel.DashboardEvent`.

## Global search (`Cmd+K`)

`Panel.MountPalette` and `Panel.PaletteEvent` power the `Cmd+K` Live command palette. A search fans out across registered resources as the current subject under each resource's `Scope` and permissions. Results are capped per resource, queries are rate-limited to 10 per second, and `Sensitive` fields are never searched.

## Custom pages and `admin/ui`

Build bespoke back-office screens with `CustomPage` (standalone panel page) and `RecordPage` (per-record tab or sub-page), or attach extra panels to a resource via `Resource.Pages(...)` and `Resource.Cards(...)`. Pages accept the same navigation options as resources, except `Labels` (`InGroup`, `Icon`, `NavOrder`, `NavBadge`, `Hidden`, `Can`). Set `Can` on every `RecordPage` (missing `Can` triggers `W0709`).

Context helpers available in page handlers and Live callbacks:

- `CurrentRecord`, `CurrentID`, `Actor`
- `Notify(c *live.Ctx, tone, msg)` (pushes an `admin:toast` notification)
- `Require` (asserts a permission inside custom handlers)

`admin/ui` exports the Crest components (with committed `*_crest.go` files) used by built-in views: `Card`, `Table`, `Button`, `Field`, `Badge`, `Dialog`, `Toast`, `Pagination`, `EmptyState`, `Stat`, `Widget`, `Chart`, `Sparkline`, and `Progress`.

## Soft Deletes

Soft-delete UI support is opt-in per resource with `admin.WithSoftDeletes()`. Enable it on any resource backed by a `SoftDeletable[T, ID]` repository, including `NockRepo` configured with `SoftDelete(col)`.

When enabled:

- The list view gains a **Trashed** filter (`Active` by default, plus `With trashed` and `Only trashed`).
- The standard **Delete** action performs a soft delete instead of removing the row.
- Search, relation pickers, detail views, edit forms, exports, and relation lookups remain active-only.
- Row and bulk **Restore** and **Force delete** actions appear for trashed records. Both are gated by `<kind>:restore` and `<kind>:force_delete` permissions and recorded through `WithTxAudit`.

## Access control

Every HTTP request and every Live event is checked across six layers:

| Layer | Check |
| --- | --- |
| Panel | `<id>:access` |
| Resource | `<kind>:list`, `view`, `create`, `update`, `delete` |
| Row | Policy's `RegisterResource` check with the loaded row |
| Field | `Can` (never rendered or sent) and `CanEdit` |
| Action | `<kind>:<key>` and `.When(...)` |
| Data scope | `NockRepo` `Scope` or custom repository filter |

Every edit-form Live event (change, preview, save) re-reads the row through the repository's scope and re-runs the row policy before acting. Unauthenticated page requests redirect to `WithLoginURL`; other unauthenticated requests return `401`. Submitting a field the subject cannot edit is refused and audited.

## Audit logging

Creates, updates, deletes, exports, and actions write an `audit.Record` with action `admin.<kind>.<verb>`, resource `<kind>/<id>`, and the list of changed field names. Before and after values are recorded only for fields marked `.AuditValues()`.

Denied attempts are recorded as `denied`, covering missing panel access (`admin.access`), resource or row denials (`admin.<kind>.<view>`), refused form events or fields, denied actions, and denied deletes.

With `WithTxAudit(admin.SQLAudit)`, the audit row writes inside the mutation's database transaction; if audit fails, the write rolls back. `admin.SQLAudit` targets the `fletch_audit_log` table from `audit/postgres` (SQLite works with the same columns). Marking a panel or action with `RequireTxAudit` without configuring `WithTxAudit` is caught at check time by `W0707`.

Events of an impersonated request keep the impersonated user as `Actor` and add `impersonator_id`, the real user, to `Metadata`, whether or not the panel has `WithImpersonation`.

### Impersonation

While an admin impersonates a user (see [authentication.md](authentication.md#audited-impersonation)), every panel page shows a high-contrast banner naming both users. With `admin.WithImpersonation(im)` the banner has an "Exit impersonation" button that posts, with the CSRF token, to `<path>/_impersonation/exit` (`/_impersonation/exit` on a root panel); it ends the impersonation and redirects to the panel. The exit does not need the panel permission. An impersonated user without panel access gets a `403` page with the banner instead of a bare error. `panel.ImpersonationExitPath()` gives the URL for an app layout's own exit button. Start impersonations from your own action or handler with `im.Start`.

## Panel state

Panels store saved views, column preferences, action runs, and the upload ledger in a `StateStore` (`WithState`). The default is `admin.NockState` backed by `WithDB`, falling back to `admin.MemoryState()` (single process only) when no database is set.

`admin.Tables` exports the Nock table definitions for `admin_saved_views`, `admin_column_prefs`, `admin_runs`, and `admin_uploads`. Include `admin.Tables` in your app's Nock schema so `fletch db generate` manages them in normal migrations; `admin` never executes DDL at runtime. Verify custom `StateStore` implementations against `admintest.StateStoreSuite`.

## Theme, fonts, and strict CSP

Styles use `--admin-*` CSS custom properties with `light-dark()`, following the OS theme automatically with a per-user light/dark toggle. Brand overrides serve from a hashed `theme.css`. No markup emits inline `style` attributes, and Alpine runs as `@alpinejs/csp`, so the CSP needs neither `'unsafe-eval'` nor `'unsafe-inline'`.

Inter and JetBrains Mono ship embedded as local Latin variable `woff2` subsets (SIL OFL 1.1) next to the stylesheet, so `font-src 'self'` works with zero external CDN requests. Under `MountAdmin`, the app's `router/secure` middleware sets the CSP; standalone panels use `admin.StrictCSP()` (plus `admin.CSPSources(...)` in `connect-src` for direct-to-S3 uploads).

## CLI, AX inspection, and `fletch check`

- `fletch make resource <Name> [--module m] [--table t] [--panel p] [--json]` generates a resource and test from your Nock schema (`modules/<m>/admin_<table>.go`, `admin_<table>_test.go`, `AdminResources()` in `modules/<m>/admin.go`, `bootstrap/admin.go` on first use) and adds `admin` and `auth/rbac` to `go.mod`.
- `fletch make admin-page <Name> [--module m] [--panel p] [--record <resource>] [--json]` scaffolds a custom admin `CustomPage`, or a `RecordPage` on `<resource>` with `--record`.
- `fletch ax inspect admin [--json]` reports mounted panels, resources, fields, filters, lenses, relations, actions, pages, and widgets. It builds the app binary and runs it with `--fletch-inspect`, without starting the server; with no app it prints `[]`. `ax` stays stdlib-only (`Registry.SetAdmin`, `Registry.Admin()`, `InspectReport.Admin`).

When `go.mod` requires `github.com/fletchhq/fletch/admin`, `fletch check` runs diagnostics `W0700`–`W0709` automatically (every diagnostic links to `Doc: admin`):

| Code | Severity | Meaning |
| --- | --- | --- |
| `W0700` | error | Field bound to a column missing from `snapshot.json` |
| `W0701` | warning | `Money` field bound to a column that is not an integer of minor units |
| `W0702` | error | Queued action's `JobKind` has no matching `quiver.Handle` |
| `W0703` | error | Relation or filter targets a resource not registered on the panel |
| `W0704` | warning | `Sensitive` field has no `Can` permission |
| `W0705` | info | `Sortable` field's column has no index |
| `W0706` | error | Resource is missing `Key` or `Title` |
| `W0707` | error | `RequireTxAudit` used without `WithTxAudit` on the panel |
| `W0708` | warning | Panel not open to `*` uses `NockRepo` with neither `Scope` nor `Unscoped` |
| `W0709` | warning | `RecordPage` has no `Can` permission |

## Testing with `admin/admintest`

`admin/admintest` drives a panel over HTTP and Live in-process:

- `admintest.New(t, handler)`, `.As(user)`, `Get`, `Post` (CSRF-aware), `Live(path).Push(event, payload)`, `Submit`, `Click`, and `HandlerRef`.
- `admintest.Auth` and `admintest.Subjects` replace real authentication in tests.
- `admintest.StateStoreSuite` tests custom `StateStore` implementations.
- `admintest.LeakScan` crawls a panel as each configured subject across pages, Live views, `Cmd+K` searches (`Searches`), CSV exports, relations, and custom `Probe`s (`MaxPages` defaults to 400), failing the test if any tenant or partner sentinel value leaks to another subject.

`examples/admin` demonstrates all of these features end to end on SQLite and Postgres 17, including headless Chromium strict-CSP acceptance tests.
