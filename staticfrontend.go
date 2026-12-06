package fletch

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime/debug"
	"sort"
	"strings"
	"sync"

	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/router/cors"
)

// LivePrefix is where WithStaticFrontend serves every Live page's endpoint:
// the page at /counter joins at /_fletch/live/counter.
const LivePrefix = "/_fletch/live"

// ContractPath serves the backend's contract with its static frontends.
const ContractPath = "/_fletch/contract"

// StaticFrontend describes the static sites that front this backend.
type StaticFrontend struct {
	// Origins are the sites' origins: exact ("https://example.com") or a
	// leading-label wildcard ("https://*.example.pages.dev"), which matches
	// subdomains only. The scheme must match. $FLETCH_STATIC_ORIGINS adds
	// more, comma-separated.
	Origins []string
	// Credentials lets the sites' Live and backend requests carry the
	// user's cookies. Lax cookies reach the backend only from the same site.
	Credentials bool
	// Forms are path globs ("/contact", "/app/*") whose POSTs the sites
	// send cross-origin; they get the Live endpoints' CSRF rule.
	Forms []string
}

// WithStaticFrontend serves the app's Live pages to static sites on other
// origins. Every page mounted with MountLive also answers at
// LivePrefix+path behind the page's own middleware, Live endpoints and
// ContractPath answer CORS for Origins, and CSRF from fletch.CSRF accepts
// requests there by Origin instead of by token. Routes the sites call that
// sit behind auth.OriginProtection need its trust as well: pass
// StaticOrigin to auth.OriginProtectionFunc.
func WithStaticFrontend(sf StaticFrontend) Option {
	return func(a *App) {
		sf.Origins = append(append([]string{}, sf.Origins...), envOrigins(os.Getenv("FLETCH_STATIC_ORIGINS"))...)
		a.static = &staticFrontend{cfg: sf, origins: newOriginSet(sf.Origins)}
	}
}

func envOrigins(v string) []string {
	var out []string
	for o := range strings.SplitSeq(v, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

type staticFrontend struct {
	cfg     StaticFrontend
	origins originSet
	cors    func(http.Handler) http.Handler
}

type originSet struct {
	any    bool
	exact  map[string]bool
	suffix []struct{ scheme, host string }
}

func newOriginSet(origins []string) originSet {
	s := originSet{exact: map[string]bool{}}
	for _, o := range origins {
		o = strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/"))
		switch {
		case o == "*":
			s.any = true
		case strings.Contains(o, "://*."):
			scheme, host, _ := strings.Cut(o, "://")
			s.suffix = append(s.suffix, struct{ scheme, host string }{scheme, host[1:]})
		default:
			s.exact[o] = true
		}
	}
	return s
}

func (s originSet) allows(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" || u.Path != "" || u.User != nil {
		return false
	}
	if s.any {
		return true
	}
	o := strings.ToLower(u.Scheme + "://" + u.Host)
	if s.exact[o] {
		return true
	}
	host := strings.ToLower(u.Host)
	for _, sf := range s.suffix {
		if u.Scheme == sf.scheme && strings.HasSuffix(host, sf.host) && len(host) > len(sf.host) {
			return true
		}
	}
	return false
}

// StaticOrigin reports whether origin is one of the WithStaticFrontend
// origins of the app serving r. Its signature fits
// auth.OriginProtectionFunc.
func StaticOrigin(r *http.Request, origin string) bool {
	a := AppFrom(r.Context())
	return a != nil && a.static != nil && a.static.origins.allows(origin)
}

func isLiveEndpoint(p string) bool { return strings.HasPrefix(p, LivePrefix+"/") }

// csrfCovered reports whether p gets the Origin rule instead of the token.
func (sf *staticFrontend) csrfCovered(p string) bool {
	if isLiveEndpoint(p) {
		return true
	}
	for _, g := range sf.cfg.Forms {
		if prefix, ok := strings.CutSuffix(g, "/*"); ok {
			if p == prefix || strings.HasPrefix(p, prefix+"/") {
				return true
			}
		} else if ok, _ := path.Match(g, p); ok {
			return true
		}
	}
	return false
}

type csrfVerdict int

const (
	csrfToken csrfVerdict = iota
	csrfSkip
	csrfReject
)

// csrf is the http.CrossOriginProtection model: a browser always sends the
// real Origin on a cross-origin request, and a JSON POST needs a
// preflight, so an allowed Origin is proof enough. A POST with no Origin
// must at least say it is same-origin.
func (sf *staticFrontend) csrf(r *http.Request) csrfVerdict {
	if o := r.Header.Get("Origin"); o != "" {
		if sf.origins.allows(o) {
			return csrfSkip
		}
		return csrfToken
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return csrfToken
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return csrfReject
	}
	return csrfToken
}

// staticCSRF puts the Origin rule in front of the token check on the
// covered paths.
func staticCSRF(tokenCheck http.Handler, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := AppFrom(r.Context()); a != nil && a.static != nil && a.static.csrfCovered(r.URL.Path) {
			switch a.static.csrf(r) {
			case csrfSkip:
				next.ServeHTTP(w, r)
				return
			case csrfReject:
				http.Error(w, "cross-origin request without an Origin header", http.StatusForbidden)
				return
			}
		}
		tokenCheck.ServeHTTP(w, r)
	})
}

