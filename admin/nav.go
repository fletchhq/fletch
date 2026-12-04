package admin

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// NavGroup is a labeled sidebar section that resources join with InGroup.
type NavGroup struct {
	label, icon string
	order       int
}

// NavOption configures a NavGroup.
type NavOption interface{ applyGroup(*NavGroup) }

// Group declares a sidebar section. Resources whose InGroup names no
// declared group get a section of their own after the declared ones.
func Group(label, icon string, opts ...NavOption) NavGroup {
	g := NavGroup{label: label, icon: icon}
	for _, o := range opts {
		o.applyGroup(&g)
	}
	return g
}

// ResourceOption configures a resource.
type ResourceOption interface{ applyResource(*resourceMeta) }

type resourceOptionFunc func(*resourceMeta)

func (f resourceOptionFunc) applyResource(m *resourceMeta) { f(m) }

// navMeta is how a resource or a custom page appears in the sidebar.
type navMeta struct {
	icon, group string
	navOrder    int
	hidden      bool
	badge       func(context.Context) (BadgeValue, error)
}

// NavItemOption configures how a resource or a custom page appears in the
// sidebar.
type NavItemOption interface {
	ResourceOption
	PageOption
}

type navOpt func(*navMeta)

func (f navOpt) applyResource(m *resourceMeta) { f(&m.navMeta) }
func (f navOpt) applyPage(m *pageMeta)         { f(&m.navMeta) }

type navOrder int

func (n navOrder) applyGroup(g *NavGroup)        { g.order = int(n) }
func (n navOrder) applyResource(m *resourceMeta) { m.navOrder = int(n) }
func (n navOrder) applyPage(m *pageMeta)         { m.navOrder = int(n) }

// NavOrder sorts sidebar groups and items; lower comes first.
func NavOrder(n int) interface {
	NavOption
	ResourceOption
	PageOption
} {
	return navOrder(n)
}

// InGroup puts a resource or a page in the sidebar group with this label.
func InGroup(label string) NavItemOption {
	return navOpt(func(m *navMeta) { m.group = label })
}

// Hidden leaves a resource or a page out of the sidebar; it stays reachable
// by URL.
func Hidden() NavItemOption { return navOpt(func(m *navMeta) { m.hidden = true }) }

// BadgeValue is the count or label a NavBadge shows beside a sidebar item.
type BadgeValue struct {
	Text string
	Tone Tone
}

// NavBadge computes a sidebar badge on each page render, within a 250ms
// budget. Results are cached per resource and role set for 30s.
func NavBadge(fn func(ctx context.Context) (BadgeValue, error)) NavItemOption {
	return navOpt(func(m *navMeta) { m.badge = fn })
}

// badgeItem is a sidebar entry that may have a badge.
type badgeItem struct {
	key string
	fn  func(context.Context) (BadgeValue, error)
}

const badgeBudget = 250 * time.Millisecond

type badgeEntry struct {
	v   BadgeValue
	ok  bool
	exp time.Time
}

type badgeCache struct {
	mu     sync.Mutex
	ttl    time.Duration
	m      map[string]badgeEntry
	logged map[string]bool
}

// get returns the badges of items keyed by slug, computing missing ones
// concurrently. A slow or failing badge yields nothing and is logged once.
func (c *badgeCache) get(ctx context.Context, roles []string, items []badgeItem) map[string]BadgeValue {
	out := map[string]BadgeValue{}
	sorted := slices.Clone(roles)
	slices.Sort(sorted)
	roleKey := strings.Join(sorted, ",")
	now := time.Now()
	type job struct {
		key, slug string
		fn        func(context.Context) (BadgeValue, error)
	}
	var jobs []job
	c.mu.Lock()
	if c.m == nil {
		c.m, c.logged = map[string]badgeEntry{}, map[string]bool{}
	}
	for _, it := range items {
		if it.fn == nil {
			continue
		}
		key := it.key + "|" + roleKey
		if e, ok := c.m[key]; ok && now.Before(e.exp) {
			if e.ok {
				out[it.key] = e.v
			}
			continue
		}
		jobs = append(jobs, job{key, it.key, it.fn})
	}
	c.mu.Unlock()
	if len(jobs) == 0 {
		return out
	}
	bctx, cancel := context.WithTimeout(ctx, badgeBudget)
	defer cancel()
	type result struct {
		job
		v   BadgeValue
		err error
	}
	ch := make(chan result, len(jobs))
	for _, j := range jobs {
		go func() {
			v, err := j.fn(bctx)
			ch <- result{j, v, err}
		}()
	}
	got := map[string]result{}
collect:
	for range jobs {
		select {
		case r := <-ch:
			got[r.key] = r
		case <-bctx.Done():
			break collect
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, j := range jobs {
		r, done := got[j.key]
		ok := done && r.err == nil
		if !ok && !c.logged[j.slug] {
			c.logged[j.slug] = true
			err := bctx.Err()
			if done {
				err = r.err
			}
			slog.Warn("admin: nav badge failed", "resource", j.slug, "err", err)
		}
		if ok {
			out[j.slug] = r.v
		}
		c.m[j.key] = badgeEntry{v: r.v, ok: ok, exp: now.Add(c.ttl)}
	}
	return out
}
