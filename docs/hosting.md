# Multi-Domain Hosting

A single Fletch binary can serve separate brand domains, tenant subdomains, and customer-owned custom domains side by side. Host routing lives in `router`, and custom domain lookup, DNS verification, and on-demand TLS live in the standalone `fletch.page/domains` module.

## Host Routing

Fletch supports three host-routing patterns in one app:

```go
// 1. Static separate domains
brand := r.Host("brand-a.com")
brand.Handle(http.MethodGet, "/", brandHome)

admin := r.Host("admin.platform.com")
admin.Handle(http.MethodGet, "/", adminHome)

// 2. Parameterized subdomains (plain, constrained, or multi-label)
sites := r.Host("{site}.platform.com", tenantMW)
sites.Handle(http.MethodGet, "/posts/{slug}", showPost)

strict := r.Host("{site:[a-z0-9-]{3,40}}.platform.com", tenantMW)
regional := r.Host("{site}.{region}.platform.com", tenantMW)

// 3. Dynamic / customer-owned domains
custom := r.Host("*", resolver.Middleware())
custom.Handle(http.MethodGet, "/", customHome)
```

Each host parameter matches one DNS label. Host parameter names and path parameter names in the same route must differ.

### Matching and Precedence

Apps that never call `r.Host` stay host-blind and pay zero routing overhead.

When host groups are registered, `router` normalizes the incoming `Host` header with `router.NormalizeHost(h)`:

- Strips the port and a single trailing dot.
- Lowercases ASCII characters.
- Rejects invalid or non-ASCII values with `400 Bad Request`.

Host groups match in a fixed order:

1. **Exact host** (`admin.platform.com`)
2. **Parameter patterns** (`{site}.platform.com`), ranked by more static labels first, then more constrained parameters, then registration order. Ambiguous patterns panic at boot.
3. **Wildcard** (`*`)

IP literals match only exact patterns or `*`. They never match `{param}` patterns.

Fallthrough to host-agnostic (root) routes is **on by default**. Shared endpoints (`/healthz`, `/readyz`, `/assets/`, `/_fletch/live`, `/_fletch/tls/ask`) work across every host without duplicate registrations. Pass `router.WithHostFallthrough(false)` to disable fallthrough. When host groups exist and fallthrough is on, `fletch check` warns if non-infra routes sit on the root router.

An unknown host with no `*` group and no root match returns `404` through the router's configurable not-found handler.

### Context and Absolute URLs

Read host values from the handler context or request:

- `c.Host()` returns the normalized host.
- `c.HostPattern()` returns the matched pattern.
- `c.Param("site")` or `r.PathValue("site")` reads a host parameter.

Generate full URLs with `rt.AbsURL(name, pairs...)` and `rt.AbsURLOn(host, name, pairs...)`. Both use the scheme configured by `router.WithURLScheme` (default `"https"`).

Never derive mailer or background-job links from `r.Host`. Store `PrimaryHost` on each tenant record and call `rt.AbsURLOn(tenant.PrimaryHost, name, pairs...)` instead.

### Tenant lookup

Register platform routes on exact hosts. Reuse one guard for tenant subdomains and custom domains:

```go
func mountSites(rt *router.Router, resolve router.TenantResolver, admin, home http.Handler) {
	rt.Host("admin.platform.com").Handle(http.MethodGet, "/", admin)
	guard := router.TenantHosts(resolve, "preview.platform.com")
	rt.Host("{site}.platform.com", guard).Handle(http.MethodGet, "/", home)
	rt.Host("*", guard).Handle(http.MethodGet, "/", home)
}
```

`router.TenantResolver` is `func(context.Context, string) (context.Context, bool, error)`. It receives the request context and normalized host without a port. Check the platform zone before looking up active custom domains. On success, return a derived context with the tenant ID, `true`, and `nil`. The request retains its authority for origin checks.

