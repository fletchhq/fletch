package fletch

import (
	"bufio"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
)

// DevDashboard configures the development dashboard: a local web UI with
// the app's routes, recent requests, jobs, sent mail, and commands. It runs
// only in dev mode (serve --dev, fletch dev, or FLETCH_DEV=1), on its own
// loopback port, never in production.
type DevDashboard struct {
	// Addr is the loopback address to listen on. When it is busy the next
	// free port is used. Default: 127.0.0.1 on the app's port plus 1000.
	// The serve command's --dashboard-addr and FLETCH_DASHBOARD_ADDR
	// override it.
	Addr string
	// Disabled turns the dashboard off, like --no-dashboard.
	Disabled bool
	// Panels are shown after the built-in ones.
	Panels []DevPanel
}

// DevPanel is one panel of the dev dashboard. Its data is served as JSON at
// /api/<ID> and refreshed live; a list of objects is shown as a table, any
// other value as JSON.
type DevPanel struct {
	// ID is the panel's URL name: lower-case letters, digits, and '-'.
	ID    string
	Title string
	Data  func(r *http.Request) (any, error)
}

// WithDevDashboard configures the development dashboard.
func WithDevDashboard(d DevDashboard) Option { return func(a *App) { a.dash = d } }

// processStart is when the process started, for "ready in" and uptime.
var processStart = time.Now()

var panelIDRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// serveConfig is how one serve call runs: whether it is a dev server, its
// dashboard, and where the banner and request log go (nil: nowhere).
type serveConfig struct {
	dev      bool
	dashAddr string
	noDash   bool
	out      io.Writer
}

// devServeConfig is the serve configuration from the environment that
// fletch dev and a developer set: FLETCH_DEV=1 for dev mode,
// FLETCH_DASHBOARD_ADDR, and FLETCH_NO_DASHBOARD=1.
func devServeConfig(getenv func(string) string) serveConfig {
	return serveConfig{
		dev:      getenv("FLETCH_DEV") == "1",
		dashAddr: getenv("FLETCH_DASHBOARD_ADDR"),
		noDash:   getenv("FLETCH_NO_DASHBOARD") == "1",
	}
}

// supervisedURL is the public URL of the fletch dev proxy in front of this
// process, or "". Under it the proxy prints the banner, so the app does not.
func supervisedURL() string { return os.Getenv("FLETCH_DEV_PROXY") }

// dashboardAddr picks the address to try first: the explicit one, with
// 127.0.0.1 for an empty host, or 127.0.0.1 on appPort+1000.
func dashboardAddr(explicit string, appAddr net.Addr) (string, error) {
	if explicit != "" {
		host, port, err := net.SplitHostPort(explicit)
		if err != nil {
			return "", fmt.Errorf("dashboard address %q: %w", explicit, err)
		}
		if host == "" {
			host = "127.0.0.1"
		}
		if !loopbackHost(host) {
			return "", fmt.Errorf("dashboard address %q: the dev dashboard listens on loopback only (127.0.0.1, ::1, or localhost)", explicit)
		}
		return net.JoinHostPort(host, port), nil
	}
	port := 0
	if ta, ok := appAddr.(*net.TCPAddr); ok && ta.Port > 0 && ta.Port+1000 <= 65535 {
		port = ta.Port + 1000
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

// devRequest is one request in the dashboard's ring.
type devRequest struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS float64   `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	RequestID  string    `json:"request_id,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// requestRingSize is how many requests the dashboard keeps.
const requestRingSize = 200

// requestRing keeps the latest requests and tells subscribers of each new
// one.
type requestRing struct {
	mu   sync.Mutex
	seq  int64
	buf  []devRequest
	subs map[chan devRequest]struct{}
}

func (r *requestRing) add(e devRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	e.ID = r.seq
	if len(r.buf) == requestRingSize {
		copy(r.buf, r.buf[1:])
		r.buf = r.buf[:requestRingSize-1]
	}
	r.buf = append(r.buf, e)
	for ch := range r.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// list returns the requests newest first.
func (r *requestRing) list() []devRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]devRequest, len(r.buf))
	for i, e := range r.buf {
		out[len(out)-1-i] = e
	}
	return out
}

