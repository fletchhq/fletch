package fletch

import (
	"context"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/ax"
	alpinert "github.com/fletchhq/fletch/elements/alpine/rt"
	"github.com/fletchhq/fletch/router/secure"
)

// WithAlpine serves Alpine.js and the $fletch Live bridge under
// alpine.Prefix, renders <f:alpine /> (register alpine.Element() from
// elements/alpine in fletch.plugins.go) with the request's CSP nonce, and
// writes signal names on Live roots for $fletch.signal. The default build
// is @alpinejs/csp; alpine.Standard() opts in to the standard build, which
// needs 'unsafe-eval'. An app without WithAlpine serves and links none of
// it.
func WithAlpine(opts ...alpine.Option) Option {
	return func(a *App) { a.alpine = alpine.New(opts...) }
}

// Alpine returns the bundle WithAlpine configured, or nil.
func (a *App) Alpine() *alpine.Bundle { return a.alpine }

func alpineTags(b *alpine.Bundle) alpinert.TagsFunc {
	return func(ctx context.Context, mode string) (string, error) {
		return b.Tags(alpine.Mode(mode), secure.Nonce(ctx))
	}
}

// alpineEnabled reports whether the app serving r has WithAlpine, so its
// Live roots carry signal names and others stay byte-for-byte unchanged.
func alpineEnabled(r *http.Request) bool {
	env, _ := r.Context().Value(renderEnvKey{}).(*renderEnv)
	return env != nil && env.alpine != nil
}

func describeAlpine(b *alpine.Bundle) ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "alpinejs", Settings: map[string]string{
		"version": alpine.Version,
		"mode":    string(b.Mode()),
		"paths":   strings.Join(b.Paths(), " "),
	}}
}
