package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/cli"
)

// dashboardProxy forwards to the dev dashboard of one build at addr.
func dashboardProxy(addr string) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: addr}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.SetXForwarded()
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			dashboardUnavailable(w, r, http.StatusBadGateway, "The app did not answer on its dashboard port ("+err.Error()+"). Apps serve the dashboard from Fletch v1.2 on, when they run with fletch.App's serve command, Main, or ListenAndServe.")
		},
	}
}

// dashboardHandler serves the stable dashboard port of fletch dev: it
// forwards to the dashboard of the build that is current, so the URL stays
// the same across rebuilds.
func (s *devServer) dashboardHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackName(r.Host) {
			http.Error(w, "the dev dashboard answers on localhost only", http.StatusForbidden)
			return
		}
		s.mu.Lock()
		p := s.cur
		s.mu.Unlock()
		if p == nil || p.dash == nil {
			if r.URL.Path == "/favicon.ico" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			dashboardUnavailable(w, r, http.StatusServiceUnavailable, "The app is not running yet. The dashboard appears once a build starts; this page retries on its own.")
			return
		}
		p.dash.ServeHTTP(w, r)
	})
}

func dashboardUnavailable(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="2"><title>Fletch dev dashboard</title><link rel="icon" href="data:,">
<style>body{margin:0;font:15px/1.5 system-ui,sans-serif;background:#1b1d23;color:#e6e6e6}main{max-width:640px;margin:0 auto;padding:48px 24px}h1{font-size:18px;color:#ffd180}</style>
<main><h1>fletch dev dashboard</h1><p>%s</p></main>`, htmlEscape(msg))
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// loopbackName reports whether a Host header names this machine, which
// defeats DNS rebinding.
func loopbackName(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// devDashboardAddr is the address fletch dev's dashboard listens on: the
// explicit one, or 127.0.0.1 on the proxy's port plus 1000. Only loopback
// hosts are allowed.
func devDashboardAddr(explicit string, proxy net.Addr) (string, error) {
	if explicit == "" {
		port := 0
		if ta, ok := proxy.(*net.TCPAddr); ok && ta.Port > 0 && ta.Port+1000 <= 65535 {
			port = ta.Port + 1000
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
	}
	host, port, err := net.SplitHostPort(explicit)
	if err != nil {
		return "", fmt.Errorf("--dashboard-addr %q: %w", explicit, err)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if !loopbackName(host) {
		return "", fmt.Errorf("--dashboard-addr %q: the dev dashboard listens on loopback only (127.0.0.1, ::1, or localhost)", explicit)
	}
	return net.JoinHostPort(host, port), nil
}

// appSummary is what the banner of fletch dev reports about the running
// build, read from its dashboard.
type appSummary struct {
	App        string `json:"app"`
	Routes     int    `json:"routes"`
	LivePages  int    `json:"live_pages"`
	Database   string `json:"database"`
	Subsystems map[string]struct {
		Provider string            `json:"provider"`
		Settings map[string]string `json:"settings"`
	} `json:"subsystems"`
	jobs struct {
		Listed    bool       `json:"listed"`
		Handlers  []string   `json:"handlers"`
		Schedules []struct{} `json:"schedules"`
	}
	inbox bool
}

// readAppSummary asks the current build's dashboard for its overview,
// jobs, and mail, waiting up to wait for the dashboard to come up.
func (s *devServer) readAppSummary(ctx context.Context, wait time.Duration) (*appSummary, bool) {
	s.mu.Lock()
	p := s.cur
	s.mu.Unlock()
	if p == nil || p.dash == nil {
		return nil, false
	}
	var sum appSummary
	var mail struct {
		Inbox bool `json:"inbox"`
	}
	deadline := time.Now().Add(wait)
	for {
		if fetchJSON(ctx, p.dash, "/api/overview", &sum) == nil &&
			fetchJSON(ctx, p.dash, "/api/jobs", &sum.jobs) == nil &&
			fetchJSON(ctx, p.dash, "/api/mail", &mail) == nil {
			sum.inbox = mail.Inbox
			return &sum, true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func fetchJSON(ctx context.Context, h http.Handler, path string, v any) error {
	rec := &memResponse{header: http.Header{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+path, nil)
	if err != nil {
		return err
	}
	h.ServeHTTP(rec, req)
	if rec.status != http.StatusOK {
		return fmt.Errorf("%s: %d", path, rec.status)
	}
	return json.Unmarshal([]byte(rec.body.String()), v)
}

// memResponse is a ResponseWriter that keeps the response in memory.
type memResponse struct {
	header http.Header
	status int
	body   strings.Builder
}

func (m *memResponse) Header() http.Header { return m.header }
func (m *memResponse) WriteHeader(code int) {
	if m.status == 0 {
		m.status = code
	}
}
func (m *memResponse) Write(b []byte) (int, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	return m.body.Write(b)
}

// devURLs are the banner URLs of the proxy listening on addr: the local one
// and, when addr is every interface, the one other machines can open.
func devURLs(addr string, ifaceAddrs func() ([]net.Addr, error)) (appURL, networkURL string) {
	appURL, wildcard := cli.LocalURL(addr)
	if wildcard {
		networkURL = cli.NetworkURL(addr, ifaceAddrs)
	}
	return appURL, networkURL
}

// writeDevBanner prints the startup banner of fletch dev: the URLs to open
// and, when the app is up, a summary of its subsystems.
func writeDevBanner(w io.Writer, appURL, networkURL, dashURL string, ready time.Duration, sum *appSummary, buildOK bool) {
	st := cli.StyleFor(w)
	arrow := "-"
	if st.On {
		arrow = "➜"
	}
	name := "dev server"
	if sum != nil && sum.App != "" {
		name = sum.App
	}
	fmt.Fprintf(w, "\n  %s %s  %s  %s  %s\n\n",
		st.Bold(st.Magenta("fletch")), fletch.Version, st.Bold(name), st.Cyan("dev"),
		st.Dim("ready in "+strconv.FormatInt(ready.Milliseconds(), 10)+" ms"))
	line := func(label, u string) {
		fmt.Fprintf(w, "  %s %s %s\n", st.Green(arrow), st.Bold(fmt.Sprintf("%-11s", label)), st.Cyan(u))
	}
	line("App:", appURL)
	if networkURL != "" {
		line("Network:", networkURL)
	}
	if dashURL != "" {
		line("Dashboard:", dashURL)
	}
	fmt.Fprintln(w)
	switch {
	case !buildOK:
		fmt.Fprintf(w, "  %s\n\n", st.Red("The first build failed: fix the errors above; the browser shows them too."))
		return
	case sum == nil:
		return
	}
	sub := func(name string) string { return sum.Subsystems[name].Provider }
	jobs := []string{sub("quiver")}
	if sum.jobs.Listed {
		jobs = append(jobs, plural(len(sum.jobs.Handlers), "handler"), plural(len(sum.jobs.Schedules), "schedule"))
	}
	mail := sub("mailer")
	if sum.inbox {
		mail += " · dev inbox (nothing is delivered)"
	}
	rows := [][]string{
		{st.Dim("routes"), strconv.Itoa(sum.Routes)},
		{st.Dim("database"), sum.Database},
		{st.Dim("jobs"), strings.Join(jobs, " · ")},
		{st.Dim("mail"), mail},
		{st.Dim("live"), plural(sum.LivePages, "page") + " · " + sub("pubsub")},
		{st.Dim("assets"), sub("assets")},
	}
	cli.Table(w, st, "  ", nil, rows)
	fmt.Fprintln(w)
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
