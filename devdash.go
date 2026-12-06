package fletch

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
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
	// SlowQuery is the time at or above which a statement is flagged slow
	// in the Queries panel and request timelines. Default: 100ms.
	SlowQuery time.Duration
}

// DevPanel is one panel of the dev dashboard. Its data is served as JSON at
// /api/<ID> and refreshed live; a list of objects is shown as a table, any
// other value as JSON. The panel with ID "ai" is drawn by the AI renderer
// (runs, steps, tokens, tool I/O, approvals), fed by ai/airec.
type DevPanel struct {
	// ID is the panel's URL name: lower-case letters, digits, and '-'.
	ID    string
	Title string
	Data  func(r *http.Request) (any, error)
	// Action, when set, handles POST /api/<ID>/action from the panel's
	// buttons, behind the dashboard's CSRF and same-origin checks.
	Action func(r *http.Request) (any, error)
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
	// https asks for HTTPS with a local certificate; tls is set once it
	// is on.
	https bool
	tls   *devTLSInfo
	// grace and deregister time the graceful stop (see Run);
	// closeProviders closes the app's providers after it.
	grace, deregister time.Duration
	closeProviders    bool
}

// devServeConfig is the serve configuration from the environment that
// fletch dev and a developer set: FLETCH_DEV=1 for dev mode,
// FLETCH_DASHBOARD_ADDR, and FLETCH_NO_DASHBOARD=1.
func devServeConfig(getenv func(string) string) serveConfig {
	return serveConfig{
		dev:      getenv("FLETCH_DEV") == "1",
		dashAddr: getenv("FLETCH_DASHBOARD_ADDR"),
		noDash:   getenv("FLETCH_NO_DASHBOARD") == "1",
		https:    getenv("FLETCH_HTTPS") == "1",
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

var sensitiveQueryParams = map[string]bool{
	"sig": true, "signature": true, "token": true, "access_token": true, "refresh_token": true,
	"code": true, "state": true, "key": true, "api_key": true, "apikey": true, "secret": true,
	"password": true, "passwd": true, "auth": true, "authorization": true, "credential": true, "session": true,
}

// redactQuery returns q with the values of credential-bearing parameters
// replaced, so the request ring never holds a signature or token.
func redactQuery(q map[string][]string) map[string][]string {
	out := make(map[string][]string, len(q))
	for k, vs := range q {
		if !sensitiveQueryParams[strings.ToLower(k)] {
			out[k] = vs
			continue
		}
		masked := make([]string, len(vs))
		for i := range vs {
			masked[i] = "[REDACTED]"
		}
		out[k] = masked
	}
	return out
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
	// The detail fields: header values that carry credentials are
	// redacted.
	Query           map[string][]string `json:"query,omitempty"`
	RequestHeaders  map[string][]string `json:"request_headers,omitempty"`
	ResponseHeaders map[string][]string `json:"response_headers,omitempty"`
	RemoteAddr      string              `json:"remote_addr,omitempty"`
	// Queries counts the statements tied to the request.
	QueryCount int    `json:"query_count"`
	Panic      string `json:"panic,omitempty"`
	Stack      string `json:"stack,omitempty"`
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

// get returns the request with the given ID.
func (r *requestRing) get(id int64) (devRequest, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.buf {
		if e.ID == id {
			return e, true
		}
	}
	return devRequest{}, false
}

func (r *requestRing) clear() {
	r.mu.Lock()
	r.buf = nil
	r.mu.Unlock()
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
		trace := &panicTrace{}
		reqHeaders := redactHeaders(r.Header)
		defer func() {
			status := rw.status
			if status == 0 {
				status = http.StatusOK
			}
			e := devRequest{
				Time: start, Method: r.Method, Path: path, Status: status,
				DurationMS: float64(time.Since(start).Microseconds()) / 1000, Bytes: rw.bytes,
				RequestID: w.Header().Get(RequestIDHeader), Query: redactQuery(r.URL.Query()),
				RequestHeaders: reqHeaders, ResponseHeaders: redactHeaders(w.Header()),
				RemoteAddr: r.RemoteAddr, Panic: trace.value, Stack: trace.stack,
			}
			if len(e.Query) == 0 {
				e.Query = nil
			}
			e.QueryCount = countRequestQueries(e.RequestID)
			if status >= 500 {
				e.Error = http.StatusText(status)
			}
			if e.Panic != "" {
				e.Error = "panic: " + e.Panic
			}
			ring.add(e)
			recordPanic(trace, e.RequestID, start)
			if log != nil {
				mu.Lock()
				fmt.Fprintf(log, "%s %s %s %s %s\n", st.Dim(start.Format("15:04:05")), st.Bold(fmt.Sprintf("%-6s", r.Method)), path, st.Status(status), st.Dim(formatMS(e.DurationMS)))
				mu.Unlock()
			}
		}()
		next.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), panicTraceKey{}, trace)))
	})
}

