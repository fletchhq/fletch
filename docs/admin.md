# Admin panels

`github.com/fletchhq/fletch/admin` builds back-office panels from typed Go definitions: an index with search, multi-column sort, and pagination; a detail view; and create and edit forms, all Crest + Live pages under a strict CSP. It is an opt-in leaf module. The root `fletch` module never requires it, and its API is not frozen (see `stability.md`).

Phase 1 covers panels, resources, the core field kinds, row actions, auth and audit. Relations, filters and lenses, queued actions, uploads, and the command palette come later.

## A panel

```go
panel := admin.New("admin",
	admin.WithBrand(admin.Brand{Name: "Meridian Supply"}),
	admin.WithPolicy(policy),                     // *rbac.Policy, required
	admin.WithSubject(subjectForUser),            // user ID -> rbac.Subject, required
	admin.WithTxAudit(admin.SQLAudit),            // audit events commit with the write
	admin.WithMarkdown(renderMarkdown),           // your sanitizing renderer
)
if err := panel.Register(ProductResource(), OrderResource(repo)); err != nil {
	return err
}
if err := fletch.MountAdmin(app, panel); err != nil { // serves /admin
	return err
}
```

`fletch.MountAdmin` hands each panel the app's Nock database, audit recorder, authenticator, and Alpine bundle unless the panel was given its own, checks every panel, and mounts nothing if any is misconfigured. It takes panels through a structural interface, so the root module does not depend on `admin`. An app can mount several panels at different paths (`admin.WithPath("/partners")`).

Without Fletch, mount `panel.Routes()` on any `http.ServeMux`, or call `panel.Mount(r)` on a `router.Router`. A standalone panel needs `WithAuth`, a CSRF source (`WithCSRFSecret`, or `WithCSRFToken` from your own middleware), and sends `admin.StrictCSP()` itself.

## Resources

A resource is a row type, an ID type, a repository, and fields:

```go
repo := admin.NockRepo[Product](Products, ProductID,
	admin.Scope(vendorScope),            // added to every query and write
	admin.Version(ProductUpdatedAt))     // optimistic locking

admin.NewResource("products", repo, admin.Labels("Product", "Products"), admin.InGroup("Catalog")).
	Key(func(p *Product) int64 { return p.ID }).
	Title(func(p *Product) string { return p.Name }).
	Fields(
		admin.Text("name", admin.Get(func(p *Product) string { return p.Name })).Col(ProductName).Required().Sortable().Searchable(),
		admin.Money("price_cents", admin.Get(func(p *Product) int64 { return p.PriceCents }), "USD").Col(ProductPrice).Min(0),
		admin.Money("cost_cents", admin.Get(func(p *Product) int64 { return p.CostCents }), "USD").Col(ProductCost).Can("product:see-cost"),
	)
```

`NockRepo` reads and writes through the panel's transaction. Any other store implements `admin.Repository[T, ID]` (`List`, `Find`) and, to be writable, `admin.Writer[T, ID]` (`Create`, `Update`, `Delete`). A repository without `Writer` is read-only: no create, edit, or delete routes.

Field kinds: `Text`, `Textarea`, `Markdown`, `Number`, `Money` (integer minor units, exact parsing), `Boolean`, `Toggle`, `Select`, `Status`, `Badge`, `MultiSelect`, `Tags`, `Date`, `DateTime`, `JSON`, `KeyValue`. `Status` is read-only on forms unless `.Editable()`. `DependsOn`, `VisibleWhen`, `OptionsFunc`, and `DefaultFunc` run on the server: a value the current options do not allow never saves.

## Access

Every request and every Live event is checked in six layers:

| Layer | Check |
| --- | --- |
| Panel | `<id>:access` |
| Resource | `<kind>:list/view/create/update/delete` |
| Row | the policy's `RegisterResource` function, with the row |
| Field | `Can` (never rendered or sent), `CanEdit` |
| Action | `<kind>:<key>` and `When` |
| Data scope | `NockRepo` `Scope`, or your repository |

Unauthenticated pages redirect to `WithLoginURL`; other unauthenticated requests get 401. A form that sends a field the subject may not change is refused and audited. `panel.Permissions()` lists every permission the panel checks.

## Audit

Creates, updates, deletes, and actions are recorded with `audit.Record`: action `admin.<kind>.<verb>`, resource `<kind>/<id>`, the changed field names, and before/after values only for `AuditValues()` fields. Denied attempts are recorded as `denied`. With `WithTxAudit` the event is written in the write's transaction: a failed audit rolls the write back. `admin.SQLAudit` writes the `fletch_audit_log` table of `audit/postgres` (SQLite works too with the same columns).

## Custom pages

`admin/ui` has the Crest components the views are made of (`Card`, `Table`, `Button`, `Field`, `Badge`, `Dialog`, `Toast`, `Pagination`, `EmptyState`, `Stat`) for pages that need a hand-built layout.

## Theme and CSP

Pages use the `--admin-*` CSS custom properties with `light-dark()`, so they follow the system theme; users can pin light or dark. Brand colors go to a hashed `theme.css`. No markup carries a `style` attribute, and Alpine runs as the CSP build, so the policy needs neither `'unsafe-eval'` nor `'unsafe-inline'`. Under `MountAdmin` the app's `router/secure` middleware sets the policy; `admin.StrictCSP()` is a policy that works.

## Testing

`admin/admintest` runs a panel over HTTP and Live: `admintest.New(t, handler)`, `.As("user")`, `Get`, `Post` (with the CSRF token), and `Live(path).Push(event, payload)`. `admintest.Auth` and `admintest.Subjects` stand in for real sign-in.

`examples/admin` is a complete back office (Nock products and categories, orders over a hand-written SQL repository) with acceptance tests on SQLite and Postgres and a headless-Chrome CSP test.
