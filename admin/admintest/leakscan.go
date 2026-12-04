package admintest

import (
	"encoding/json"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// LeakOption configures LeakScan.
type LeakOption func(*leakConfig)

type leakConfig struct {
	probes   []string
	searches []string
	maxPages int
}

// Probe adds paths every user is sent to directly, such as another tenant's
// records or exports. A 403 or 404 is fine; a sentinel in the answer is not.
func Probe(paths ...string) LeakOption {
	return func(c *leakConfig) { c.probes = append(c.probes, paths...) }
}

// Searches adds terms typed into every index search and the Cmd+K palette.
// LeakScan always searches the first half of each sentinel, so a match
// shows the full value only if the row holding it was found.
func Searches(terms ...string) LeakOption {
	return func(c *leakConfig) { c.searches = append(c.searches, terms...) }
}

// MaxPages caps the pages crawled per user. Default 400.
func MaxPages(n int) LeakOption { return func(c *leakConfig) { c.maxPages = n } }

// LeakReport counts what one scan exercised, so a test can check the scan
// reached the screens it means to cover.
type LeakReport struct {
	Pages, LiveViews, Searches, Exports, Relations, Probes int
}

var (
	hrefRE    = regexp.MustCompile(`href="([^"]*)"`)
	frameRef  = regexp.MustCompile(`"(/[^"\\]*)"`)
	tabRE     = regexp.MustCompile(`data-key="([^"]*)"[^>]*x-on:click="tab"`)
	indexRE   = regexp.MustCompile(`data-ev="index"`)
	liveRootR = regexp.MustCompile(`data-f-sid="[^"]+"`)
)

// LeakScan proves that what users must not see never reaches them. It
// signs in as each user and crawls every page of the panel under prefix
// reachable from its home: it follows links (record pages and CSV exports
// included), joins every Live view over the SSE+POST transport, lists 100
// rows per index page and follows those rows too, opens every relation
// tab, searches every index and the Cmd+K palette, and sends the probe
// paths. It fails t when any sentinel appears in a page, a Live frame, a
// CSV, a JSON answer, or a toast, in plain, HTML-escaped, or JSON-escaped
// form.
func LeakScan(t testing.TB, c *Client, prefix string, users []string, sentinels []string, opts ...LeakOption) LeakReport {
	t.Helper()
	cfg := leakConfig{maxPages: 400}
	for _, o := range opts {
		o(&cfg)
	}
	prefix = "/" + strings.Trim(prefix, "/")
	var forms []string
	terms := slicesClone(cfg.searches)
	for _, s := range sentinels {
		if s == "" {
			t.Fatal("admintest: LeakScan: empty sentinel")
		}
		forms = append(forms, s, html.EscapeString(s))
		if b, err := json.Marshal(s); err == nil {
			forms = append(forms, strings.Trim(string(b), `"`))
		}
		if r := []rune(s); len(r) >= 4 {
			terms = append(terms, string(r[:len(r)/2]))
		}
	}
	var rep LeakReport
	for _, user := range users {
		s := &leakScan{t: t, c: c.As(user), user: user, prefix: prefix, forms: forms, terms: terms, cfg: cfg, rep: &rep, seen: map[string]bool{}, driven: map[string]bool{}}
		s.run()
	}
	return rep
}

type leakScan struct {
	t      testing.TB
	c      *Client
	user   string
	prefix string
	forms  []string
	terms  []string
	cfg    leakConfig
	rep    *LeakReport
	seen   map[string]bool
	driven map[string]bool
	queue  []string
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

func (s *leakScan) check(where, body string) {
	s.t.Helper()
	for _, f := range s.forms {
		if f != "" && strings.Contains(body, f) {
			s.t.Errorf("admintest: LeakScan: %s sees %q on %s", s.user, f, where)
		}
	}
}

func (s *leakScan) inPanel(p string) bool {
	return p == s.prefix || strings.HasPrefix(p, s.prefix+"/") || strings.HasPrefix(p, s.prefix+"?")
}

func (s *leakScan) enqueue(raw string) {
	p := html.UnescapeString(raw)
	if i := strings.IndexByte(p, '#'); i >= 0 {
		p = p[:i]
	}
	if !s.inPanel(p) || strings.Contains(p, "/_assets/") || strings.Contains(p, "/_upload/") || s.seen[p] {
		return
	}
	s.seen[p] = true
	s.queue = append(s.queue, p)
}

func (s *leakScan) links(body string, re *regexp.Regexp) {
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		s.enqueue(m[1])
	}
}

func (s *leakScan) run() {
	s.t.Helper()
	s.enqueue(s.prefix)
	for i := 0; i < len(s.queue) && i < s.cfg.maxPages; i++ {
		p := s.queue[i]
		res := s.c.Get(p)
		s.rep.Pages++
		if strings.HasSuffix(strings.SplitN(p, "?", 2)[0], ".csv") {
			s.rep.Exports++
		}
		s.check(p, res.Body)
		if res.Status != http.StatusOK {
			continue
		}
		s.links(res.Body, hrefRE)
		if liveRootR.MatchString(res.Body) {
			s.live(p, res.Body)
		}
	}
	s.palette()
	for _, p := range s.cfg.probes {
		res := s.c.Get(p)
		s.rep.Probes++
		if strings.HasSuffix(strings.SplitN(p, "?", 2)[0], ".csv") {
			s.rep.Exports++
		}
		s.check("probe "+p, res.Body)
		if res.Status == http.StatusOK && liveRootR.MatchString(res.Body) {
			s.live(p, res.Body)
		}
	}
}

// live joins the Live view at p and drives what it offers: index search
// and paging, and relation tabs. Each path is driven once; the same view
// under another query string is only joined and checked.
func (s *leakScan) live(p, body string) {
	s.t.Helper()
	l := s.c.Live(p)
	s.rep.LiveViews++
	frames := func(from int) {
		for _, f := range l.Frames[from:] {
			s.check("live "+p, f)
			s.links(f, frameRef)
		}
	}
	frames(0)
	base := strings.SplitN(p, "?", 2)[0]
	if s.driven[base] {
		return
	}
	s.driven[base] = true
	if indexRE.MatchString(body) {
		n := len(l.Frames)
		l.Push("index.per", map[string]any{"per": 100})
		frames(n)
		for _, term := range s.terms {
			n := len(l.Frames)
			l.Push("index.search", map[string]any{"q": term})
			s.rep.Searches++
			frames(n)
		}
	}
	for _, m := range tabRE.FindAllStringSubmatch(body, -1) {
		n := len(l.Frames)
		l.Push("rel.tab", map[string]any{"key": html.UnescapeString(m[1])})
		s.rep.Relations++
		frames(n)
	}
}

// palette searches the Cmd+K palette for every term.
func (s *leakScan) palette() {
	s.t.Helper()
	res := s.c.Get(s.prefix + "/_search")
	s.check("palette", res.Body)
	if res.Status != http.StatusOK {
		return
	}
	l := s.c.Live(s.prefix + "/_search")
	s.rep.LiveViews++
	for _, term := range append([]string{""}, s.terms...) {
		n := len(l.Frames)
		l.Push("palette.search", map[string]any{"q": term})
		s.rep.Searches++
		for _, f := range l.Frames[n:] {
			s.check("palette search "+term, f)
		}
	}
}
