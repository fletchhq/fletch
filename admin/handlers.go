package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/fletchhq/fletch/admin/internal/assets"
	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router/secure"
)

var urlQueryEscape = url.QueryEscape

type route struct {
	view   string
	res    resourceRT
	id     string
	action string
	field  string
	page   *pageDef
}

func (r route) perm() rbac.Permission {
	if r.res == nil {
		return ""
	}
	k := r.res.info().kind
	switch r.view {
	case "index":
		return rbac.Permission(k + ":list")
	case "new":
		return rbac.Permission(k + ":create")
	case "edit":
		return rbac.Permission(k + ":update")
	case "detail", "recpage":
		return rbac.Permission(k + ":view")
	}
	return ""
}

// perms are the permissions a request or Live event on the route needs
// beyond the panel's access permission. ok is false for a route that takes
// no Live events.
func (r route) perms() (perms []rbac.Permission, ok bool) {
	switch r.view {
	case "dashboard", "search":
		return nil, true
	case "page":
		if r.page.meta.can != "" {
			return []rbac.Permission{r.page.meta.can}, true
		}
		return nil, true
	case "recpage":
		perms = []rbac.Permission{r.perm()}
		if r.page.meta.can != "" {
			perms = append(perms, r.page.meta.can)
		}
		return perms, true
	}
	if p := r.perm(); p != "" {
		return []rbac.Permission{p}, true
	}
	return nil, false
}

// StrictCSP is the policy standalone panels send: no inline script without
// the request nonce, and no inline style at all.
func StrictCSP() secure.Config {
	return secure.Config{
		ContentTypeNoSniff: true,
		FrameOptions:       "DENY",
		ReferrerPolicy:     "strict-origin-when-cross-origin",
		CSP: map[string][]string{
			"default-src":     {"'self'"},
			"script-src":      {"'self'", secure.NonceSource},
			"style-src":       {"'self'"},
			"img-src":         {"'self'", "data:"},
			"connect-src":     {"'self'"},
			"font-src":        {"'self'"},
			"object-src":      {"'none'"},
			"base-uri":        {"'none'"},
			"form-action":     {"'self'"},
			"frame-ancestors": {"'none'"},
		},
	}
}

func (p *Panel) build() (http.Handler, error) {
	if p.state == nil {
		p.state = MemoryState()
		if p.db != nil {
			p.state = NockState(p.db)
		}
	}
	p.files = assets.Server{}
	css, js := assets.CSS(), assets.JS()
	theme := assets.Hashed("theme", "css", "text/css; charset=utf-8", []byte(p.theme.css()))
	for _, f := range append([]assets.File{css, js, theme}, assets.Fonts()...) {
		p.files.Add(f)
	}
	p.styles = append([]string{p.prefix + "/_assets/" + css.Name, p.prefix + "/_assets/" + theme.Name}, p.theme.Stylesheets...)
	p.script = p.prefix + "/_assets/" + js.Name
	extra, err := p.extraIcons()
	if err != nil {
		return nil, err
	}
	p.sprite = assets.Sprite(extra)

	// The panel's options come after the caller's so none of them can be
	// replaced. SSE+POST only: every client write is a POST, which
	// serveAuthed checks for the CSRF token; a WebSocket could only be
	// checked by Origin.
	opts := append(slices.Clone(p.liveOpts),
		live.WithLayout(p.liveLayout),
		live.WithCSRFToken(p.csrfToken),
		live.WithNonce(func(r *http.Request) string { return secure.Nonce(r.Context()) }),
		live.WithEventAuthorizer(p.authorizeEvent),
		live.WithSignalNames(func(*http.Request) bool { return true }),
		live.WithSessionBinding(p.bindingKey),
		live.WithTransport(live.TransportSSE),
	)
	p.indexLive = live.New(func() live.Component { return &views.IndexPage{Backend: p} }, opts...)
	p.formLive = live.New(func() live.Component { return &views.FormPage{Backend: p} }, opts...)
	p.detailLive = live.New(func() live.Component { return &views.DetailPage{Backend: p} }, opts...)
	p.dashLive = live.New(func() live.Component { return &views.DashboardPage{Backend: p} }, opts...)
	p.searchLive = live.New(func() live.Component { return &views.Palette{Backend: p} }, opts...)
	for _, d := range p.pages {
		d.handler = live.New(d.newView, opts...)
	}
	for _, rt := range p.resources {
		for _, d := range rt.info().pages {
			d.handler = live.New(d.newView, opts...)
		}
	}
	p.useQueue()

	p.authed = http.HandlerFunc(p.serveAuthed)
	p.impExit = http.HandlerFunc(p.serveImpersonationExit)
	p.impDenied = http.HandlerFunc(p.impersonationForbidden)
	if p.csrfSecret != nil {
		mw, err := auth.CSRF(p.csrfSecret, auth.WithCSRFPath(p.path))
		if err != nil {
			return nil, err
		}
		p.authed = mw(p.authed)
		p.impExit = mw(p.impExit)
		p.impDenied = mw(p.impDenied)
	}
	var h http.Handler = http.HandlerFunc(p.serve)
	if p.secure && !p.hosted {
		h = secure.New(StrictCSP())(h)
	}
	return h, nil
}

