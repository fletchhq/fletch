---
name: admin-dashboards
description: "Use when building or changing a back-office admin panel: resources, fields, actions, dashboards, trash, or impersonation."
---

# Admin dashboards

Read when a change touches `github.com/fletchhq/fletch/admin`, a resource, or a panel.

## Rules

- Build a panel with `admin.New(id, admin.WithPolicy(policy), admin.WithSubject(fn), ...)`; both options are required. `panel.Register(resources...)`, then `fletch.MountAdmin(app, panel)` serves it under `/<id>` (`admin.WithPath("/partners")` for another prefix).
- A panel on a host of its own: `admin.WithPath("/")` plus `fletch.MountAdminHost(app, "admin.example.com", panel)`. `MountAdmin` refuses a root panel; infrastructure paths (`/healthz`, `/assets`, `/_fletch`) still reach the host.
- Generate instead of hand-writing: `fletch make resource <Name> --module m [--table t]` and `fletch make admin-page <Name> [--record <resource>]`.
- Resources read and write through `admin.NockRepo[T](table, idCol, ...)`. Give every repo `admin.Scope(fn)` for tenant data, or `admin.Unscoped()` on purpose (W0708). `admin.Version(col)` adds optimistic locking.
- Access is RBAC: `<id>:access`, `<kind>:list|view|create|update|delete`, row checks, field `Can`/`CanEdit`, and `<kind>:<action>`. Mark private fields `.Sensitive()` and give them a `Can` (W0704).
- Audit writes in the same transaction with `admin.WithTxAudit(admin.SQLAudit)`; `RequireTxAudit` without it is W0707.
- Trash: `admin.SoftDelete(col)` on the `NockRepo` (it then implements `admin.SoftDeletable`) and `admin.WithSoftDeletes()` on the resource add the Trashed filter and the Restore and Force delete actions, which need `<kind>:restore` and `<kind>:force_delete`.
- Impersonation: `admin.WithImpersonation(im)` adds the exit button to the banner; start one from your own action with `im.Start`.
- Include `admin.Tables` in the Nock schema so `fletch db generate` creates the panel's state tables; `admin` never runs DDL.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show admin`

## Done when

- [ ] `fletch check --json` reports no W0700 to W0709.
- [ ] Every resource is scoped or deliberately `Unscoped`, and `admintest.LeakScan` passes for each subject.
- [ ] Writes are audited, inside the transaction when the panel has `WithTxAudit`.
