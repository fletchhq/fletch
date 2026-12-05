---
name: hosting-and-domains
description: "Use when serving several domains or tenant subdomains, adding customer custom domains, running behind a proxy, or signing users in across hosts."
---

# Hosting and domains

Read when a change depends on the request host, adds a domain, or touches proxy headers or cross-host sign-in.

## Rules

- Host groups: `r.Host("brand.com")`, `r.Host("{site}.platform.com", mw)`, and `r.Host("*", resolver.Middleware())`. Exact hosts win over patterns, patterns over `*`. Host-agnostic routes (`/healthz`, `/assets/`, `/_fletch/...`) fall through to every host.
- Read the host with `c.Host()`, `c.HostPattern()`, and `c.Param("site")`. Build links for mail and jobs with `rt.AbsURLOn(tenant.PrimaryHost, name, ...)`, never from the request's `Host`.
- Behind a proxy, `router.WithForwarded(router.PrivateRanges, router.WithForwardedProto())` (add `router.WithForwardedHost()` when the proxy rewrites `Host`); forwarded headers are ignored otherwise.
- Custom domains use the standalone `github.com/fletchhq/domains` module, which has its own `domains` skill and `fletch docs show domains/domains`: `domains.Normalize` every input, `domains.NewResolver(store)` with `resolver.Middleware()`, and `domains.FromContext(ctx)` downstream. `fletch make module domains` scaffolds the store, jobs, and wiring.
- Mount `domains.AskHandler` at `/_fletch/tls/ask` on the root router (never in a Host group, W0802) with a guard such as `domains.WithAskToken` (W0803).
- Live across hosts: `live.WithHostBinding()` (W0804) and `live.WithOriginCheck(fn)`. Session cookies stay host-only; opt in to a parent domain with `auth.WithCookieDomainFunc`, returning `""` for custom domains.
- OAuth callbacks stay on one platform host; hand the user to a custom domain with `auth/handoff` (`m.Issue` then `m.Handler`). Several replicas need a shared `handoff.NonceStore`.
- Per-host assets: `app.Use(fletch.SiteAssets(map[string]assets.Resolver{...}, nil))`. A Sight admin panel (`github.com/fletchhq/sight`) on one host: `fletch.MountAdminHost`.

## Tools

- `fletch inspect routes --json`, or routes (MCP server "fletch")
- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show hosting`

## Done when

- [ ] `fletch routes --host <h>` shows the expected routes for each host.
- [ ] `fletch check --json` reports no W0800 to W0804.
- [ ] No link in mail or jobs is built from the request host.