// panicTrace is where Recover leaves a recovered panic for the dev request
// log.
type panicTrace struct{ value, typ, stack string }

type panicTraceKey struct{}

// redactedHeaders carry credentials; the dashboard shows their shape only.
var redactedHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Fletch-Csrf"}

// redactHeaders copies h with credential values replaced: an Authorization
// keeps its scheme and a Cookie its cookie names.
func redactHeaders(h http.Header) map[string][]string {
	if len(h) == 0 {
		return nil
	}
	out := h.Clone()
	for _, k := range redactedHeaders {
		vals := out[k]
		for i, v := range vals {
			switch k {
			case "Authorization", "Proxy-Authorization":
				if scheme, _, ok := strings.Cut(v, " "); ok {
					vals[i] = scheme + " " + redacted
					continue
				}
			case "Cookie":
				parts := strings.Split(v, ";")
				for j, p := range parts {
					name, _, _ := strings.Cut(strings.TrimSpace(p), "=")
					parts[j] = name + "=" + redacted
				}
				vals[i] = strings.Join(parts, "; ")
				continue
			case "Set-Cookie":
				name, _, _ := strings.Cut(v, "=")
				vals[i] = name + "=" + redacted
				continue
			}
			vals[i] = redacted
		}
	}
	return out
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
	// devURL is the dashboard URL fletch dev advertises
	// (FLETCH_DEV_DASHBOARD); its proxy forwards to this dashboard.
	devURL *url.URL
	tls    *devTLSInfo
	panels []DevPanel
	mux    *http.ServeMux
	// csrf is the token every mutating request must echo in the
	// X-Fletch-CSRF header. Only a same-origin page can read it.
	csrf    string
	queries *ring[queryHistoryEntry]
	pubsub  *pubsubLog
}

// reservedPanelIDs are dashboard API paths a custom panel cannot take.
var reservedPanelIDs = []string{"panels", "events", "pubsub", "config", "storage", "static", "database", "logs", "dumps", "exceptions", "query-insights", "queries", "schedule-runs", "spans"}

func (a *App) newDashboard(ring *requestRing, appURL string) *dashboard {
	d := &dashboard{app: a, ring: ring, appURL: appURL, csrf: rand.Text(), queries: newQueryHistory(), pubsub: newPubSubLog()}
	d.devURL = advertisedDevURL(os.Getenv("FLETCH_DEV_DASHBOARD"))
	d.panels = []DevPanel{
		{ID: "overview", Title: "Overview", Data: d.overview},
		{ID: "routes", Title: "Routes", Data: d.routes},
		{ID: "requests", Title: "Requests", Data: func(*http.Request) (any, error) { return ring.list(), nil }},
		{ID: "jobs", Title: "Jobs", Data: d.jobs},
		{ID: "mail", Title: "Mail", Data: d.mail},
		{ID: "commands", Title: "Commands", Data: d.commands},
	}
	if a.nock != nil {
		d.panels = append(d.panels, DevPanel{ID: "queries", Title: "Queries", Data: func(*http.Request) (any, error) { return devQueries.list(), nil }})
	}
	for _, p := range a.dash.Panels {
		if !panelIDRE.MatchString(p.ID) || slices.Contains(reservedPanelIDs, p.ID) || p.Data == nil {
			slog.Warn("fletch: dev dashboard panel skipped: it needs an ID of lower-case letters, digits, and '-' other than "+strings.Join(reservedPanelIDs, ", ")+", and a Data func", "id", p.ID)
			continue
		}
		if d.panel(p.ID) != nil {
			slog.Warn("fletch: dev dashboard panel skipped: its ID is taken", "id", p.ID)
			continue
		}
		d.panels = append(d.panels, p)
	}
	d.mux = d.routesMux()
	return d
}

