---
name: modules
description: "Use when adding a feature, a module, or code that crosses modules: routes, handlers, services, views, jobs, events, or policies."
---

# Modules

Read when adding a feature, a module, or code that calls into another module.

## Rules

- Each domain is a vertical slice in `modules/<name>/` (`module.go`, `routes.go`, `handlers.go`, `service.go`, `schema.go`, `store.go`, `views/`, `jobs.go`, `events.go`, `policy.go`). Its `Register(a *fletch.App) error` adds routes, job handlers, and subscriptions; `bootstrap/app.go` mounts it with `app.Mount(...)`.
- Generate parts instead of copying: `fletch make module|handler|live|job|command|policy|migration|seeder|email <name>`; admin parts with `fletch make resource|admin-page <Name>`.
- Other modules use a module's exported Service and events, never its `store.go`, `schema.go`, or tables; `fletch check` reports W0510 and W0511 for that, and W0512 for a module `bootstrap/app.go` does not mount.
- Shared UI lives in `ui/` (`ui/layouts/`, `ui/components/`, `ui/partials/`, `ui/emails/`); a module's own views stay in `modules/<name>/views/`.
- `fletch ax inspect modules` lists each module's tables, routes, job kinds, topics, policies, and whether it is mounted.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show modules`
- `fletch docs show project-structure`

## Done when

- [ ] The new code lives in one module, or crosses modules only through a Service or an event.
- [ ] `bootstrap/app.go` mounts every new module.
- [ ] `fletch check --json` reports no W0510, W0511, or W0512.