func (r *requestRing) subscribe() chan devRequest {
	ch := make(chan devRequest, 64)
	r.mu.Lock()
	if r.subs == nil {
		r.subs = map[chan devRequest]struct{}{}
	}
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch
}

func (r *requestRing) unsubscribe(ch chan devRequest) {
	r.mu.Lock()
	delete(r.subs, ch)
	r.mu.Unlock()
}

// devRequestLog records every request in ring and, when log is not nil,
// writes one line per request: time, method, path, status (colored on a
// color terminal), and duration.
func devRequestLog(next http.Handler, ring *requestRing, log io.Writer) http.Handler {
	st := cli.StyleFor(log)
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &recordWriter{ResponseWriter: w}
		path := r.URL.Path
		defer func() {
			status := rw.status
			if status == 0 {
				status = http.StatusOK
			}
			e := devRequest{
				Time: start, Method: r.Method, Path: path, Status: status,
				DurationMS: float64(time.Since(start).Microseconds()) / 1000, Bytes: rw.bytes,
				RequestID: w.Header().Get(RequestIDHeader),
			}
			if status >= 500 {
				e.Error = http.StatusText(status)
			}
			ring.add(e)
			if log != nil {
				mu.Lock()
				fmt.Fprintf(log, "%s %s %s %s %s\n", st.Dim(start.Format("15:04:05")), st.Bold(fmt.Sprintf("%-6s", r.Method)), path, st.Status(status), st.Dim(formatMS(e.DurationMS)))
				mu.Unlock()
			}
		}()
		next.ServeHTTP(rw, r)
	})
}

func formatMS(ms float64) string {
	if ms < 1 {
		return strconv.FormatFloat(ms*1000, 'f', 0, 64) + "µs"
	}
	if ms < 10 {
		return strconv.FormatFloat(ms, 'f', 1, 64) + "ms"
	}
	return strconv.FormatFloat(ms, 'f', 0, 64) + "ms"
}

// recordWriter records the status and size of a response, and keeps the
// optional interfaces a WebSocket upgrade and streaming need.
type recordWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *recordWriter) WriteHeader(code int) {
	if w.status == 0 || w.status < 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *recordWriter) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