// bindingKey ties a Live session to the caller's auth session, so logging
// out ends it: the authenticator's BindingKey (auth.SessionCookie has one),
// else the session in the request context, else the user ID.
func (p *Panel) bindingKey(r *http.Request) string {
	if b, ok := p.auth.(interface{ BindingKey(*http.Request) string }); ok {
		if k := b.BindingKey(r); k != "" {
			return k
		}
	}
	if s, ok := auth.SessionFromContext(r.Context()); ok && s.ID != "" {
		return s.ID
	}
	return userOf(r)
}

// LiveHandlers returns the panel's Live handlers once it serves, so a host
// can close their sessions on logout and shutdown. fletch.MountAdmin adds
// them to the app's set.
func (p *Panel) LiveHandlers() []*live.Handler {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.indexLive == nil {
		return nil
	}
	hs := []*live.Handler{p.indexLive, p.formLive, p.detailLive, p.dashLive, p.searchLive}
	for _, d := range p.pages {
		hs = append(hs, d.handler)
	}
	for _, rt := range p.resources {
		for _, d := range rt.info().pages {
			hs = append(hs, d.handler)
		}
	}
	return hs
}

func (p *Panel) extraIcons() (string, error) {
	if p.icons == nil {
		return "", nil
	}
	var b strings.Builder
	err := fs.WalkDir(p.icons, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(name) != ".svg" {
			return err
		}
		data, err := fs.ReadFile(p.icons, name)
		if err != nil {
			return err
		}
		s := string(data)
		if !strings.Contains(s, "<symbol") || strings.Contains(strings.ToLower(s), "<script") || strings.Contains(strings.ToLower(s), " on") {
			return errors.New("icon " + name + " must hold only <symbol> elements")
		}
		b.WriteString(s)
		return nil
	})
	return b.String(), err
}

