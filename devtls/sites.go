package devtls

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// DashboardPrefix names a site's dev dashboard: dashboard.<site host>.
const DashboardPrefix = "dashboard."

// Site is one linked app.
type Site struct {
	Name string `json:"name"`
	// Host is Name under the registry's TLD, such as shop.test.
	Host string `json:"host"`
	Dir  string `json:"dir,omitempty"`
	// AppAddr and DashAddr are the loopback host:port of the app and its
	// dev dashboard.
	AppAddr  string `json:"app_addr"`
	DashAddr string `json:"dash_addr,omitempty"`
	TLS      bool   `json:"tls"`
}

// Target is what a host routes to.
type Target string

// The targets a linked host can route to.
const (
	TargetApp       Target = "app"
	TargetDashboard Target = "dashboard"
)

// Registry is the JSON file of linked sites, <dir>/sites.json.
type Registry struct {
	Path string
	// TLD of the sites' hosts; empty means "test".
	TLD string

	mu sync.Mutex
}

// NewRegistry returns the registry in dir. It does no I/O.
func NewRegistry(dir, tld string) *Registry {
	return &Registry{Path: filepath.Join(dir, "sites.json"), TLD: tld}
}

func (r *Registry) tld() string {
	if r.TLD == "" {
		return "test"
	}
	return strings.ToLower(strings.Trim(r.TLD, "."))
}

type sitesFile struct {
	Sites []Site `json:"sites"`
}

func (r *Registry) load() ([]Site, error) {
	b, err := os.ReadFile(r.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f sitesFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("devtls: read %s: %w", r.Path, err)
	}
	return f.Sites, nil
}

func (r *Registry) save(sites []Site) error {
	slices.SortFunc(sites, func(a, b Site) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.MarshalIndent(sitesFile{Sites: sites}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(r.Path, append(b, '\n'), 0o644)
}

// List returns the linked sites sorted by name.
func (r *Registry) List() ([]Site, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.load()
}

// Link adds s, or replaces the site with its name. Name must be one DNS
// label and the addresses loopback; Host is set from Name and the TLD.
func (r *Registry) Link(s Site) (Site, error) {
	s.Name = strings.ToLower(s.Name)
	if strings.Contains(s.Name, ".") || !validHostPattern(s.Name) || strings.HasPrefix(s.Name, "*") || s.Name == "dashboard" {
		return Site{}, fmt.Errorf("devtls: site name %q must be one DNS label (letters, digits, '-') other than dashboard", s.Name)
	}
	if !loopbackAddr(s.AppAddr) || s.DashAddr != "" && !loopbackAddr(s.DashAddr) {
		return Site{}, fmt.Errorf("devtls: app %q and dashboard %q must be loopback host:port addresses; the proxy forwards only to this machine", s.AppAddr, s.DashAddr)
	}
	s.Host = s.Name + "." + r.tld()
	r.mu.Lock()
	defer r.mu.Unlock()
	sites, err := r.load()
	if err != nil {
		return Site{}, err
	}
	sites = slices.DeleteFunc(sites, func(x Site) bool { return x.Name == s.Name })
	return s, r.save(append(sites, s))
}

// Unlink removes the named site and reports whether it was linked.
func (r *Registry) Unlink(name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sites, err := r.load()
	if err != nil {
		return false, err
	}
	n := len(sites)
	sites = slices.DeleteFunc(sites, func(x Site) bool { return x.Name == strings.ToLower(name) })
	if len(sites) == n {
		return false, nil
	}
	return true, r.save(sites)
}

// Lookup finds the site a request host names: <name>.<tld> routes to the
// app and dashboard.<name>.<tld> to its dashboard. A host under a site, such
// as tenant.<name>.<tld>, routes to the site's app. A port is ignored.
func (r *Registry) Lookup(host string) (Site, Target, bool) {
	sites, err := r.List()
	if err != nil {
		return Site{}, "", false
	}
	return lookup(sites, host)
}

func lookup(sites []Site, host string) (Site, Target, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	target := TargetApp
	if rest, ok := strings.CutPrefix(host, DashboardPrefix); ok {
		host, target = rest, TargetDashboard
	}
	for _, s := range sites {
		if s.Host == host {
			if target == TargetDashboard && s.DashAddr == "" {
				return Site{}, "", false
			}
			return s, target, true
		}
	}
	// A subdomain falls back, one leading label at a time, to the nearest
	// linked site; the proxy keeps the request's own Host. The dashboard
	// prefix is only a prefix of the whole host, so a subdomain of the
	// dashboard host is not a dashboard request.
	if target == TargetApp {
		for rest := host; ; {
			_, parent, ok := strings.Cut(rest, ".")
			if !ok || !strings.Contains(parent, ".") {
				break
			}
			rest = parent
			for _, s := range sites {
				if s.Host == rest {
					return s, TargetApp, true
				}
			}
		}
	}
	return Site{}, "", false
}

func loopbackAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