func (w *recordWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *recordWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

//go:embed devdash
var devDashFiles embed.FS

// dashboard is the dev dashboard of one serve call.
type dashboard struct {
	app     *App
	ring    *requestRing
	appURL  string
	dashURL string
	panels  []DevPanel
}

func (a *App) newDashboard(ring *requestRing, appURL string) *dashboard {
	d := &dashboard{app: a, ring: ring, appURL: appURL}
	d.panels = []DevPanel{
		{ID: "overview", Title: "Overview", Data: d.overview},
		{ID: "routes", Title: "Routes", Data: d.routes},
		{ID: "requests", Title: "Requests", Data: func(*http.Request) (any, error) { return ring.list(), nil }},
		{ID: "jobs", Title: "Jobs", Data: d.jobs},
		{ID: "mail", Title: "Mail", Data: d.mail},
		{ID: "commands", Title: "Commands", Data: d.commands},
	}
	for _, p := range a.dash.Panels {
		if !panelIDRE.MatchString(p.ID) || p.ID == "panels" || p.ID == "events" || p.Data == nil {
			slog.Warn("fletch: dev dashboard panel skipped: it needs an ID of lower-case letters, digits, and '-' other than panels and events, and a Data func", "id", p.ID)
			continue
		}
		if d.panel(p.ID) != nil {
			slog.Warn("fletch: dev dashboard panel skipped: its ID is taken", "id", p.ID)
			continue
		}
		d.panels = append(d.panels, p)
	}
	return d
}

func (d *dashboard) panel(id string) *DevPanel {
	for i := range d.panels {
		if d.panels[i].ID == id {
			return &d.panels[i]
		}
	}
	return nil
}

// dashIcon is served at /favicon.ico; index.html links the same mark as a
// data: URL.
const dashIcon = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16" rx="3" fill="#a21caf"/><path d="M4 12 12 4M7 4h5v5" stroke="#fff" stroke-width="2" fill="none"/></svg>`

const dashCSP = "default-src 'self'; img-src 'self' data: http: https:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", dashCSP)
	h.Set("Referrer-Policy", "no-referrer")
	// The Host check defeats DNS rebinding: a page on another site cannot
	// reach the dashboard through a name that resolves to 127.0.0.1.
	if !loopbackHost(r.Host) {
		http.Error(w, "the dev dashboard answers on localhost only", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch p := r.URL.Path; {
	case p == "/" || p == "/index.html":
		d.static(w, "devdash/index.html", "text/html; charset=utf-8")
	case p == "/static/app.js":
		d.static(w, "devdash/app.js", "text/javascript; charset=utf-8")
	case p == "/static/app.css":
		d.static(w, "devdash/app.css", "text/css; charset=utf-8")
	case p == "/favicon.ico":
		w.Header().Set("Content-Type", "image/svg+xml")
		io.WriteString(w, dashIcon)
	case p == "/api/panels":
		out := make([]map[string]string, len(d.panels))
		for i, p := range d.panels {
			out[i] = map[string]string{"id": p.ID, "title": p.Title}
		}
		writeDashJSON(w, http.StatusOK, out)
	case p == "/api/events":
		d.events(w, r)
	case strings.HasPrefix(p, "/api/"):
		panel := d.panel(strings.TrimPrefix(p, "/api/"))
		if panel == nil {
			writeDashJSON(w, http.StatusNotFound, map[string]string{"error": "no panel " + strings.TrimPrefix(p, "/api/")})
			return
		}
		v, err := panel.Data(r)
		if err != nil {
			writeDashJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, v)
	default:
		http.NotFound(w, r)
	}
}

func (d *dashboard) static(w http.ResponseWriter, name, ctype string) {
	b, err := devDashFiles.ReadFile(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Write(b)
}

func writeDashJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// dashPing is how often the event stream sends a keep-alive and checks the
// outbox for new mail.
var dashPing = 2 * time.Second

// events streams a "request" event per request, a "mail" event when the dev
// outbox changes, and a comment every dashPing to keep proxies from closing
// the stream.
func (d *dashboard) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ch := d.ring.subscribe()
	defer d.ring.unsubscribe(ch)
	fmt.Fprint(w, "event: hello\ndata: {}\n\n")
	if rc.Flush() != nil {
		return
	}
	outbox, _ := d.app.mailer.(*mail.OutboxMailer)
	sent := 0
	if outbox != nil {
		sent = len(outbox.Messages())
	}
	tick := time.NewTicker(dashPing)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: request\ndata: %s\n\n", b)
		case <-tick.C:
			if outbox != nil {
				if n := len(outbox.Messages()); n != sent {
					sent = n
					fmt.Fprintf(w, "event: mail\ndata: {\"count\":%d}\n\n", n)
				}
			}
			fmt.Fprint(w, ": ping\n\n")
		}
		if rc.Flush() != nil {
			return
		}
	}
}

func (d *dashboard) overview(*http.Request) (any, error) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	reg := d.app.Registry()
	routes, live := d.app.routeCounts()
	return map[string]any{
		"app":            programName(),
		"version":        Version,
		"mode":           "dev",
		"started":        processStart.UTC().Format(time.RFC3339),
		"uptime_seconds": int64(time.Since(processStart).Seconds()),
		"app_url":        d.appURL,
		"dashboard_url":  cmp.Or(os.Getenv("FLETCH_DEV_DASHBOARD"), d.dashURL),
		"go_version":     runtime.Version(),
		"goroutines":     runtime.NumGoroutine(),
		"memory": map[string]uint64{
			"heap_alloc_bytes": mem.HeapAlloc,
			"sys_bytes":        mem.Sys,
			"num_gc":           uint64(mem.NumGC),
		},
		"database":    dbDriver(d.app),
		"routes":      routes,
		"live_pages":  live,
		"commands":    len(d.app.Commands()),
		"requests":    len(d.ring.list()),
		"subsystems":  reg.Report().Subsystems,
		"fletch_dev":  supervisedURL() != "",
		"pid":         os.Getpid(),
		"working_dir": workingDir(),
	}, nil
}