// mountStaticFrontend registers a Live endpoint for every Live page and
// the contract.
func (a *App) mountStaticFrontend() {
	if a.static == nil {
		return
	}
	a.static.cors = cors.New(cors.Config{
		AllowedOrigins:   a.static.cfg.Origins,
		AllowedMethods:   []string{http.MethodGet, http.MethodPost},
		AllowedHeaders:   []string{"Content-Type", "X-CSRF-Token", "Last-Event-ID"},
		AllowCredentials: a.static.cfg.Credentials,
	})
	for _, r := range a.router.RouteTable() {
		if r.Kind != "live" || r.Host != "" {
			continue
		}
		var opts []router.RouteOption
		if r.Name != "" {
			opts = append(opts, router.WithName(r.Name+".live"))
		}
		opts = append(opts, router.WithKind("live-endpoint"))
		a.router.Alias(r.Method, r.Path, LivePrefix+r.Path, opts...)
	}
	a.router.Handle(http.MethodGet, ContractPath, http.HandlerFunc(a.serveContract), router.WithName("fletch.contract"))
}

func (a *App) staticCORSPath(p string) bool {
	return a.static != nil && (isLiveEndpoint(p) || p == ContractPath)
}

// Contract is what ContractPath serves: what a static site needs to know
// the backend can serve the shells it exported.
type Contract struct {
	Proto       int            `json:"proto"`
	Build       string         `json:"build"`
	Fletch      string         `json:"fletch"`
	Live        []ContractLive `json:"live"`
	Transports  []string       `json:"transports"`
	Credentials bool           `json:"credentials"`
}

// ContractLive is one Live page in the Contract. FP is its root template
// fingerprint, which a shell exported from the same build carries.
type ContractLive struct {
	Name string `json:"name"`
	Path string `json:"path"`
	FP   string `json:"fp,omitempty"`
}

// Contract returns the app's contract with its static frontends.
func (a *App) Contract() Contract {
	c := Contract{Proto: live.Protocol, Build: BuildID(), Fletch: Version, Live: []ContractLive{}, Credentials: a.static != nil && a.static.cfg.Credentials}
	transports := map[string]bool{}
	for _, r := range a.router.RouteTable() {
		if r.Kind != "live" || r.Method != http.MethodGet || r.Host != "" {
			continue
		}
		cl := ContractLive{Name: r.Name, Path: r.Path}
		if h, ok := a.router.RouteHandler(r.Method, r.Path); ok {
			if e, ok := h.(*liveEntry); ok {
				cl.FP, _ = e.Fingerprint()
				for _, t := range e.Transports() {
					transports[t] = true
				}
			}
		}
		c.Live = append(c.Live, cl)
	}
	for t := range transports {
		c.Transports = append(c.Transports, t)
	}
	sort.Strings(c.Transports)
	if c.Transports == nil {
		c.Transports = []string{}
	}
	return c
}

func (a *App) serveContract(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.Contract())
}

var buildID = sync.OnceValue(func() string {
	if id := os.Getenv("FLETCH_BUILD_ID"); id != "" {
		return id
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "unknown"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
})

// BuildID identifies this build: $FLETCH_BUILD_ID, else the VCS revision
// the binary was built from (with -dirty for uncommitted changes), else
// "unknown".
func BuildID() string { return buildID() }

// liveRequest bridges an export request to a Live shell, and trusts the
// Origin of a static frontend on a Live endpoint.
func liveRequest(r *http.Request) *http.Request {
	ctx := r.Context()
	if info, ok := router.ExportFrom(ctx); ok && !info.Probe && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		base := info.LiveBase
		if base == "" {
			base = LivePrefix
		}
		page := r.URL.Path
		if isLiveEndpoint(page) {
			page = strings.TrimPrefix(page, LivePrefix)
		}
		return r.WithContext(live.WithShell(ctx, live.Shell{Endpoint: base + page, Credentials: info.Credentials, Empty: info.ShellEmpty, Build: BuildID()}))
	}
	if !isLiveEndpoint(r.URL.Path) {
		return r
	}
	if a := AppFrom(ctx); a != nil && a.static != nil {
		if o := r.Header.Get("Origin"); o != "" && a.static.origins.allows(o) {
			return r.WithContext(live.TrustOrigin(ctx))
		}
	}
	return r
}