Invalid authorities get 400. Exact exclusions, IPs and misses get 404. A lookup error or a match with a nil context gets 503. Root routes reached by fallthrough skip the guard, so keep only shared endpoints there. With `router.WithHostFallthrough(false)`, register required infrastructure on the groups explicitly.

## Proxy Headers

`router` does not trust `X-Forwarded-Host` or `X-Forwarded-Proto` by default. Configure trusted proxy ranges with `router.WithForwarded`, which runs before host matching:

```go
// Behind Caddy (Host is already preserved)
router.WithForwarded(router.PrivateRanges, router.WithForwardedProto())

// Behind a proxy that rewrites Host
router.WithForwarded(
    router.PrivateRanges,
    router.WithForwardedProto(),
    router.WithForwardedHost(),
)
```

The permissive options read the rightmost nonempty value. For tenant routing, trust only the immediate proxy's addresses and configure it to replace incoming `X-Forwarded-Host`, never append to it. Enable strict handling before host selection:

```go
fletch.WithRouterOptions(router.WithForwarded(
	[]string{"192.0.2.10/32"}, router.WithStrictForwardedHost(),
))
```

A trusted peer's repeated, comma-separated, blank or malformed header gets 400 instead of falling back to `Host`. An absent header leaves `Host` intact. The router ignores forwarded headers from untrusted peers. Don't read them again in the resolver.

`router/secure` emits HSTS only when `r.TLS != nil` or `router.TrustedProto(r)` returns `"https"`.

## Custom Domains

