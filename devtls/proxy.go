package devtls

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SiteLookup finds the site a request host names; *Registry implements it.
type SiteLookup interface {
	Lookup(host string) (Site, Target, bool)
	List() ([]Site, error)
}

// ProxyServer is the local HTTPS front of linked sites: https://<name>.<tld>
// goes to the site's app and https://dashboard.<name>.<tld> to its dev
// dashboard, over TLS from Store. Plain HTTP is redirected to HTTPS, and a
// loopback DNS responder answers for the TLD.
type ProxyServer struct {
	Store *Store
	Sites SiteLookup
	// TLD of the sites; empty means "test".
	TLD string
	// HTTPAddr, HTTPSAddr, and DNSAddr are where to listen, such as 127.0.0.1:80,
	// 127.0.0.1:443, and 127.0.0.1:53535; port 0 picks a free port. An empty
	// HTTPAddr or DNSAddr turns that listener off.
	HTTPAddr  string
	HTTPSAddr string
	DNSAddr   string
	// ErrorLog receives proxy errors; nil means the log package.
	ErrorLog *log.Logger

	mu      sync.Mutex
	servers []*http.Server
	dns     *DNSServer
	addrs   ProxyAddrs
	done    chan struct{}
}

// ProxyAddrs are the addresses a started proxy listens on.
type ProxyAddrs struct {
	HTTP  net.Addr
	HTTPS net.Addr
	DNS   net.Addr
}

// Start listens and serves in the background until ctx is done or Close.
func (p *ProxyServer) Start(ctx context.Context) (ProxyAddrs, error) {
	if p.Store == nil || p.Sites == nil {
		return ProxyAddrs{}, errors.New("devtls: a proxy needs a Store and Sites")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var lns []net.Listener
	fail := func(err error) (ProxyAddrs, error) {
		for _, ln := range lns {
			ln.Close()
		}
		if p.dns != nil {
			p.dns.Close()
		}
		return ProxyAddrs{}, err
	}
	tlsLn, err := net.Listen("tcp", p.HTTPSAddr)
	if err != nil {
		return fail(fmt.Errorf("devtls: listen for HTTPS on %s: %w", p.HTTPSAddr, err))
	}
	lns = append(lns, tlsLn)
	p.addrs.HTTPS = tlsLn.Addr()
	httpsSrv := &http.Server{Handler: p.Handler(), TLSConfig: p.tlsConfig(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: p.ErrorLog}
	p.servers = append(p.servers, httpsSrv)
	serve := []func(){func() { _ = httpsSrv.Serve(tls.NewListener(tlsLn, httpsSrv.TLSConfig)) }}
	if p.HTTPAddr != "" {
		ln, err := net.Listen("tcp", p.HTTPAddr)
		if err != nil {
			return fail(fmt.Errorf("devtls: listen for HTTP on %s: %w", p.HTTPAddr, err))
		}
		lns = append(lns, ln)
		p.addrs.HTTP = ln.Addr()
		srv := &http.Server{Handler: p.RedirectHandler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: p.ErrorLog}
		p.servers = append(p.servers, srv)
		serve = append(serve, func() { _ = srv.Serve(ln) })
	}
	if p.DNSAddr != "" {
		p.dns = &DNSServer{Addr: p.DNSAddr, TLD: p.tld()}
		a, err := p.dns.Start()
		if err != nil {
			return fail(fmt.Errorf("devtls: listen for DNS on %s: %w", p.DNSAddr, err))
		}
		p.addrs.DNS = a
	}
	done := make(chan struct{})
	p.done = done
	for _, fn := range serve {
		go fn()
	}
	go func() {
		select {
		case <-ctx.Done():
			p.Close()
		case <-done:
		}
	}()
	return p.addrs, nil
}

// Close stops every listener and open connection.
func (p *ProxyServer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for _, s := range p.servers {
		errs = append(errs, s.Close())
	}
	p.servers = nil
	if p.dns != nil {
		errs = append(errs, p.dns.Close())
		p.dns = nil
	}
	if p.done != nil {
		close(p.done)
		p.done = nil
	}
	return errors.Join(errs...)
}

func (p *ProxyServer) tld() string {
	if p.TLD == "" {
		return "test"
	}
	return strings.ToLower(strings.Trim(p.TLD, "."))
}

// tlsConfig mints a leaf for each name under the TLD, so an unlinked name
// still gets the page that lists the linked sites, and for localhost.
func (p *ProxyServer) tlsConfig() *tls.Config {
	tld := "." + p.tld()
	return p.Store.tlsConfig(func(name string) bool {
		return strings.HasSuffix(name, tld) && validHostPattern(name) && !strings.HasPrefix(name, "*")
	}, []string{"localhost", "127.0.0.1", "::1"})
}

// httpsPort is the port in redirect URLs: none for 443.
func (p *ProxyServer) httpsPort() string {
	p.mu.Lock()
	a := p.addrs.HTTPS
	p.mu.Unlock()
	if a == nil {
		_, port, _ := net.SplitHostPort(p.HTTPSAddr)
		return port
	}
	_, port, _ := net.SplitHostPort(a.String())
	return port
}

// RedirectHandler sends every plain HTTP request to the same host and path
// over HTTPS with 308, which keeps the method and body.
func (p *ProxyServer) RedirectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if port := p.httpsPort(); port != "" && port != "443" {
			host = net.JoinHostPort(host, port)
		}
		u := url.URL{Scheme: "https", Host: host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
		http.Redirect(w, r, u.String(), http.StatusPermanentRedirect)
	})
}

