# Hosting several domains

One Fletch binary can serve several domains: separate brands, `{site}.platform.com` tenants, and customer-owned domains. `router.Host` adds the host to routing; the rest of this page covers the tooling around it.

```go
r := app.Router()
r.Host("admin.platform.com").Handle(http.MethodGet, "/", adminHome)
r.Host("{site}.platform.com").Handle(http.MethodGet, "/", storefront)
r.Host("*").Handle(http.MethodGet, "/", customDomain)
```

An exact host beats a parameter pattern, which beats `*`. A request whose group has no matching route falls through to the host-agnostic routes unless `router.WithHostFallthrough(false)` is set. `router.WithForwarded(router.PrivateRanges, router.WithForwardedProto())` trusts `X-Forwarded-Proto` from a proxy on a private network.

## Tooling

- `fletch routes` shows a `HOST` column when any route is in a Host group. `fletch routes --host acme.platform.com` lists what that host reaches.
- `fletch ax inspect hosts` prints the groups in precedence order, the fallthrough mode, the forwarded-header trust, and whether `/_fletch/tls/ask` is registered, and where.
- `fletch check` reports `W0800` to `W0804`; see [cli-and-ax.md](cli-and-ax.md).

## Local development

`fletch dev --https` serves `<app>.localhost` and `*.<app>.localhost`, so `tenant.shop.localhost` has a valid certificate without `/etc/hosts`. `fletch proxy` routes `tenant.shop.test` and `a.b.shop.test` to the app linked as `shop.test` and keeps the original `Host`.
