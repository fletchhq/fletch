package admin

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/rbac"
)

func tenantOf(ctx context.Context) string {
	s, _ := rbac.SubjectFrom(ctx)
	id, _ := s.Attrs["partner_id"].(string)
	return s.ID + "/" + id
}

func TestCachesAreKeyedPerSubject(t *testing.T) {
	pol, _ := rbac.NewPolicy(rbac.Role{Name: "partner", Permissions: []rbac.Permission{"*"}})
	p := New("partners", WithPolicy(pol))
	pat := rbac.Subject{ID: "pat", Roles: []string{"partner"}, Attrs: map[string]any{"partner_id": "north"}}
	sid := rbac.Subject{ID: "sid", Roles: []string{"partner"}, Attrs: map[string]any{"partner_id": "south"}}
	patSouth := rbac.Subject{ID: "pat", Roles: []string{"partner"}, Attrs: map[string]any{"partner_id": "south"}}
	revenue := map[string]int64{"pat/north": 84, "sid/south": 77, "pat/south": 11}
	calls := 0
	m := ValueMetric("revenue", "Revenue", func(ctx context.Context, _ Range) (ValueResult, error) {
		calls++
		return ValueResult{Current: revenue[tenantOf(ctx)]}, nil
	}).Refresh(time.Minute)
	for _, s := range []rbac.Subject{pat, sid, patSouth, pat} {
		ctx := rbac.WithSubject(context.Background(), s)
		want := strconv.FormatInt(revenue[tenantOf(ctx)], 10)
		if d := p.widget(ctx, m, ""); d.Value != want {
			t.Errorf("widget for %s = %q, want %q", tenantOf(ctx), d.Value, want)
		}
	}
	if calls != 3 {
		t.Errorf("widget computed %d times, want 3 (one per distinct subject)", calls)
	}

	var c badgeCache
	c.ttl = time.Minute
	badgeCalls := 0
	items := []badgeItem{{key: "orders", fn: func(ctx context.Context) (BadgeValue, error) {
		badgeCalls++
		return BadgeValue{Text: tenantOf(ctx)}, nil
	}}}
	for _, s := range []rbac.Subject{pat, sid, patSouth, pat} {
		ctx := rbac.WithSubject(context.Background(), s)
		if got := c.get(ctx, subjectKey(s), items)["orders"].Text; got != tenantOf(ctx) {
			t.Errorf("badge for %s = %q", tenantOf(ctx), got)
		}
	}
	if badgeCalls != 3 {
		t.Errorf("badge computed %d times, want 3 (one per distinct subject)", badgeCalls)
	}
}

func TestSubjectKeyIgnoresOrderOnly(t *testing.T) {
	a := rbac.Subject{ID: "u", Roles: []string{"b", "a"}, Attrs: map[string]any{"x": 1, "y": "2"}}
	b := rbac.Subject{ID: "u", Roles: []string{"a", "b"}, Attrs: map[string]any{"y": "2", "x": 1}}
	if subjectKey(a) != subjectKey(b) {
		t.Errorf("equal subjects keyed differently: %s vs %s", subjectKey(a), subjectKey(b))
	}
	for _, other := range []rbac.Subject{
		{ID: "v", Roles: a.Roles, Attrs: a.Attrs},
		{ID: "u", Roles: a.Roles, Attrs: map[string]any{"x": "1", "y": "2"}},
		{ID: "u", Roles: a.Roles, Attrs: map[string]any{"x": 1}},
		{ID: "u", Roles: []string{"a,b"}, Attrs: a.Attrs},
	} {
		if subjectKey(other) == subjectKey(a) {
			t.Errorf("distinct subject %+v shares key %s", other, subjectKey(a))
		}
	}
}