Customer-owned domains live in [`fletch.page/domains`](https://github.com/fletchhq/domains), a standalone module with no Fletch dependencies. Its own docs (`fletch docs show domains/domains` once your `go.mod` requires it) are the full reference; this page covers the wiring with Fletch's router.

### Normalization and Storage

Always pass user input through `domains.Normalize(input)`. It converts Unicode domains to A-labels with the `x/net/idna` Lookup profile, strips schemes and paths, and rejects IP literals, ports, wildcards, single-label names, and bare public suffixes (`x/net/publicsuffix`).

The module defines a read `Store` (`Lookup`) and an optional `Writer` (`Save`). It ships `memstore` and `domainstest` for tests. For a Nock-backed production store, run `fletch make module domains` to scaffold the module.

### Resolver and Middleware

Wrap your store with `domains.NewResolver(store, ...)` to cache lookups and coalesce misses:

```go
resolver := domains.NewResolver(
    store,
    domains.WithPositiveTTL(60*time.Second),
    domains.WithNegativeTTL(30*time.Second),
)

custom := r.Host("*", resolver.Middleware(domains.WithNotFound(domainNotFound)))
```

Resolver behavior and options:

- `WithPositiveTTL` defaults to `60s`.
- `WithNegativeTTL` defaults to `30s`.
- `WithMaxEntries` defaults to 100k positive and 10k negative entries in separate bounded LRUs, so random-host scans cannot evict active customer domains.
- Per-host singleflight collapses concurrent cache misses into one store lookup.
- `resolver.Invalidate(host)` evicts a host immediately. On multi-node deployments, subscribe to `domains.changed` over `pubsub` and call `Invalidate(host)` on every node.

`resolver.Middleware(domains.WithNotFound(h))` serves `active` and `degraded` domains only and attaches the `Domain` to the request context. Read it in downstream handlers with `domains.FromContext(ctx)`.

### Verification and Lifecycle

`domains.Verifier` checks ownership and DNS routing before a custom domain serves traffic.

At claim time (`pending_dns -> verified`), the customer must publish `TXT _fletch-verify.<host> = <token>`. This ownership proof blocks subdomain takeover of dangling `CNAME` records.

| Domain type | Customer DNS records | Rules and edge cases |
| --- | --- | --- |
| Subdomain (`app.brand.com`) | `TXT _fletch-verify.app.brand.com = <token>`<br>`CNAME app.brand.com -> sites.platform.com` | Fallback: all `A`/`AAAA` answers must belong to allowed ingress IPs. |
| Apex (`brand.com`) | `TXT _fletch-verify.brand.com = <token>`<br>`A brand.com -> <ingress-ipv4>` | `CNAME` is invalid at the apex (RFC 1034). Add `AAAA` only if IPv6 ingress works end-to-end. |

Two DNS issues to call out in your tenant setup instructions:

- **Stray `AAAA` records:** ACME prefers IPv6. An old `AAAA` record pointed at another host fails verification with `aaaa_elsewhere`.
- **Proxied CDNs:** Proxied mode (such as Cloudflare orange cloud) is not supported in v1. Customers must use DNS-only (grey cloud).

`domains.Verifier` also supports an optional HTTP probe at `/.well-known/fletch-domain/<token>`.

Custom domains follow a fixed lifecycle:

1. `pending_dns -> verified`: ownership `TXT` and routing checks succeed. Domains left unverified in `pending_dns` for 14 days are deleted.
2. `verified -> active`: an HTTPS request to the host succeeds, so the ingress has a certificate (`Verifier.ProbeHTTPS`).
3. `active -> degraded`: 3 consecutive failed 6-hour rechecks move the domain to `degraded`. Traffic continues to serve. A passing recheck moves it back to `active`.
4. `degraded -> suspended`: after a 7-day grace period without recovery, traffic and TLS issuance stop.
5. `suspended -> verified`: the owner re-verifies; ownership `TXT` is required again.

Rechecks of `active` and `degraded` domains look at routing only. `domains.Lifecycle` holds the thresholds (zero value: the defaults above), and `Lifecycle.Advance(ctx, verifier, d, now)` runs the check a domain's state calls for and returns the new `Domain`, whether its state changed (publish `domains.changed`), and whether it expired (delete it). `fletch make module domains` scaffolds the table, store, jobs, and wiring.

### On-Demand TLS Ask Endpoint

Mount `domains.AskHandler` on a host-agnostic route at `/_fletch/tls/ask`. Never mount it inside a `Host` group; `fletch check` flags that as an error.

The ask endpoint serves `GET /_fletch/tls/ask?domain=<name>`:

- Returns `200` for `verified`, `active`, and `degraded` domains, plus any host allowed by `domains.WithAllowHost(fn)`.
- Returns `403` when a guard fails, and `404` for IP literals, invalid names, unknown domains, `pending_dns`, and `suspended`. Responses have no body.

Guards restrict who may call the endpoint. Every configured guard must pass. With no guard the handler fails closed and answers `403`, unless `domains.WithInsecureNoGuard()` is set for local development (`fletch check` reports W0803 either way):

- `domains.WithAskToken(token)`: constant-time check against the `X-Ship-Ask-Token` header.
- `domains.WithAskPeers(cidrs...)`: restricts callers to trusted proxy CIDRs.

`domains.WithAllowHost(fn)` approves known platform hosts alongside store-backed custom domains. It approves names, not callers, so it is not a guard.

## Cross-Host Security

### LiveView and Origins

Same-origin checks work automatically on dynamic hosts as long as the proxy preserves `Host`.

Use these options for cross-origin policies and tenant isolation:

- `live.WithOriginCheck(fn)`: unified origin check across WebSocket, SSE, and POST transports.
- `live.WithHostBinding()`: binds LiveView sessions to a host so a session ID cannot be replayed across tenant domains.
- `auth.OriginProtectionFunc(trust, trusted...)`: dynamic origin protection for auth routes across multiple hosts.

### Session Cookies and SSO

Session cookies are **host-only by default**, which is the safe choice for custom domains. Pair them with `__Host-` cookie names so browsers enforce `Secure`, `Path=/`, and no `Domain` attribute.

For shared SSO across `*.platform.com`, opt in with `auth.WithCookieDomain` or `auth.WithCookieDomainFunc`. Return `""` from `WithCookieDomainFunc` for custom domains so those cookies remain host-only. Remember that a parent-domain cookie trusts every subdomain under that parent.

### OAuth on Custom Domains

Keep the OAuth callback on a single platform host (`auth.platform.com/oauth/callback`): providers only redirect to pre-registered URLs. After the callback, hand the user off to the custom domain with `auth/handoff`:

```go
m, err := handoff.New(secret, handoff.NewMemoryStore(), handoff.WithAllowHost(func(ctx context.Context, host string) bool {
	d, err := resolver.Resolve(ctx, host)
	return err == nil && d.Serving()
}))

// On auth.platform.com, once the user is known and may enter the domain:
to, err := m.Issue(ctx, handoff.IssueRequest{
	Subject: userID, TenantID: tenantID, TargetHost: "shop.example.com", ReturnTo: "/account",
})
http.Redirect(w, r, to, http.StatusSeeOther) // https://shop.example.com/_fletch/handoff?token=...

// On the custom domains:
custom.Handle(http.MethodGet, handoff.DefaultPath, m.Handler(func(w http.ResponseWriter, r *http.Request, c handoff.Claims) error {
	if d, _ := domains.FromContext(r.Context()); d.TenantID != c.TenantID {
		return handoff.ErrHostNotAllowed // answered with 403
	}
	return sessions.Login(w, r, c.Subject, c.Data) // host-only cookie
}))
```

A token is HMAC-SHA256 signed, lives 60 seconds by default (`WithTTL`, at most 10 minutes), redeems only on the host it names (`ErrHostMismatch`), and redeems once (`ErrReplayed`). `ReturnTo` must be a local path: absolute URLs, `//host`, backslashes, and control characters are `ErrUnsafeRedirect` at issue and again at redeem. `WithAllowHost` runs at both ends, so a domain suspended between the two is refused. A token rejected for its host, expiry, or path is not consumed.

`MemoryStore` serves one process. With several replicas, implement `NonceStore` over a store with an atomic add-if-absent (Redis `SET key 1 NX PX ttl`, Postgres `INSERT ... ON CONFLICT DO NOTHING`); `cache.Cache` has no such operation, so a `Get` then `Set` over it is not single-use.

## Multi-Site Tooling and Local Dev

### Admin Host and Per-Site Assets

`fletch.MountAdminHost` mounts admin panels as `MountAdmin` does, but only on one host; every other host gets 404 for the panel's paths:

```go
if err := fletch.MountAdminHost(app, "admin.platform.com", panel); err != nil {
	log.Fatal(err)
}
```

`fletch.SiteAssets` picks the asset resolver of each request by host, with keys normalized like request hosts. The chosen resolver replaces the app's for `assets.FromContext`, Crest `asset()`, and Live views the request mounts. Hosts not in the map use `fallback`, or keep the app's resolver when `fallback` is nil. Serve each bundle's files on its host:

```go
app.Use(fletch.SiteAssets(map[string]assets.Resolver{"brand-a.com": resA, "brand-b.com": resB}, nil))
app.Router().Host("brand-a.com").Mount("/assets/", resA.Handler())
app.Router().Host("brand-b.com").Mount("/assets/", resB.Handler())
```

The `examples/multisite` app in the `fletch.page/domains` repository runs every pattern on this page in one app: two brands with their own bundles, an admin host, `{site}` tenant subdomains with `AbsURL` links, customer domains through `domains` and the ask endpoint, and the sign-in handoff from `auth.platform.test` to a customer domain.

### CLI Inspection

- `fletch routes`: prints a `HOST` column when host routes exist. Pass `--host <h>` to filter routes through the real host matcher.
- `fletch ax inspect hosts`: dumps host groups and routing metadata.
- `fletch check`: flags non-infra root routes under fallthrough, misplaced ask endpoints inside `Host` groups, and unguarded ask endpoints in production.

### Local HTTPS Development

- `fletch dev --https` mints a local certificate for `*.<app>.localhost`. No `/etc/hosts` changes are needed.
- `fletch proxy` routes `tenant.<app>.test` by falling back to `<app>.test` and preserves the incoming `Host` header.