// routesMux maps the dashboard's paths. Every route that changes state is
// wrapped in d.mutating; a method a path does not serve gets 405 before any
// check runs.
func (d *dashboard) routesMux() *http.ServeMux {
	m := http.NewServeMux()
	page := func(name, ctype string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { d.static(w, name, ctype) }
	}
	m.HandleFunc("GET /{$}", page("devdash/index.html", "text/html; charset=utf-8"))
	m.HandleFunc("GET /index.html", page("devdash/index.html", "text/html; charset=utf-8"))
	m.HandleFunc("GET /static/app.js", page("devdash/app.js", "text/javascript; charset=utf-8"))
	m.HandleFunc("GET /static/app.css", page("devdash/app.css", "text/css; charset=utf-8"))
	m.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, dashIcon)
	})
	m.HandleFunc("GET /api/panels", func(w http.ResponseWriter, _ *http.Request) {
		out := make([]map[string]string, len(d.panels))
		for i, p := range d.panels {
			out[i] = map[string]string{"id": p.ID, "title": p.Title}
		}
		writeDashJSON(w, http.StatusOK, out)
	})
	m.HandleFunc("GET /api/events", d.events)
	m.HandleFunc("GET /api/{panel}", d.servePanel)
	m.Handle("POST /api/{panel}/action", d.mutating(d.panelAction))

	m.HandleFunc("GET /api/requests/{id}", d.requestDetail)
	m.Handle("POST /api/requests/clear", d.mutating(func(w http.ResponseWriter, _ *http.Request) {
		d.ring.clear()
		writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	m.HandleFunc("GET /api/database", d.database)
	m.HandleFunc("GET /api/database/migrations", d.databaseMigrations)
	m.HandleFunc("GET /api/database/tables/{name}", d.databaseTable)
	m.HandleFunc("GET /api/database/history", d.databaseHistory)
	m.Handle("POST /api/database/query", d.mutating(d.databaseQuery))
	m.Handle("POST /api/database/migrate", d.mutating(d.databaseMigrate))

	m.Handle("POST /api/commands/run", d.mutating(d.runCommand))

	m.Handle("POST /api/jobs/retry", d.mutating(d.jobsRetry))
	m.Handle("POST /api/jobs/cancel", d.mutating(d.jobsCancel))
	m.Handle("POST /api/jobs/delete", d.mutating(d.jobsDelete))
	m.Handle("POST /api/jobs/queues/{name}/pause", d.mutating(d.jobsPauseQueue))
	m.Handle("POST /api/jobs/queues/{name}/resume", d.mutating(d.jobsResumeQueue))
	m.Handle("POST /api/jobs/purge", d.mutating(d.jobsPurge))
	m.Handle("POST /api/jobs/schedule/run", d.mutating(d.jobsRunSchedule))

	m.HandleFunc("GET /api/mail/{id}", d.mailDetail)
	m.HandleFunc("GET /api/mail/{id}/html", d.mailHTML)
	m.Handle("DELETE /api/mail/{id}", d.mutating(d.mailDelete))
	m.Handle("POST /api/mail/clear", d.mutating(d.mailClear))

	m.HandleFunc("GET /api/config", d.config)
	m.HandleFunc("GET /api/static", d.staticExport)

	m.HandleFunc("GET /api/storage/disks", d.storageDisksList)
	m.HandleFunc("GET /api/storage/objects", d.storageObjects)
	m.HandleFunc("GET /api/storage/object", d.storageObject)
	m.Handle("POST /api/storage/upload", d.mutating(d.storageUpload))
	m.Handle("POST /api/storage/sign", d.mutating(d.storageSign))
	m.Handle("DELETE /api/storage/object", d.mutating(d.storageDelete))

	m.HandleFunc("GET /api/pubsub", d.pubsubEvents)
	m.HandleFunc("GET /api/pubsub/stream", d.pubsubStream)
	m.Handle("POST /api/pubsub/publish", d.mutating(d.pubsubPublish))
	m.Handle("POST /api/pubsub/clear", d.mutating(d.pubsubClear))

	m.HandleFunc("GET /api/logs", d.logs)
	m.Handle("POST /api/logs/clear", d.mutating(func(w http.ResponseWriter, _ *http.Request) {
		devHub.logs.clear()
		writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	m.HandleFunc("GET /api/exceptions", d.exceptions)
	m.Handle("POST /api/exceptions/clear", d.mutating(func(w http.ResponseWriter, _ *http.Request) {
		devHub.exceptions.clear()
		writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	m.HandleFunc("GET /api/query-insights", d.queryInsights)
	m.Handle("POST /api/queries/explain", d.mutating(d.explain))
	m.HandleFunc("GET /api/schedule-runs", func(w http.ResponseWriter, _ *http.Request) {
		writeDashJSON(w, http.StatusOK, map[string]any{"runs": devHub.scheduleRuns.list(), "capacity": scheduleRunRingSize})
	})
	m.HandleFunc("GET /api/spans", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		out := []devSpan{}
		for _, s := range devHub.spans.list() {
			if kind == "" || s.Kind == kind {
				out = append(out, s)
			}
		}
		writeDashJSON(w, http.StatusOK, map[string]any{"spans": out, "capacity": spanRingSize})
	})
	m.HandleFunc("GET /api/dumps", d.dumps)
	m.Handle("POST /api/dumps/clear", d.mutating(func(w http.ResponseWriter, _ *http.Request) {
		devHub.dumps.clear()
		writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	return m
}

func (d *dashboard) panel(id string) *DevPanel {
	for i := range d.panels {
		if d.panels[i].ID == id {
			return &d.panels[i]
		}
	}
	return nil
}

func (d *dashboard) servePanel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("panel")
	panel := d.panel(id)
	if panel == nil {
		writeDashJSON(w, http.StatusNotFound, map[string]string{"error": "no panel " + id})
		return
	}
	v, err := panel.Data(r)
	if err != nil {
		writeDashJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeDashJSON(w, http.StatusOK, v)
}

func (d *dashboard) panelAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("panel")
	panel := d.panel(id)
	if panel == nil || panel.Action == nil {
		writeDashJSON(w, http.StatusNotFound, map[string]string{"error": "no action for panel " + id})
		return
	}
	v, err := panel.Action(r)
	if err != nil {
		writeDashJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeDashJSON(w, http.StatusOK, v)
}

// dashIcon is served at /favicon.ico; index.html links the same mark as a
// data: URL.
const dashIcon = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><path fill-rule="evenodd" d="M6.5 0 H25.5 C29.08995 0 32 2.91005 32 6.5 V25.5 C32 29.08995 29.08995 32 25.5 32 H6.5 C2.91005 32 0 29.08995 0 25.5 V23.2 L8.2 16 L0 8.8 V6.5 C0 2.91005 2.91005 0 6.5 0 Z M8.64 23.8 L12.96 23.8 L13.92 19 L18.48 19 L20.76 15.4 L14.646 15.4 L15.36 11.8 L23.16 11.8 L25.56 8.2 L12.48 8.2 Z" fill="#18181B"/></svg>`

// dashCSP keeps scripts to the dashboard's own files. Mail previews are
// frames of /api/mail/{id}/html, which sets its own sandboxed policy.
const dashCSP = "default-src 'self'; img-src 'self' data: http: https:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// CSRFHeader is the header a mutating dashboard request carries the token
// in; csrfTokenHeader is the response header that hands the token out.
const (
	csrfHeader      = "X-Fletch-CSRF"
	csrfTokenHeader = "X-Fletch-CSRF-Token"
)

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
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.Set(csrfTokenHeader, d.csrf)
	}
	d.mux.ServeHTTP(w, r)
}

// mutating guards a route that changes state against cross-site requests:
// a browser's Sec-Fetch-Site must be same-origin or none, an Origin must be
// the dashboard's own, and the X-Fletch-CSRF header must carry the
// dashboard's token. A custom header also forces a CORS preflight, which
// the dashboard never grants.
func (d *dashboard) mutating(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reason := d.crossSite(r); reason != "" {
			writeDashJSON(w, http.StatusForbidden, map[string]string{"error": reason, "code": "csrf"})
			return
		}
		next(w, r)
	})
}

// crossSite says why r may not change state, or "" when it may.
func (d *dashboard) crossSite(r *http.Request) string {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "", "same-origin", "none":
	default:
		return "cross-site request refused (Sec-Fetch-Site: " + site + ")"
	}
	if origin := r.Header.Get("Origin"); origin != "" && !d.sameOrigin(r, origin) {
		return "cross-origin request refused (Origin: " + origin + ")"
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(d.csrf)) != 1 {
		return "missing or invalid " + csrfHeader + " header; read the token from the " + csrfTokenHeader + " response header"
	}
	return ""
}

// sameOrigin reports whether origin is the dashboard as the request reached
// it: its own scheme and Host, or, behind the fletch proxy on loopback, the
// forwarded scheme and host.
func (d *dashboard) sameOrigin(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if strings.EqualFold(u.Scheme, scheme) && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if d.devURL != nil && loopback(r.RemoteAddr) && strings.EqualFold(u.Scheme, d.devURL.Scheme) && strings.EqualFold(u.Host, d.devURL.Host) {
		return true
	}
	fwdHost, fwdProto := r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto")
	return fwdHost != "" && loopback(r.RemoteAddr) && strings.EqualFold(u.Host, fwdHost) && strings.EqualFold(u.Scheme, cmp.Or(fwdProto, "http"))
}

// advertisedDevURL parses fletch dev's dashboard URL, keeping it only when
// it is plain http on a loopback host with an explicit port.
func advertisedDevURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return nil
	}
	h := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(h); h != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}
}

func (d *dashboard) static(w http.ResponseWriter, name, ctype string) {
	b, err := devDashFiles.ReadFile(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = w.Write(b)
}

func writeDashJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// dashError writes {"error": msg} with status.
func dashError(w http.ResponseWriter, status int, msg string) {
	writeDashJSON(w, status, map[string]string{"error": msg})
}

// readDashJSON decodes a request body of at most 1 MiB into v, writing a
// 400 and returning false when it cannot.
func readDashJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		dashError(w, http.StatusBadRequest, "bad JSON body: "+err.Error())
		return false
	}
	return true
}

func (d *dashboard) requestDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		dashError(w, http.StatusNotFound, "no request "+r.PathValue("id"))
		return
	}
	e, ok := d.ring.get(id)
	if !ok {
		dashError(w, http.StatusNotFound, "no request "+r.PathValue("id"))
		return
	}
	writeDashJSON(w, http.StatusOK, buildRequestDetail(e))
}

// dashPing is how often the event stream sends a keep-alive.
var dashPing = 2 * time.Second

// events streams a "request" event per request, "log" and "dump" events, a
// "mail" event when the dev outbox changes, and a comment every dashPing
// to keep proxies from closing the stream.
func (d *dashboard) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ch := d.ring.subscribe()
	defer d.ring.unsubscribe(ch)
	hub, unsubscribe := devHub.events.subscribe()
	defer unsubscribe()
	fmt.Fprint(w, "event: hello\ndata: {}\n\n")
	if rc.Flush() != nil {
		return
	}
	outbox, _ := d.app.mailer.(*mail.OutboxMailer)
	var mailChanged <-chan struct{}
	if outbox != nil {
		mailChanged = outbox.Changed()
	}
	tick := time.NewTicker(dashPing)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			writeSSE(w, "request", e)
		case e := <-hub:
			writeSSE(w, e.name, e.data)
		case <-mailChanged:
			mailChanged = outbox.Changed()
			writeSSE(w, "mail", map[string]int{"count": len(outbox.Entries())})
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// writeSSE writes one server-sent event with v as its JSON data.
func writeSSE(w io.Writer, event string, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
}

// devTLSInfo is the HTTPS setup of a serve --https run.
type devTLSInfo struct {
	Enabled bool     `json:"enabled"`
	Hosts   []string `json:"hosts,omitempty"`
	CAFile  string   `json:"ca_file,omitempty"`
}

// statusPill is one quick status of the overview: ok, warn, error, or off.
type statusPill struct {
	State  string `json:"state"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

func (d *dashboard) overview(r *http.Request) (any, error) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	reg := d.app.Registry()
	routes, live := d.app.routeCounts()
	tlsInfo := devTLSInfo{}
	if d.tls != nil {
		tlsInfo = *d.tls
	}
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
		"logs":        devHub.logs.len(),
		"dumps":       devHub.dumps.len(),
		"subsystems":  reg.Report().Subsystems,
		"fletch_dev":  supervisedURL() != "",
		"pid":         os.Getpid(),
		"working_dir": workingDir(),
		"tls":         tlsInfo,
		"status":      d.statusPills(r.Context(), tlsInfo),
		"csrf_token":  d.csrf,
	}, nil
}

// statusPills are the overview's quick statuses of the database, the job
// queue, the mailer, and HTTPS.
func (d *dashboard) statusPills(ctx context.Context, tlsInfo devTLSInfo) map[string]statusPill {
	out := map[string]statusPill{}
	db := statusPill{State: "off", Label: "none", Detail: "no database; configure fletch.WithDB"}
	if d.app.db != nil {
		db = statusPill{State: "ok", Label: dbDriver(d.app)}
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		if err := d.app.db.PingContext(pctx); err != nil {
			db.State, db.Detail = "error", err.Error()
		}
		cancel()
	}
	out["db"] = db

	q := d.app.describeQueue()
	queue := statusPill{State: "ok", Label: q.Provider, Detail: "workers off"}
	if q.Settings["workers_enabled"] == "true" {
		queue.Detail = "workers on"
	} else {
		queue.State = "warn"
	}
	if m, ok := d.app.queue.(quiver.Manager); ok {
		if counts, err := m.JobCounts(ctx); err == nil && counts[quiver.JobFailed] > 0 {
			queue.State, queue.Detail = "warn", plural(counts[quiver.JobFailed], "failed job")
		}
	}
	out["queue"] = queue

	mailer := statusPill{State: "ok", Label: d.app.mailer.Describe().Provider, Detail: "delivers for real"}
	if o, ok := d.app.mailer.(*mail.OutboxMailer); ok {
		mailer.Detail = plural(len(o.Entries()), "message") + " in the dev inbox"
	}
	out["mail"] = mailer

	tlsPill := statusPill{State: "off", Label: "http"}
	if tlsInfo.Enabled {
		tlsPill = statusPill{State: "ok", Label: "https", Detail: strings.Join(tlsInfo.Hosts, ", ")}
	}
	out["tls"] = tlsPill
	return out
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
	d.tls = cfg.tls
	release := devHub.activate()
	slowQueryNS.Store(int64(cmp.Or(a.dash.SlowQuery, defaultSlowQuery)))
	unobservePubSub := d.observePubSub()
	unobserveOutbox := observeOutbox(a.mailer)
	prevRelease := release
	release = func() { unobserveOutbox(); unobservePubSub(); prevRelease() }
	if a.nock != nil {
		unobserve := a.nock.AddObserver(devQueryObserver{})
		prev := release
		release = func() { unobserve(); prev() }
	}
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
		release()
	}
	return d.dashURL, stop, nil
}