func workingDir() string {
	wd, _ := os.Getwd()
	return wd
}

// dashRoute is one row of the routes panel. Link is set for GET routes
// without parameters, which a browser can open as they are.
type dashRoute struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind"`
	Handler string `json:"handler,omitempty"`
	Link    string `json:"link,omitempty"`
}

func (d *dashboard) routes(*http.Request) (any, error) {
	table := d.app.router.RouteTable()
	out := make([]dashRoute, 0, len(table))
	for _, rt := range table {
		row := dashRoute{Method: rt.Method, Path: rt.Path, Name: rt.Name, Kind: rt.Kind, Handler: rt.Handler}
		if (rt.Method == http.MethodGet || rt.Method == "") && rt.Kind != "mount" && !strings.ContainsAny(rt.Path, "{}*") && d.appURL != "" {
			row.Link = strings.TrimSuffix(d.appURL, "/") + rt.Path
		}
		out = append(out, row)
	}
	return out, nil
}

func (d *dashboard) jobs(r *http.Request) (any, error) {
	q := d.app.describeQueue()
	out := map[string]any{
		"provider":  q.Provider,
		"settings":  q.Settings,
		"listed":    false,
		"handlers":  []string{},
		"schedules": []quiver.ScheduleInfo{},
		"summary":   nil,
	}
	if in, ok := d.app.queue.(quiver.Inspector); ok {
		out["listed"] = true
		if k := in.Kinds(); k != nil {
			out["handlers"] = k
		}
		out["schedules"] = in.Schedules()
	}
	if res, terr := d.app.devJobs(r, nil); terr == nil {
		if jr, ok := res.(JobsResult); ok && jr.Summary != nil {
			out["summary"] = jr.Summary
		}
	}
	return out, nil
}

// dashMail is one sent message in the mail panel, newest first.
type dashMail struct {
	ID int `json:"id"`
	mail.Message
}

func (d *dashboard) mail(*http.Request) (any, error) {
	out := map[string]any{"provider": d.app.mailer.Describe().Provider, "inbox": false, "messages": []dashMail{}}
	outbox, ok := d.app.mailer.(*mail.OutboxMailer)
	if !ok {
		return out, nil
	}
	sent := outbox.Messages()
	msgs := make([]dashMail, len(sent))
	for i, m := range sent {
		msgs[len(sent)-1-i] = dashMail{ID: i + 1, Message: m}
	}
	out["inbox"], out["messages"] = true, msgs
	return out, nil
}

func (d *dashboard) commands(*http.Request) (any, error) {
	cmds := d.app.Commands()
	out := make([]cli.CommandSpec, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, cli.Spec(c))
	}
	return out, nil
}

// dbDriver names the database driver of the app: sqlite, postgres, the
// driver's package, or "none".
func dbDriver(a *App) string {
	if a.db == nil {
		return "none"
	}
	if isPostgres(a.db) {
		return "postgres"
	}
	t := reflect.TypeOf(a.db.Driver())
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return "unknown"
	}
	if strings.Contains(strings.ToLower(t.PkgPath()), "sqlite") {
		return "sqlite"
	}
	return t.PkgPath()
}

// startDashboard listens for the dashboard and serves it until ctx is
// done. It returns the dashboard's URL.
func (a *App) startDashboard(cfg serveConfig, appLn net.Listener, ring *requestRing, appURL string) (string, func(), error) {
	explicit := cfg.dashAddr
	if explicit == "" {
		explicit = a.dash.Addr
	}
	addr, err := dashboardAddr(explicit, appLn.Addr())
	if err != nil {
		return "", nil, err
	}
	ln, err := cli.ListenFree(addr)
	if err != nil {
		return "", nil, fmt.Errorf("dev dashboard: %w", err)
	}
	d := a.newDashboard(ring, appURL)
	d.dashURL, _ = cli.LocalURL(ln.Addr().String())
	srv := &http.Server{Handler: d, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("fletch: dev dashboard stopped", "error", err)
		}
	}()
	stop := func() {
		srv.Close()
		<-served
	}
	return d.dashURL, stop, nil
}
