package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
)

// PageOption configures a custom page: InGroup, Icon, NavOrder, NavBadge,
// Hidden, and Can.
type PageOption interface{ applyPage(*pageMeta) }

type pageMeta struct {
	navMeta
	can rbac.Permission
}

// pageDef is a custom page, served inside the panel's shell.
type pageDef struct {
	slug, title string
	meta        pageMeta
	newView     func() live.Component
	record      bool
	errs        []error
	// handler is built when the panel starts serving.
	handler *live.Handler
}

func newPageDef(slug, title string, newView func() live.Component, record bool, opts []PageOption) *pageDef {
	d := &pageDef{slug: slug, title: title, newView: newView, record: record}
	d.meta.icon = "file-text"
	for _, o := range opts {
		if o != nil {
			o.applyPage(&d.meta)
		}
	}
	if !keyRE.MatchString(slug) {
		d.errs = append(d.errs, fmt.Errorf("page slug %q must match [a-z][a-z0-9_-]*", slug))
	}
	if record && (slug == "edit" || slug == "delete") {
		d.errs = append(d.errs, fmt.Errorf("record page slug %q is taken", slug))
	}
	if title == "" {
		d.errs = append(d.errs, fmt.Errorf("page %q needs a title", slug))
	}
	if newView == nil {
		d.errs = append(d.errs, fmt.Errorf("page %q has no view", slug))
	}
	return d
}

// PageDef is a custom page registered on a panel with Register. It is
// served at /<panel>/pages/<slug>.
type PageDef struct{ d *pageDef }

// CustomPage defines a page of the app's own Live component, rendered
// inside the panel's shell with its navigation, breadcrumbs, theme,
// palette, and toasts. Without Can, anyone with the panel's access
// permission may open it.
func CustomPage(slug, title string, newView func() live.Component, opts ...PageOption) *PageDef {
	return &PageDef{d: newPageDef(slug, title, newView, false, opts)}
}

// register adds the page to p; a page has no resource runtime.
func (pg *PageDef) register(p *Panel) (resourceRT, error) {
	if pg == nil || pg.d == nil {
		return nil, errors.New("nil page")
	}
	if err := errors.Join(pg.d.errs...); err != nil {
		return nil, fmt.Errorf("page %q: %w", pg.d.slug, err)
	}
	for _, x := range p.pages {
		if x.slug == pg.d.slug {
			return nil, fmt.Errorf("page %q is registered twice", pg.d.slug)
		}
	}
	p.pages = append(p.pages, pg.d)
	return nil, nil
}

// RecordPageDef is a custom page about one record of a resource, added
// with Resource.Pages and served at /<panel>/<resource>/<id>/<slug>.
type RecordPageDef[T any, ID comparable] struct{ d *pageDef }

// RecordPage defines a page about one record, such as an order's
// fulfillment screen. Opening it needs the resource's view permission on
// that record, plus Can when set. The view reads its record with
// CurrentRecord.
func RecordPage[T any, ID comparable](slug, title string, newView func() live.Component, opts ...PageOption) *RecordPageDef[T, ID] {
	d := newPageDef(slug, title, newView, true, opts)
	d.meta.hidden = true
	return &RecordPageDef[T, ID]{d: d}
}

// Pages adds record pages, linked from the record's detail view.
func (r *Resource[T, ID]) Pages(ps ...*RecordPageDef[T, ID]) *Resource[T, ID] {
	for _, pg := range ps {
		if pg == nil || pg.d == nil {
			r.meta.errs = append(r.meta.errs, errors.New("nil record page"))
			continue
		}
		r.meta.errs = append(r.meta.errs, pg.d.errs...)
		for _, x := range r.meta.pages {
			if x.slug == pg.d.slug {
				r.meta.errs = append(r.meta.errs, fmt.Errorf("record page %q is added twice", pg.d.slug))
			}
		}
		r.meta.pages = append(r.meta.pages, pg.d)
	}
	return r
}

func (rt *resRT[T, ID]) recordPage(slug string) *pageDef {
	for _, d := range rt.m.pages {
		if d.slug == slug {
			return d
		}
	}
	return nil
}

// CurrentRecord loads the record of the record page being mounted, through
// the resource's repository and scope, and checks the subject may view it.
// It fails with a not-found status outside a record page of r.
func CurrentRecord[T any, ID comparable](c *live.Ctx, r *Resource[T, ID]) (*T, error) {
	ctx := c.Request().Context()
	p := panelFrom(ctx)
	rt, ok := ctx.Value(routeKey).(route)
	if p == nil || !ok || rt.view != "recpage" {
		return nil, &live.StatusError{Code: http.StatusNotFound}
	}
	typed, ok := rt.res.(*resRT[T, ID])
	if !ok || typed.r != r {
		return nil, &live.StatusError{Code: http.StatusNotFound}
	}
	_, row, err := typed.find(ctx, rt.id)
	if err != nil {
		return nil, liveStatus(err)
	}
	if err := p.require(ctx, typed.perm("view"), row); err != nil {
		return nil, liveStatus(err)
	}
	return row, nil
}

// adminContext gives a custom page's Live context the panel and its
// subject, re-identified the way built-in views identify every event, so
// Require, Actor, Tx, Exec, Audit, and Enqueue work in a page's event
// handlers. Other contexts are returned as they are.
func adminContext(ctx context.Context) context.Context {
	if ctx == nil || ctx.Value(panelKey) != nil {
		return ctx
	}
	lc, ok := ctx.(*live.Ctx)
	if !ok || lc.Request() == nil {
		return ctx
	}
	p := panelFrom(lc.Request().Context())
	if p == nil {
		return ctx
	}
	ectx, err := p.eventContext(lc)
	if err != nil {
		return ctx
	}
	return ectx
}

// CurrentID returns the raw ID of the record page being mounted, or "".
func CurrentID(c *live.Ctx) string {
	rt, _ := c.Request().Context().Value(routeKey).(route)
	if rt.view != "recpage" {
		return ""
	}
	return rt.id
}
