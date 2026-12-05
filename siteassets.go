package fletch

import (
	"context"
	"fmt"
	"net/http"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/router"
)

// SiteAssets returns middleware that picks the asset resolver of each
// request by its host: byHost for the request host as router.NormalizeHost
// returns it, else fallback. The chosen resolver replaces the app's in the
// request context, so assets.FromContext, Crest asset() calls, and Live
// views mounted by the request all resolve through it. With no match and a
// nil fallback the request passes through unchanged.
//
// byHost keys are normalized once, so "Brand-A.com" and "brand-a.com:443"
// both match host brand-a.com. SiteAssets only resolves names; serve each
// resolver's files on its host, as in
// app.Router().Host("brand-a.com").Mount("/assets/", resA.Handler()).
// It panics on an invalid host key, on two keys that normalize to the same
// host, and on a nil resolver in byHost.
func SiteAssets(byHost map[string]assets.Resolver, fallback assets.Resolver) func(http.Handler) http.Handler {
	sites := make(map[string]assets.Resolver, len(byHost))
	for h, res := range byHost {
		host, ok := router.NormalizeHost(h)
		if !ok {
			panic(fmt.Sprintf("fletch: SiteAssets: invalid host %q", h))
		}
		if res == nil {
			panic(fmt.Sprintf("fletch: SiteAssets: nil resolver for %q", h))
		}
		if _, dup := sites[host]; dup {
			panic(fmt.Sprintf("fletch: SiteAssets: two keys for host %q", host))
		}
		sites[host] = res
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			res := fallback
			if host, ok := router.NormalizeHost(r.Host); ok {
				if s, found := sites[host]; found {
					res = s
				}
			}
			if res == nil {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(withSiteAssets(r.Context(), res)))
		})
	}
}

func withSiteAssets(ctx context.Context, res assets.Resolver) context.Context {
	if env, _ := ctx.Value(renderEnvKey{}).(*renderEnv); env != nil {
		site := *env
		site.assets = res
		return withRenderEnv(ctx, &site)
	}
	ctx = assets.NewContext(ctx, res)
	return crest.WithAssetResolver(ctx, crest.AssetResolverFunc(func(logical string) string {
		if a, err := res.Resolve(ctx, logical); err == nil && a.URL != "" {
			return a.URL
		}
		return logical
	}))
}
