package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
)

const (
	searchFanout    = 4
	searchBudget    = 300 * time.Millisecond
	searchPerSecond = 10
	maxSearchRunes  = 100
	maxNavMatches   = 6
)

// GlobalSearch lists up to n matching rows of the resource in the panel's
// Cmd+K palette, n from 1 to 20. The search runs as the subject, through
// the resource's repository and scope, over its Searchable fields that the
// subject may see and that are not Sensitive (or through its Optioner).
func GlobalSearch(n int) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) {
		if n < 1 || n > 20 {
			m.errs = append(m.errs, fmt.Errorf("GlobalSearch(%d) must be 1 to 20", n))
		}
		m.globalSearch = n
	})
}

// paletteSearchable reports whether the palette may search the resource
// for the subject in ctx: it opted in, the subject may list it, and some
// visible, non-sensitive field is Searchable (or the repository answers
// searches itself).
func (rt *resRT[T, ID]) paletteSearchable(ctx context.Context) bool {
	if rt.m.globalSearch == 0 || !rt.p.can(ctx, rt.perm("list")) {
		return false
	}
	if _, ok := rt.r.repo.(Optioner); ok {
		return true
	}
	for _, f := range rt.r.fields {
		if fm := f.meta(); fm.searchable && !fm.sensitive && rt.canSee(ctx, f) {
			return true
		}
	}
	return false
}

// paletteSearch is the resource's group of palette results for term.
func (rt *resRT[T, ID]) paletteSearch(ctx context.Context, term string) ([]views.PaletteItem, error) {
	items, err := rt.searchOptions(ctx, term, rt.m.globalSearch)
	if err != nil {
		return nil, err
	}
	canView := rt.p.can(ctx, rt.perm("view"))
	out := make([]views.PaletteItem, 0, len(items))
	for _, it := range items {
		href := rt.basePath() + "?q=" + url.QueryEscape(term)
		if canView {
			href = rt.basePath() + "/" + url.PathEscape(it.ID)
		}
		out = append(out, views.PaletteItem{Title: it.Title, Subtitle: it.Subtitle, Href: href, Icon: rt.m.icon})
	}
	return out, nil
}

type rateBucket struct {
	tokens float64
	at     time.Time
}

// rateLimiter is a token bucket per subject.
type rateLimiter struct {
	mu sync.Mutex
	m  map[string]*rateBucket
}

func (l *rateLimiter) allow(key string, perSecond float64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*rateBucket{}
	}
	if len(l.m) > 10000 {
		for k, b := range l.m {
			if now.Sub(b.at) > time.Minute {
				delete(l.m, k)
			}
		}
	}
	b, ok := l.m[key]
	if !ok {
		b = &rateBucket{tokens: perSecond, at: now}
		l.m[key] = b
	}
	b.tokens = min(perSecond, b.tokens+now.Sub(b.at).Seconds()*perSecond)
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// MountPalette is the command palette's Live mount hook, called by the
// panel's views.
func (p *Panel) MountPalette(c *live.Ctx, v *views.Palette) error {
	ctx, err := p.eventContext(c)
	if err != nil {
		return liveStatus(err)
	}
	v.Data = p.search(ctx, "")
	return nil
}

// PaletteEvent handles a Live event from the command palette.
func (p *Panel) PaletteEvent(c *live.Ctx, v *views.Palette, name string, payload json.RawMessage) error {
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	switch name {
	case "palette.search":
		var in struct {
			Q string `json:"q"`
		}
		if json.Unmarshal(payload, &in) != nil {
			return errors.New("admin: bad event payload")
		}
		if !p.searchRate.allow(Actor(ctx), searchPerSecond, time.Now()) {
			v.Data.Note = "Too many searches. Try again in a moment."
			return nil
		}
		v.Data = p.search(ctx, in.Q)
		return nil
	}
	return errors.New("admin: unknown event " + name)
}

// search answers one palette query as the subject in ctx: the pages and
// resources whose names match, then each searchable resource's rows, at
// most searchFanout resources at a time and searchBudget each.
func (p *Panel) search(ctx context.Context, q string) views.PaletteData {
	q = strings.TrimSpace(q)
	if r := []rune(q); len(r) > maxSearchRunes {
		q = string(r[:maxSearchRunes])
	}
	d := views.PaletteData{Query: q}
	var nav []views.PaletteItem
	lq := strings.ToLower(q)
	for _, e := range p.navEntries(ctx) {
		if lq == "" || strings.Contains(strings.ToLower(e.label), lq) {
			nav = append(nav, views.PaletteItem{Title: e.label, Subtitle: e.group, Href: e.href, Icon: e.icon})
		}
		if len(nav) == maxNavMatches {
			break
		}
	}
	if len(nav) > 0 {
		d.Groups = append(d.Groups, views.PaletteGroup{Key: "_nav", Label: "Go to", Items: nav})
	}
	if q == "" {
		return d
	}
	var targets []resourceRT
	for _, rt := range p.resources {
		if rt.paletteSearchable(ctx) {
			targets = append(targets, rt)
		}
	}
	groups := make([]views.PaletteGroup, len(targets))
	failed := make([]bool, len(targets))
	sem := make(chan struct{}, searchFanout)
	var wg sync.WaitGroup
	for i, rt := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			defer func() {
				if rec := recover(); rec != nil {
					slog.ErrorContext(ctx, "admin: palette search panicked", "resource", rt.info().slug, "panic", rec)
					failed[i] = true
				}
			}()
			sctx, cancel := context.WithTimeout(ctx, searchBudget)
			defer cancel()
			items, err := rt.paletteSearch(sctx, q)
			if err != nil {
				if !errors.Is(err, rbac.ErrForbidden) {
					slog.WarnContext(ctx, "admin: palette search failed", "resource", rt.info().slug, "err", err)
					failed[i] = true
				}
				return
			}
			groups[i] = views.PaletteGroup{Key: rt.info().slug, Label: rt.info().plural, Items: items}
		}()
	}
	wg.Wait()
	for i, g := range groups {
		if len(g.Items) > 0 {
			d.Groups = append(d.Groups, g)
		}
		if failed[i] {
			d.Note = "Some results could not load."
		}
	}
	d.Empty = len(d.Groups) == 0
	return d
}

// navEntry is one sidebar destination: a resource or a custom page.
type navEntry struct {
	key, label, href, icon, group string
	order                         int
	badge                         func(context.Context) (BadgeValue, error)
}

// navEntries lists what the subject in ctx may open from the sidebar, in
// registration order: resources it may list, and pages it may open.
func (p *Panel) navEntries(ctx context.Context) []navEntry {
	var out []navEntry
	for _, rt := range p.resources {
		m := rt.info()
		if m.hidden || !p.can(ctx, rbac.Permission(m.kind+":list")) {
			continue
		}
		out = append(out, navEntry{key: m.slug, label: m.plural, href: p.prefix + "/" + m.slug, icon: m.icon, group: m.group, order: m.navOrder, badge: m.badge})
	}
	for _, d := range p.pages {
		if d.meta.hidden || d.meta.can != "" && !p.can(ctx, d.meta.can) {
			continue
		}
		out = append(out, navEntry{key: "pages/" + d.slug, label: d.title, href: p.prefix + "/pages/" + d.slug, icon: d.meta.icon, group: d.meta.group, order: d.meta.navOrder, badge: d.meta.badge})
	}
	return out
}
