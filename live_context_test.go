package fletch

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"fletch.page/crest/slot"
	csrfrt "fletch.page/elements/csrf/rt"
	"fletch.page/live"
	"fletch.page/router"
)

type liveTenantKey struct{}
type liveTenantView struct{ envViewT }

func (v *liveTenantView) Mount(c *live.Ctx) error {
	if c.Value(liveTenantKey{}) == "acme" && c.Context.Value(liveTenantKey{}) == "acme" && csrfrt.Token(c.Context) != "" {
		v.out = "mounted:"
	}
	return nil
}

func (v *liveTenantView) RenderSlots(t *slot.Track) slot.Rendered {
	ctx := t.Context()
	if ctx.Value(liveTenantKey{}) == "acme" && csrfrt.Token(ctx) != "" {
		v.out += renderBoth(ctx)
	}
	return v.envViewT.RenderSlots(t)
}

func TestLiveSessionContextRenderEnv(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	app := renderEnvApp(func(r *router.Router) {
		r.Use(mw)
		MountLive(r, "home", "/", func() live.Component { return &liveTenantView{} }, live.WithSessionContext(func(base context.Context, _ *http.Request) (context.Context, error) {
			return context.WithValue(base, liveTenantKey{}, "acme"), nil
		}))
	})
	body := get(app, "/").Body.String()
	if !strings.Contains(body, "mounted:https://cdn.example.com/assets/app.1234.css|") || !strings.Contains(body, "/img/hero/a.jpg") || !strings.Contains(body, `data-f-csrf="`) {
		t.Fatal(body)
	}
}
