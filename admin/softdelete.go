package admin

import (
	"context"
	"log/slog"
	"strings"

	"github.com/fletchhq/fletch/nock"
)

// trashFilterKey is the filter WithSoftDeletes adds. Its values map to the
// trash scopes; no value is ActiveOnly.
const trashFilterKey = "trashed"

var trashScopes = map[string]nock.TrashScope{"with": nock.WithTrashed, "only": nock.OnlyTrashed}

func trashFilter() Filter {
	opts := []Option{Opt("with", "With trashed"), Opt("only", "Only trashed")}
	f := newFilter(trashFilterKey, "Trashed", FilterInputSelect)
	f.opts, f.check = opts, optionCheck(opts)
	f.expr = func(context.Context, FilterValue) (nock.Expr, error) { return nil, nil }
	return f
}

// trashScopeOf is the scope the active filters of an index ask for.
func trashScopeOf(active map[string]FilterValue) nock.TrashScope {
	if fv, ok := active[trashFilterKey]; ok && len(fv.Values) == 1 {
		return trashScopes[fv.Values[0]]
	}
	return nock.ActiveOnly
}

// trashActions are the Restore and Force delete actions of a resource with
// WithSoftDeletes. They load their rows from the trash only, so a live row
// is never restored or purged by them.
func (rt *resRT[T, ID]) trashActions() []ActionDef[T, ID] {
	noun := func(n int) string { return strings.ToLower(pluralize(n, rt.m.singular, rt.m.plural)) }
	restore := Action[T, ID, struct{}]("restore", "Restore").Both().
		Run(func(ctx context.Context, rows []*T, _ struct{}, _ RunInfo) (Result, error) {
			for _, row := range rows {
				if err := rt.trash.Restore(ctx, rt.r.key(row)); err != nil {
					return nil, err
				}
			}
			return Toastf("Restored %d %s.", len(rows), noun(len(rows))), nil
		})
	purge := Action[T, ID, struct{}]("force_delete", "Force delete").Both().
		Confirm("Delete permanently?", "This cannot be undone.").Destructive().
		Run(func(ctx context.Context, rows []*T, _ struct{}, _ RunInfo) (Result, error) {
			for _, row := range rows {
				if err := rt.trash.ForceDelete(ctx, rt.r.key(row)); err != nil {
					return nil, err
				}
			}
			return Redirect(rt.basePath() + "?f." + trashFilterKey + "=only&n=purged"), nil
		})
	for _, a := range []*ActionBuilder[T, ID, struct{}]{restore, purge} {
		a.m.trash, a.m.useTx = nock.OnlyTrashed, true
	}
	return []ActionDef[T, ID]{restore, purge}
}

// findIn is find within scope. trashed reports whether the row came from
// the trash.
func (rt *resRT[T, ID]) findIn(ctx context.Context, rawID string, scope nock.TrashScope) (id ID, row *T, trashed bool, err error) {
	if rt.trash == nil || scope == nock.ActiveOnly {
		id, row, err = rt.find(ctx, rawID)
		return id, row, false, err
	}
	if scope == nock.WithTrashed {
		if id, row, err = rt.find(ctx, rawID); err == nil || !isNotFound(err) {
			return id, row, false, err
		}
	}
	if id, err = rt.parseID(rawID); err != nil {
		return id, nil, false, ErrNotFound
	}
	got, err := rt.trash.FindTrashed(ctx, id)
	if err != nil {
		if isNotFound(err) {
			return id, nil, false, ErrNotFound
		}
		return id, nil, false, err
	}
	return id, &got, true, nil
}

// trashedOf reports which rows of an index page in scope are trashed.
func (rt *resRT[T, ID]) trashedOf(ctx context.Context, scope nock.TrashScope, rows []T) map[ID]bool {
	out := map[ID]bool{}
	switch {
	case rt.trash == nil || scope == nock.ActiveOnly || len(rows) == 0:
	case scope == nock.OnlyTrashed:
		for i := range rows {
			out[rt.r.key(&rows[i])] = true
		}
	default:
		ids := make([]ID, len(rows))
		for i := range rows {
			ids[i] = rt.r.key(&rows[i])
		}
		got, err := rt.trash.Trashed(ctx, ids)
		if err != nil {
			slog.ErrorContext(ctx, "admin: trashed lookup failed", "resource", rt.m.slug, "err", err)
			return out
		}
		out = got
	}
	return out
}

// offeredOn reports whether an action applies to a row in or out of the
// trash: the trash actions to trashed rows, every other action to live
// ones.
func offeredOn(am *actionMeta, trashed bool) bool {
	return (am.trash == nock.OnlyTrashed) == trashed
}

// offeredIn reports whether an index in scope offers a bulk action.
func offeredIn(am *actionMeta, scope nock.TrashScope) bool {
	if am.trash == nock.OnlyTrashed {
		return scope != nock.ActiveOnly
	}
	return scope != nock.OnlyTrashed
}

// trashedHref is the detail link of a trashed row.
func trashedHref(href string) string { return href + "?trashed=1" }