// Handler routes HTTPS requests to linked sites. The app sees the public
// Host; the dashboard sees its own loopback Host, which its DNS-rebinding
// check needs, with the public one in X-Forwarded-Host. WebSocket upgrades
// pass through and responses stream unbuffered for server-sent events.
func (p *ProxyServer) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site, target, ok := p.Sites.Lookup(r.Host)
		if !ok {
			p.notLinked(w, r)
			return
		}
		addr := site.AppAddr
		if target == TargetDashboard {
			if ap, err := netip.ParseAddrPort(r.RemoteAddr); err != nil || !ap.Addr().Unmap().IsLoopback() {
				http.Error(w, "the dev dashboard answers on loopback only", http.StatusForbidden)
				return
			}
			addr = site.DashAddr
		}
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(&url.URL{Scheme: "http", Host: addr})
				pr.SetXForwarded()
				if target == TargetApp {
					pr.Out.Host = pr.In.Host
				}
			},
			FlushInterval: -1,
			ErrorLog:      p.ErrorLog,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprintf(w, "<!doctype html><title>%[1]s is not running</title><h1>%[1]s is not running</h1><p>Nothing answers on %[2]s. Start it with <code>fletch dev</code> in %[3]s.</p>",
					html.EscapeString(site.Host), html.EscapeString(addr), html.EscapeString(site.Dir))
			},
		}
		rp.ServeHTTP(w, r)
	})
}

func (p *ProxyServer) notLinked(w http.ResponseWriter, r *http.Request) {
	sites, _ := p.Sites.List()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprintf(w, "<!doctype html><title>No site</title><h1>No site is linked at %s</h1>", html.EscapeString(r.Host))
	if len(sites) == 0 {
		fmt.Fprint(w, "<p>Link one with <code>fletch link</code> in an app's directory.</p>")
		return
	}
	fmt.Fprint(w, "<p>Linked sites:</p><ul>")
	port := p.httpsPort()
	for _, s := range sites {
		host := s.Host
		if port != "" && port != "443" {
			host += ":" + port
		}
		fmt.Fprintf(w, `<li><a href="https://%s/">%s</a></li>`, html.EscapeString(host), html.EscapeString(s.Host))
	}
	fmt.Fprint(w, "</ul>")
}

// URL is the public URL of host on this proxy.
func (p *ProxyServer) URL(host string) string {
	if port := p.httpsPort(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host
}
