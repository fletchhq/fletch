package admin

import (
	"context"
	"errors"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/nock"
)

type detailResult struct {
	data  views.Detail
	title string
}

// detail shows the row with rawID; with withTrashed, the row may also be
// in the trash, and then shows only the trash actions.
func (rt *resRT[T, ID]) detail(ctx context.Context, rawID string, withTrashed bool) (detailResult, error) {
	if err := rt.p.require(ctx, rt.perm("view"), nil); err != nil {
		return detailResult{}, err
	}
	scope := nock.ActiveOnly
	if withTrashed {
		scope = nock.WithTrashed
	}
	id, row, trashed, err := rt.findIn(ctx, rawID, scope)
	if err != nil {
		return detailResult{}, err
	}
	if err := rt.p.require(ctx, rt.perm("view"), row); err != nil {
		return detailResult{}, err
	}
	m := &rt.m
	d := views.Detail{
		Title:     rt.r.title(row),
		Singular:  strings.ToLower(m.singular),
		BackHref:  rt.basePath(),
		BackLabel: m.plural,
	}
	if rt.r.subtitle != nil {
		d.Subtitle = rt.r.subtitle(row)
	}
	if trashed {
		d.Subtitle = strings.TrimPrefix(d.Subtitle+" · In the trash", " · ")
	}
	env := rt.env(true)
	for _, f := range rt.r.fields {
		fm := f.meta()
		if !fm.onDetail || !rt.canSee(ctx, f) {
			continue
		}
		d.Fields = append(d.Fields, views.DetailField{
			Label: fm.displayLabel(),
			Cell:  f.cell(ctx, env, row),
			Wide:  fm.kind == kindMarkdown || fm.kind == kindTextarea || fm.kind == kindJSON || fm.kind == kindKeyValue,
		})
	}
	if rt.writer != nil && !trashed {
		if rt.p.require(ctx, rt.perm("update"), row) == nil {
			d.EditURL = rt.rowPath(id) + "/edit"
		}
		if rt.p.require(ctx, rt.perm("delete"), row) == nil {
			d.DeleteURL = rt.rowPath(id) + "/delete"
		}
	}
	for _, a := range rt.actions {
		am := a.actionMeta()
		if !offeredOn(am, trashed) || rt.p.require(ctx, am.perm(m.kind), row) != nil || !a.available(ctx, row) {
			continue
		}
		if am.mode&modeRow == 0 {
			continue
		}
		d.Actions = append(d.Actions, views.ActionButton{
			Label: am.label, Key: am.key, Resource: m.slug, Row: rt.formatID(id), Destructive: am.destructive,
		})
	}
	for _, pg := range m.pages {
		if !trashed && (pg.meta.can == "" || rt.p.can(ctx, pg.meta.can)) {
			d.Pages = append(d.Pages, views.Crumb{Label: pg.title, Href: rt.rowPath(id) + "/" + pg.slug})
		}
	}
	return detailResult{data: d, title: d.Title}, nil
}

// errStillReferenced means a delete hit a foreign key.
var errStillReferenced = errors.New("admin: the record is still referenced")

func (rt *resRT[T, ID]) deleteRow(ctx context.Context, rawID string) error {
	p, kind := rt.p, rt.m.kind
	ev := audit.Event{Action: "admin." + kind + ".delete", Resource: kind + "/" + rawID, Metadata: map[string]any{"panel": p.id}}
	if rt.writer == nil {
		return ErrNotFound
	}
	if err := p.require(ctx, rt.perm("delete"), nil); err != nil {
		p.recordDenied(ctx, ev)
		return err
	}
	id, row, err := rt.find(ctx, rawID)
	if err != nil {
		return err
	}
	ev.Resource = kind + "/" + rt.formatID(id)
	if err := p.require(ctx, rt.perm("delete"), row); err != nil {
		p.recordDenied(ctx, ev)
		return err
	}
	ev.Outcome = audit.Success
	err = p.mutate(ctx, &ev, func(ctx context.Context) error { return rt.writer.Delete(ctx, id) })
	if errors.Is(err, nock.ErrForeignKey) {
		return errStillReferenced
	}
	return err
}
