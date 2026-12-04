package assets

import (
	"context"
	"encoding/json"
	"io"
)

type resolverKey struct{}

// NewContext returns a context that carries r. Fletch puts the app's
// Resolver in the context of every request and Live session, so a
// template component can reach it with FromContext.
func NewContext(ctx context.Context, r Resolver) context.Context {
	return context.WithValue(ctx, resolverKey{}, r)
}

// FromContext returns the Resolver NewContext put in ctx.
func FromContext(ctx context.Context) (Resolver, bool) {
	r, ok := ctx.Value(resolverKey{}).(Resolver)
	return r, ok && r != nil
}

// ViteTags is a template component that renders the tags of a Vite entry
// point with the context's ViteResolver, as ViteResolver.Tags does. In a
// Crest layout: <assets.ViteTags entry="src/main.ts" />. Without a
// ViteResolver in the context, as in a test of one module on a bare app, it
// renders an HTML comment that says so, as asset() falls back to the
// logical name.
type ViteTags struct {
	Entry string
}

// Render implements crest.Component.
func (v ViteTags) Render(ctx context.Context, w io.Writer) error {
	r, ok := FromContext(ctx)
	vr, isVite := r.(*ViteResolver)
	if !ok || !isVite {
		return Tag("<!-- assets.ViteTags: the app's assets are not assets.Vite -->").Render(ctx, w)
	}
	t, err := vr.Tags(ctx, v.Entry)
	if err != nil {
		return err
	}
	return t.Render(ctx, w)
}

// ImportMapTags is a template component that renders the context's import
// map, as ImportMapResolver.ImportMapTag does, followed by a module script
// that imports Entry when Entry is set. In a Crest layout:
// <assets.ImportMapTags entry="app" />. Without an ImportMapResolver in the
// context it renders an HTML comment that says so, as ViteTags does.
type ImportMapTags struct {
	Entry string
}

// Render implements crest.Component.
func (m ImportMapTags) Render(ctx context.Context, w io.Writer) error {
	r, ok := FromContext(ctx)
	ir, isMap := r.(*ImportMapResolver)
	if !ok || !isMap {
		return Tag("<!-- assets.ImportMapTags: the app's assets are not assets.ImportMap -->").Render(ctx, w)
	}
	t, err := ir.ImportMapTag(ctx)
	if err != nil {
		return err
	}
	if m.Entry != "" {
		// json.Marshal escapes <, >, and &, so the specifier cannot close the script element.
		spec, err := json.Marshal(m.Entry)
		if err != nil {
			return err
		}
		t += Tag("\n<script type=\"module\">import " + string(spec) + ";</script>")
	}
	return t.Render(ctx, w)
}