func (p *Panel) serve(w http.ResponseWriter, r *http.Request) {
	rel, ok := strings.CutPrefix(r.URL.Path, p.prefix)
	if !ok || rel != "" && rel[0] != '/' {
		http.NotFound(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(rel, "/_assets/"); ok && !strings.Contains(rest, "/") {
		p.files.ServeHTTP(w, r)
		return
	}
	if rel == impersonationExit && p.imp != nil {
		p.impExit.ServeHTTP(w, r)
		return
	}
	r, ok = p.gate(w, r)
	if !ok {
		return
	}
	p.authed.ServeHTTP(w, r)
}

func (p *Panel) serveAuthed(w http.ResponseWriter, r *http.Request) {
	if !safeMethod(r.Method) && !p.csrfOK(r) {
		p.recordDenied(r.Context(), audit.Event{Action: "admin.csrf", Resource: r.URL.Path, Metadata: map[string]any{"panel": p.id}})
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	segs, ok := splitPath(r.URL.EscapedPath()[len(p.prefix):])
	if !ok {
		http.NotFound(w, r)
		return
	}
	rt, ok := p.resolve(segs)
	if !ok {
		http.NotFound(w, r)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), routeKey, rt))
	ctx := r.Context()
	switch rt.view {
	case "dashboard", "search", "page", "recpage", "index", "new", "edit", "detail":
		// A Live event POST is checked by authorizeEvent, which answers
		// with an error frame the runtime shows; pages and joins here.
		liveEvent := r.Method == http.MethodPost && !strings.Contains(r.Header.Get("Accept"), "text/event-stream")
		if !safeMethod(r.Method) && r.Method != http.MethodPost {
			methodNotAllowed(w, "GET, POST")
			return
		}
		perms, _ := rt.perms()
		for _, perm := range perms {
			if err := p.require(ctx, perm, nil); err != nil && !liveEvent {
				action := "admin." + rt.view
				if rt.res != nil {
					action = "admin." + rt.res.info().kind + "." + rt.view
				}
				p.recordDenied(ctx, audit.Event{Action: action, Resource: r.URL.Path, Metadata: map[string]any{"panel": p.id, "permission": string(perm)}})
				httpError(w, err)
				return
			}
		}
		r = r.WithContext(context.WithValue(ctx, titleKey{}, new(string)))
		switch rt.view {
		case "dashboard":
			p.dashLive.ServeHTTP(w, r)
		case "search":
			p.searchLive.ServeHTTP(w, r)
		case "page", "recpage":
			rt.page.handler.ServeHTTP(w, r)
		case "index":
			p.indexLive.ServeHTTP(w, r)
		case "detail":
			p.detailLive.ServeHTTP(w, r)
		default:
			p.formLive.ServeHTTP(w, r)
		}
	case "export":
		if !safeMethod(r.Method) {
			methodNotAllowed(w, "GET")
			return
		}
		p.serveExport(w, r, rt)
	case "file":
		if !safeMethod(r.Method) {
			methodNotAllowed(w, "GET")
			return
		}
		p.serveFile(w, r, rt, rt.field)
	case "upload":
		p.serveUpload(w, r, rt.id)
	case "delete":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		p.serveDelete(w, r, rt)
	case "action":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		p.serveAction(w, r, rt)
	}
}

func splitPath(escaped string) ([]string, bool) {
	escaped = strings.Trim(escaped, "/")
	if escaped == "" {
		return nil, true
	}
	parts := strings.Split(escaped, "/")
	for i, s := range parts {
		u, err := url.PathUnescape(s)
		if err != nil || u == "" || u == "." || u == ".." {
			return nil, false
		}
		parts[i] = u
	}
	return parts, true
}

func (p *Panel) resolve(segs []string) (route, bool) {
	if len(segs) == 0 {
		return route{view: "dashboard"}, true
	}
	if segs[0] == "_upload" && len(segs) == 2 {
		return route{view: "upload", id: segs[1]}, true
	}
	if segs[0] == "_search" && len(segs) == 1 {
		return route{view: "search"}, true
	}
	if segs[0] == "pages" && len(segs) == 2 {
		for _, d := range p.pages {
			if d.slug == segs[1] {
				return route{view: "page", page: d}, true
			}
		}
		return route{}, false
	}
	res, ok := p.bySlug[segs[0]]
	if !ok {
		return route{}, false
	}
	switch len(segs) {
	case 1:
		return route{view: "index", res: res}, true
	case 2:
		if segs[1] == "new" {
			return route{view: "new", res: res}, res.writable()
		}
		if segs[1] == "export.csv" {
			return route{view: "export", res: res}, true
		}
		return route{view: "detail", res: res, id: segs[1]}, true
	case 3:
		switch segs[2] {
		case "edit":
			return route{view: "edit", res: res, id: segs[1]}, res.writable()
		case "delete":
			return route{view: "delete", res: res, id: segs[1]}, res.writable()
		}
		if d := res.recordPage(segs[2]); d != nil {
			return route{view: "recpage", res: res, id: segs[1], page: d}, true
		}
	case 4:
		switch segs[2] {
		case "actions":
			return route{view: "action", res: res, id: segs[1], action: segs[3]}, true
		case "files":
			return route{view: "file", res: res, id: segs[1], field: segs[3]}, true
		}
	}
	return route{}, false
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func httpError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, rbac.ErrUnauthenticated):
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, rbac.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case isNotFound(err):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func liveStatus(err error) error {
	switch {
	case errors.Is(err, rbac.ErrUnauthenticated):
		return &live.StatusError{Code: http.StatusUnauthorized, Err: err}
	case errors.Is(err, rbac.ErrForbidden):
		return &live.StatusError{Code: http.StatusForbidden, Err: err}
	case isNotFound(err):
		return &live.StatusError{Code: http.StatusNotFound, Err: err}
	}
	return err
}

// shell builds the chrome for a page of r.
func (p *Panel) shell(r *http.Request, title string, crumbs []views.Crumb, body crest.Component) views.Shell {
	ctx := r.Context()
	s, _ := rbac.SubjectFrom(ctx)
	name := p.brand.Name
	if name == "" {
		name = humanize(p.id)
	}
	sh := views.Shell{
		Title: title + " · " + name, PanelID: p.id, BrandName: name, BrandSub: humanize(p.id),
		BrandInitial: initials(name, 1), LogoURL: p.brand.LogoURL, Logo: p.brand.Logo,
		HomeURL: p.brand.HomeURL, Favicon: p.brand.Favicon, Stylesheets: p.styles, Script: p.script,
		Nonce: secure.Nonce(ctx), Crumbs: crumbs, Children: body,
		UserName: s.ID, UserInitials: initials(s.ID, 2),
	}
	if sh.HomeURL == "" {
		sh.HomeURL = p.path
	}
	if p.theme.Mode == ThemeLight || p.theme.Mode == ThemeDark {
		sh.Theme = string(p.theme.Mode)
	}
	if p.theme.Density == Compact {
		sh.Density = string(Compact)
	}
	if name, ok := s.Attrs["name"].(string); ok && name != "" {
		sh.UserName, sh.UserInitials = name, initials(name, 2)
	}
	if role, ok := s.Attrs["title"].(string); ok {
		sh.UserRole = role
	} else if len(s.Roles) > 0 {
		sh.UserRole = humanize(s.Roles[0])
	}
	if tags, err := p.alpineBundle().Tags(alpine.ModeCSP, sh.Nonce); err == nil {
		sh.Alpine = crest.RawString(tags)
	}
	sh.Sprite = crest.RawString(p.sprite)
	sh.Nav = p.nav(ctx, r.URL.Path)
	if rt, _ := ctx.Value(routeKey).(route); rt.view != "search" {
		sh.PaletteURL, sh.CSRF = p.prefix+"/_search", p.csrfToken(r)
	}
	if imp, ok := auth.Impersonator(ctx); ok {
		sh.Impersonator, sh.Impersonated = imp, sh.UserName
		if p.imp != nil {
			sh.ImpersonationExitURL, sh.ImpersonationExitCSRF = p.prefix+impersonationExit, p.csrfToken(r)
		}
	}
	return sh
}

func initials(s string, n int) string {
	var out []rune
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(out) == n {
			break
		}
		out = append(out, unicode.ToUpper([]rune(w)[0]))
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

func (p *Panel) nav(ctx context.Context, current string) []views.NavGroup {
	s, _ := rbac.SubjectFrom(ctx)
	entries := p.navEntries(ctx)
	items := make([]badgeItem, len(entries))
	for i, e := range entries {
		items[i] = badgeItem{key: e.key, fn: e.badge}
	}
	badges := p.badges.get(ctx, subjectKey(s), items)
	groups := slices.Clone(p.groups)
	slices.SortStableFunc(groups, func(a, b NavGroup) int { return a.order - b.order })
	order := map[string]int{}
	for i, g := range groups {
		order[g.label] = i
	}
	out := []views.NavGroup{{Items: []views.NavItem{{Label: "Overview", Href: p.path, Icon: "layout-dashboard", Active: current == p.path || current == p.prefix+"/"}}}}
	byGroup := map[int][]navEntry{}
	var extra []string
	for _, e := range entries {
		i, ok := order[e.group]
		if !ok {
			i = len(groups) + len(extra)
			order[e.group] = i
			extra = append(extra, e.group)
		}
		byGroup[i] = append(byGroup[i], e)
	}
	labels := make([]string, 0, len(groups)+len(extra))
	for _, g := range groups {
		labels = append(labels, g.label)
	}
	labels = append(labels, extra...)
	for i, label := range labels {
		list := byGroup[i]
		if len(list) == 0 {
			continue
		}
		slices.SortStableFunc(list, func(a, b navEntry) int { return a.order - b.order })
		g := views.NavGroup{Label: label}
		for _, e := range list {
			it := views.NavItem{Label: e.label, Href: e.href, Icon: e.icon, Active: current == e.href || strings.HasPrefix(current, e.href+"/")}
			if b, ok := badges[e.key]; ok && b.Text != "" {
				it.Badge, it.BadgeTone = b.Text, string(b.Tone)
				if !b.Tone.valid() {
					it.BadgeTone = string(Neutral)
				}
			}
			g.Items = append(g.Items, it)
		}
		out = append(out, g)
	}
	return out
}

func (p *Panel) crumbs(rt route, title string) []views.Crumb {
	out := []views.Crumb{{Label: p.brandName(), Href: p.path}}
	switch rt.view {
	case "page":
		return append(out, views.Crumb{Label: rt.page.title})
	case "search":
		return append(out, views.Crumb{Label: "Search"})
	}
	if rt.res == nil {
		return []views.Crumb{{Label: p.brandName(), Href: p.path}, {Label: "Overview"}}
	}
	m := rt.res.info()
	base := p.prefix + "/" + m.slug
	switch rt.view {
	case "index":
		return append(out, views.Crumb{Label: m.plural})
	case "new":
		return append(out, views.Crumb{Label: m.plural, Href: base}, views.Crumb{Label: "New"})
	case "edit":
		return append(out, views.Crumb{Label: m.plural, Href: base}, views.Crumb{Label: title, Href: base + "/" + url.PathEscape(rt.id)}, views.Crumb{Label: "Edit"})
	case "recpage":
		return append(out, views.Crumb{Label: m.plural, Href: base}, views.Crumb{Label: title, Href: base + "/" + url.PathEscape(rt.id)}, views.Crumb{Label: rt.page.title})
	}
	return append(out, views.Crumb{Label: m.plural, Href: base}, views.Crumb{Label: title})
}

func (p *Panel) brandName() string {
	if p.brand.Name != "" {
		return p.brand.Name
	}
	return humanize(p.id)
}

var notices = map[string]string{
	"created":   "%s created.",
	"updated":   "%s saved.",
	"unchanged": "No changes to save.",
	"deleted":   "%s deleted.",
	"trashed":   "%s moved to the trash.",
	"purged":    "Deleted permanently.",
}

func (p *Panel) notice(r *http.Request, rt route) string {
	q := r.URL.Query()
	if tok := q.Get("flash"); tok != "" {
		if msg, ok := p.flashes.take(tok, userOf(r)); ok {
			return msg
		}
	}
	f, ok := notices[q.Get("n")]
	if !ok {
		return ""
	}
	noun := "Record"
	if rt.res != nil {
		noun = rt.res.info().singular
	}
	return strings.Replace(f, "%s", noun, 1)
}

func userOf(r *http.Request) string {
	u, _ := r.Context().Value(userKey{}).(string)
	return u
}

// liveLayout wraps Live dead renders in the shell.
func (p *Panel) liveLayout(w io.Writer, r *http.Request, root []byte) error {
	rt, _ := r.Context().Value(routeKey).(route)
	title := humanize(p.id)
	if t, ok := r.Context().Value(titleKey{}).(*string); ok && *t != "" {
		title = *t
	} else if rt.res != nil {
		title = rt.res.info().plural
	}
	crumbTitle := title
	switch rt.view {
	case "dashboard":
		title = "Overview"
	case "page":
		title = rt.page.title
	case "search":
		title = "Search"
	case "recpage":
		crumbTitle = rt.id
		if t, _, err := rt.res.titleOf(r.Context(), rt.id); err == nil {
			crumbTitle = t
		}
		title = rt.page.title + " · " + crumbTitle
	}
	sh := p.shell(r, title, p.crumbs(rt, crumbTitle), crest.Raw(root))
	sh.Notice = p.notice(r, rt)
	return sh.Render(r.Context(), w)
}

type titleKey struct{}

// MountDashboard is the dashboard page's Live mount hook, called by the
// panel's views.
func (p *Panel) MountDashboard(c *live.Ctx, v *views.DashboardPage) error {
	ctx, err := p.eventContext(c)
	if err != nil {
		return liveStatus(err)
	}
	v.Data = views.Dashboard{Heading: "Overview", Lead: "Everything you can manage in " + p.brandName() + "."}
	ms := p.visibleMetrics(ctx, p.widgets)
	if len(ms) == 0 {
		for _, e := range p.navEntries(ctx) {
			v.Data.Cards = append(v.Data.Cards, views.DashCard{Label: e.label, Href: e.href, Icon: e.icon})
		}
		return nil
	}
	p.dashboard(ctx, v, ms, c.Request().URL.Query().Get("range"))
	return nil
}

// dashboard fills v with ms over the range keyed key, or the default: 30
// days when a widget offers it, else the first range offered.
func (p *Panel) dashboard(ctx context.Context, v *views.DashboardPage, ms []*Metric, key string) {
	var defs []RangeDef
	seen := map[string]bool{}
	for _, m := range ms {
		for _, d := range m.ranges {
			if !seen[d.Key] {
				seen[d.Key] = true
				defs = append(defs, d)
			}
		}
	}
	if !seen[key] {
		key = ""
		if seen["30d"] {
			key = "30d"
		} else if len(defs) > 0 {
			key = defs[0].Key
		}
	}
	v.Ranges, v.Period = nil, ""
	for _, d := range defs {
		v.Ranges = append(v.Ranges, views.RangeTab{Key: d.Key, Label: d.Label, Active: d.Key == key})
		if d.Key == key {
			r := d.Resolve(p.now())
			v.Period = r.From.Format("Jan 2") + " – " + r.To.AddDate(0, 0, -1).Format("Jan 2, 2006")
			if d.Compare != "" {
				v.Period += " · compared to " + d.Compare
			}
		}
	}
	v.State = key
	v.Widgets = p.computeWidgets(ctx, ms, key)
}

// DashboardEvent handles a Live event from the dashboard page.
func (p *Panel) DashboardEvent(c *live.Ctx, v *views.DashboardPage, name string, payload json.RawMessage) error {
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	if name != "dash.range" {
		return errors.New("admin: unknown event " + name)
	}
	in, err := decodeEvent(payload)
	if err != nil {
		return err
	}
	ms := p.visibleMetrics(ctx, p.widgets)
	if len(ms) == 0 {
		return nil
	}
	p.dashboard(ctx, v, ms, in.Key)
	if k, _ := v.State.(string); k != "" {
		return c.PushEvent("admin:url", map[string]string{"url": p.path + "?range=" + url.QueryEscape(k)})
	}
	return nil
}

func (p *Panel) serveDelete(w http.ResponseWriter, r *http.Request, rt route) {
	if err := rt.res.deleteRow(r.Context(), rt.id); err != nil {
		if errors.Is(err, errStillReferenced) {
			tok := p.flashes.put("This "+strings.ToLower(rt.res.info().singular)+" is still referenced by other records and was not deleted.", userOf(r))
			http.Redirect(w, r, p.prefix+"/"+rt.res.info().slug+"/"+url.PathEscape(rt.id)+"?flash="+tok, http.StatusSeeOther)
			return
		}
		httpError(w, err)
		return
	}
	n := "deleted"
	if rt.res.info().softDeletes {
		n = "trashed"
	}
	http.Redirect(w, r, p.prefix+"/"+rt.res.info().slug+"?n="+n, http.StatusSeeOther)
}

func (p *Panel) serveAction(w http.ResponseWriter, r *http.Request, rt route) {
	back := p.prefix + "/" + rt.res.info().slug + "/" + url.PathEscape(rt.id)
	res, err := rt.res.runAction(r.Context(), rt.id, rt.action)
	switch {
	case errors.Is(err, errActionUnavailable):
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case errors.Is(err, rbac.ErrForbidden), errors.Is(err, rbac.ErrUnauthenticated), isNotFound(err):
		httpError(w, err)
		return
	case err != nil:
		var fe *FieldErrors
		msg := "The action failed. Try again."
		if errors.As(err, &fe) {
			msg = fe.Error()
		} else {
			slog.ErrorContext(r.Context(), "admin: action failed", "action", rt.action, "err", err)
		}
		http.Redirect(w, r, back+"?flash="+p.flashes.put(msg, userOf(r)), http.StatusSeeOther)
		return
	}
	switch x := res.(type) {
	case redirectResult:
		if strings.HasPrefix(x.url, "/") && !strings.HasPrefix(x.url, "//") {
			http.Redirect(w, r, x.url, http.StatusSeeOther)
			return
		}
	case toastResult:
		http.Redirect(w, r, back+"?flash="+p.flashes.put(x.msg, userOf(r)), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// MountForm is the create and edit form's Live mount hook, called by the
// panel's views.
func (p *Panel) MountForm(c *live.Ctx, v *views.FormPage) error {
	r := c.Request()
	rt, ok := r.Context().Value(routeKey).(route)
	if !ok || rt.res == nil {
		return &live.StatusError{Code: http.StatusNotFound}
	}
	var parent *formParent
	if raw := r.URL.Query().Get("parent"); raw != "" && rt.view == "new" {
		fp, err := p.parseFormParent(r.Context(), rt.res, raw)
		if err != nil {
			return liveStatus(err)
		}
		parent = fp
	}
	h, err := rt.res.openForm(r.Context(), rt.id, parent)
	if err != nil {
		if !errors.Is(err, rbac.ErrForbidden) && !errors.Is(err, rbac.ErrUnauthenticated) && !isNotFound(err) {
			slog.ErrorContext(r.Context(), "admin: opening form failed", "resource", rt.res.info().slug, "err", err)
		}
		return liveStatus(err)
	}
	st := &formSession{h: h}
	if rt.id != "" {
		st.rel = newRelManager(p, rt.res, rt.id, r.URL.Query().Get("tab"), true)
		st.rel.render(r.Context(), &v.R)
	}
	v.State, v.Data = st, h.data(r.Context())
	if t, ok := r.Context().Value(titleKey{}).(*string); ok {
		*t = v.Data.Title
		if v.Data.Subtitle != "" {
			*t = v.Data.Subtitle
		}
	}
	return nil
}

// formSession is a Live create or edit form, and on an edit form the
// parent's Inline relation managers.
type formSession struct {
	h   formHandle
	rel *relManager
}

// FormEvent handles a Live event from the create or edit form.
func (p *Panel) FormEvent(c *live.Ctx, v *views.FormPage, name string, payload json.RawMessage) error {
	st, ok := v.State.(*formSession)
	if !ok {
		return errors.New("admin: form not mounted")
	}
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	if strings.HasPrefix(name, "rel.") && st.rel != nil {
		in, err := decodeEvent(payload)
		if err != nil {
			return err
		}
		if err := st.rel.event(ctx, c, name, in); err != nil {
			return err
		}
		st.rel.render(ctx, &v.R)
		return nil
	}
	data, to, err := p.formEvent(ctx, c, st.h, name, payload)
	if data != nil {
		v.Data = *data
	}
	if err != nil || to == "" {
		return err
	}
	return c.Redirect(to)
}

// formEvent runs one form event on h: it returns the form to show when it
// changed, and where to go after a save.
func (p *Panel) formEvent(ctx context.Context, c *live.Ctx, h formHandle, name string, payload json.RawMessage) (*views.FormData, string, error) {
	show := func() *views.FormData { d := h.data(ctx); return &d }
	if err := h.authorize(ctx, name); err != nil {
		if errors.Is(err, errRowGone) {
			return show(), "", nil
		}
		return nil, "", err
	}
	switch name {
	case "form.change", "form.save":
		vals, err := decodeFormPayload(payload)
		if err != nil {
			return nil, "", err
		}
		if name == "form.change" {
			h.change(ctx, vals)
			return show(), "", nil
		}
		to, err := h.save(ctx, vals)
		return show(), to, err
	case "form.preview":
		var in struct{ Field, Text string }
		if json.Unmarshal(payload, &in) != nil {
			return nil, "", errors.New("admin: bad event payload")
		}
		html, ok := h.preview(ctx, in.Field, in.Text)
		if !ok {
			return nil, "", errors.New("admin: no preview")
		}
		return nil, "", c.PushEvent("admin:preview", map[string]string{"field": in.Field, "html": html})
	case "upload.begin", "upload.done", "upload.clear", "belongs.search", "belongs.pick":
		var in struct {
			Field, Type, Token, Q, ID string
			Size                      int64
		}
		if json.Unmarshal(payload, &in) != nil {
			return nil, "", errors.New("admin: bad event payload")
		}
		var err error
		switch name {
		case "upload.begin":
			var st uploadStart
			st, err = h.beginUpload(ctx, in.Field, in.Type, in.Size)
			if err == nil {
				return nil, "", c.PushEvent("admin:upload", st)
			}
		case "upload.done":
			err = h.finishUpload(ctx, in.Field, in.Token)
		case "upload.clear":
			err = h.clearUpload(ctx, in.Field)
		case "belongs.search":
			err = h.search(ctx, in.Field, in.Q)
		case "belongs.pick":
			err = h.pick(ctx, in.Field, in.ID)
		}
		var fe *FieldErrors
		if errors.As(err, &fe) {
			d := show()
			for i := range d.Fields {
				if msg := fe.Get(d.Fields[i].Name); msg != "" {
					d.Fields[i].Error = msg
				}
			}
			return d, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		return show(), "", nil
	}
	return nil, "", errors.New("admin: unknown event " + name)
}

func isFormEvent(name string) bool {
	switch name {
	case "form.change", "form.save", "form.preview", "upload.begin", "upload.done", "upload.clear", "belongs.search", "belongs.pick":
		return true
	}
	return false
}

const maxFormFields = 500

// decodeFormPayload reads {"name": "v" | ["v", ...]}.
func decodeFormPayload(b json.RawMessage) (map[string][]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, errors.New("admin: form payload must be an object")
	}
	if len(raw) > maxFormFields {
		return nil, errors.New("admin: too many form fields")
	}
	out := make(map[string][]string, len(raw))
	for k, v := range raw {
		var s string
		if json.Unmarshal(v, &s) == nil {
			out[k] = []string{s}
			continue
		}
		var l []string
		if err := json.Unmarshal(v, &l); err != nil {
			return nil, errors.New("admin: form values must be strings")
		}
		out[k] = l
	}
	return out, nil
}

// flashStore keeps one-time messages for the next page of the same user.
type flashStore struct {
	mu sync.Mutex
	m  map[string]flash
}

type flash struct {
	msg, user string
	exp       time.Time
}

func (f *flashStore) put(msg, user string) string {
	var b [12]byte
	rand.Read(b[:])
	tok := hex.EncodeToString(b[:])
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]flash{}
	}
	for k, v := range f.m {
		if now.After(v.exp) {
			delete(f.m, k)
		}
	}
	f.m[tok] = flash{msg: msg, user: user, exp: now.Add(time.Minute)}
	return tok
}

func (f *flashStore) take(tok, user string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[tok]
	if !ok || v.user != user || time.Now().After(v.exp) {
		return "", false
	}
	delete(f.m, tok)
	return v.msg, true
}
