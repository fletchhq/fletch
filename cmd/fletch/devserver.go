package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/assets/pipeline"
	"github.com/fletchhq/fletch/ax"
)

// launch is how to start one build of the app.
type launch struct {
	path string
	args []string
	env  []string
}

// buildFunc runs codegen and go build. Template and Go errors come back as
// diagnostics; err is for failures that are not the app's code.
type buildFunc func(ctx context.Context) (launch, []ax.Diagnostic, error)

// devServer is the `fletch dev` orchestrator: a reverse proxy in front of
// the current app process, the browser event stream, the error overlay,
// and the runtime AX endpoint.
type devServer struct {
	log    io.Writer
	build  buildFunc
	assets pipeline.Pipeline
	// textSwap, when set, handles a change to .crest files alone without a
	// restart when only their static text changed.
	textSwap textSwapFunc

	// hold is how long a request waits for an app process before it gets
	// an error page.
	hold time.Duration
	// startTimeout bounds how long a new process may take to accept.
	startTimeout time.Duration
	// stopTimeout bounds in-flight requests and graceful exit of a retired
	// process.
	stopTimeout time.Duration

	mu          sync.Mutex
	cur         *appProc
	ready       chan struct{}
	buildDiags  []ax.Diagnostic
	assetDiags  []ax.Diagnostic
	lastErr     *ax.Diagnostic
	procs       sync.WaitGroup
	seq         int
	hub         eventHub
	logs        logRing
	browser     browserRing
	assetsProxy http.Handler

	// publicURL is the proxy's own URL, which the app shows for its links.
	publicURL string
	// dashURL is the URL of the dashboard proxy, or "" when the dashboard
	// is off. Each build serves its dashboard on a private port of its own.
	dashURL string
	// color forces color in the app's output, which fletch dev relays to
	// a color terminal.
	color bool
}

func newDevServer(log io.Writer, build buildFunc, assets pipeline.Pipeline) *devServer {
	s := &devServer{
		log: log, build: build, assets: assets,
		hold: 15 * time.Second, startTimeout: 30 * time.Second, stopTimeout: 5 * time.Second,
		ready: make(chan struct{}),
	}
	s.logs.max = 1000
	if assets != nil {
		s.assetsProxy = assets.DevHandler()
	}
	return s
}

// appProc is one running build of the app.
type appProc struct {
	cmd   *exec.Cmd
	addr  string
	proxy *httputil.ReverseProxy
	// transport is the proxy's own, so stop can drop its idle connections.
	transport *http.Transport
	// dash proxies to the build's dev dashboard; nil when it is off.
	dash *httputil.ReverseProxy
	done chan struct{}

	mu      sync.Mutex
	active  int
	retired bool
	idle    chan struct{}
	// rewrites patch the static text this process still renders from the
	// templates it was built with.
	rewrites []htmlPatch
}

func (p *appProc) addRewrites(r []htmlPatch) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rewrites = append(p.rewrites, r...)
}

func (p *appProc) currentRewrites() []htmlPatch {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.rewrites)
}

func (p *appProc) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active--
	if p.retired && p.active == 0 {
		close(p.idle)
	}
}

func (p *appProc) retire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retired = true
	if p.active == 0 {
		close(p.idle)
	}
}

func (p *appProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// devEvent is one message on /_fletch/dev.
type devEvent struct {
	Type    string      `json:"type"`
	Paths   []string    `json:"paths,omitempty"`
	Patches []textPatch `json:"patches,omitempty"`
}

type eventHub struct {
	mu   sync.Mutex
	subs map[chan devEvent]struct{}
}

func (h *eventHub) subscribe() chan devEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[chan devEvent]struct{}{}
	}
	ch := make(chan devEvent, 16)
	h.subs[ch] = struct{}{}
	return ch
}

func (h *eventHub) unsubscribe(ch chan devEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, ch)
}

// broadcast sends e to every client; a client too slow to keep 16 events
// buffered misses it and catches up on the next reload.
func (h *eventHub) broadcast(e devEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// logRing keeps the last max lines of app and orchestrator output, each
// with the time it arrived.
type logRing struct {
	mu    sync.Mutex
	max   int
	lines []logLine
	part  []byte
	now   func() time.Time
}

type logLine struct {
	at   time.Time
	text string
}

func (r *logRing) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.part = append(r.part, b...)
	for {
		i := bytes.IndexByte(r.part, '\n')
		if i < 0 {
			break
		}
		r.add(string(bytes.TrimRight(r.part[:i], "\r")))
		r.part = r.part[i+1:]
	}
	return len(b), nil
}

func (r *logRing) add(line string) {
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	r.lines = append(r.lines, logLine{at: now(), text: line})
	if over := len(r.lines) - r.max; over > 0 {
		r.lines = slices.Delete(r.lines, 0, over)
	}
}

func (r *logRing) tail(n int, contains string) []string {
	return r.filter(n, logFilter{contains: contains})
}

// filter returns the last n lines f keeps, oldest first.
func (r *logRing) filter(n int, f logFilter) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for i := len(r.lines) - 1; i >= 0 && len(out) < n; i-- {
		l := r.lines[i]
		if !f.since.IsZero() && l.at.Before(f.since) {
			break
		}
		if f.keeps(l.text) {
			out = append(out, l.text)
		}
	}
	slices.Reverse(out)
	if out == nil {
		out = []string{}
	}
	return out
}

func (s *devServer) logf(format string, args ...any) {
	line := fmt.Sprintf("fletch dev: "+format, args...)
	fmt.Fprintln(s.log, line)
	_, _ = s.logs.Write([]byte(line + "\n"))
}

// rebuild builds the app and, when the build is good, starts the new
// process and swaps the proxy to it. A failed build keeps the old process
// and shows the overlay until a later build succeeds.
func (s *devServer) rebuild(ctx context.Context) {
	start := time.Now()
	l, diags, err := s.build(ctx)
	if err != nil {
		diags = append(diags, devDiag("W5000", err.Error(), "fix the error above; fletch dev retries on the next save"))
	}
	if slices.ContainsFunc(diags, func(d ax.Diagnostic) bool { return d.Severity == ax.SeverityError }) {
		s.fail(diags)
		return
	}
	p, err := s.start(ctx, l)
	if err != nil {
		s.fail([]ax.Diagnostic{devDiag("W5000", err.Error(), "the app must listen on $PORT (or $FLETCH_ADDR) and keep running")})
		return
	}
	s.swap(p)
	s.logf("built in %d ms", time.Since(start).Milliseconds())
}

func devDiag(code, msg, hint string) ax.Diagnostic {
	return ax.Diagnostic{Code: code, Severity: ax.SeverityError, Message: msg, Hint: hint}
}

func (s *devServer) fail(diags []ax.Diagnostic) {
	s.mu.Lock()
	s.buildDiags = diags
	d := diags[0]
	s.lastErr = &d
	s.mu.Unlock()
	for _, d := range diags {
		if d.File == "" {
			s.logf("%s %s", d.Code, d.Message)
		} else {
			s.logf("%s:%d:%d: %s %s", d.File, d.Line, d.Col, d.Code, d.Message)
		}
		if strings.HasPrefix(d.Hint, "Hint:") {
			s.logf("%s", d.Hint)
		}
	}
	s.hub.broadcast(devEvent{Type: "error"})
}

// changed reacts to changed files: assets first, since a CSS swap needs no
// restart, then a rebuild for Go, template, and module changes; a content file change
// only reloads the browser. A change to
// the static text of templates alone is patched into the page instead.
func (s *devServer) changed(ctx context.Context, paths []string) {
	if s.swapStatics(ctx, paths) {
		return
	}
	var assetPaths, contentPaths []string
	rebuild := false
	for _, p := range paths {
		switch {
		case isContentFile(p):
			contentPaths = append(contentPaths, p)
		case strings.HasPrefix(p, "assets/"), strings.HasPrefix(p, "resources/"):
			assetPaths = append(assetPaths, p)
		case strings.HasSuffix(p, ".crest"):
			assetPaths = append(assetPaths, p)
			rebuild = true
		default:
			rebuild = true
		}
	}
	if s.assets != nil && len(assetPaths) > 0 {
		n := notifyAll
		if rebuild {
			n = notifyNone
		}
		s.assetsChanged(ctx, assetPaths, n)
	}
	if rebuild {
		s.rebuild(ctx)
		return
	}
	if len(contentPaths) > 0 {
		s.hub.broadcast(devEvent{Type: "reload", Paths: contentPaths})
	}
}

// swapStatics handles paths when they are all .crest files whose new
// templates differ from the running build only in static text: the running
// process stays up, its HTML is patched from now on, and browsers get a
// statics event to patch the page in place.
func (s *devServer) swapStatics(ctx context.Context, paths []string) bool {
	if s.textSwap == nil || len(paths) == 0 || slices.ContainsFunc(paths, func(p string) bool { return !strings.HasSuffix(p, ".crest") }) {
		return false
	}
	s.mu.Lock()
	p := s.cur
	broken := s.currentDiags() != nil
	s.mu.Unlock()
	if p == nil || broken {
		return false
	}
	text, rewrites, ok := s.textSwap(ctx, paths)
	if !ok {
		return false
	}
	p.addRewrites(rewrites)
	if s.assets != nil {
		s.assetsChanged(ctx, paths, notifyCSS)
	}
	s.logf("patched template text in place (%d change(s)); the app keeps running at %s", len(text), p.addr)
	s.hub.broadcast(devEvent{Type: "statics", Paths: paths, Patches: text})
	return true
}

// assetNotify says which asset events reach browsers.
type assetNotify int

const (
	notifyNone assetNotify = iota
	notifyAll
	// notifyCSS drops reloads: a template text swap patches the page in
	// place, and a reload would throw away its live state.
	notifyCSS
)

func (s *devServer) assetsChanged(ctx context.Context, paths []string, notify assetNotify) {
	events, err := s.assets.Changed(ctx, paths)
	s.mu.Lock()
	hadErr := s.assetDiags != nil
	if err != nil {
		d := devDiag("W0402", err.Error(), "fix the stylesheet or script; fletch dev rebuilds it on the next save")
		d.File = paths[0]
		s.assetDiags = []ax.Diagnostic{d}
		s.lastErr = &d
	} else {
		s.assetDiags = nil
	}
	s.mu.Unlock()
	if err != nil {
		s.logf("assets: %v", err)
		s.hub.broadcast(devEvent{Type: "error"})
		return
	}
	switch {
	case notify == notifyNone:
		return
	case hadErr && notify == notifyCSS:
		s.hub.broadcast(devEvent{Type: "css"})
		return
	case hadErr:
		s.hub.broadcast(devEvent{Type: "reload"})
		return
	}
	for _, e := range events {
		switch {
		case e.Kind == pipeline.DevCSS:
			s.hub.broadcast(devEvent{Type: "css", Paths: e.Paths})
		case notify == notifyAll:
			s.hub.broadcast(devEvent{Type: "reload", Paths: e.Paths})
		}
	}
}

// freePort asks the OS for an unused loopback port.
func freePort() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

// start runs one build on a fresh loopback port and waits until it
// accepts connections.
func (s *devServer) start(ctx context.Context, l launch) (*appProc, error) {
	addr, err := freePort()
	if err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(addr)
	s.mu.Lock()
	s.seq++
	seq := s.seq
	s.mu.Unlock()
	cmd := exec.Command(l.path, l.args...)
	if name := devAppName(); name != "" {
		cmd.Args[0] = name
	}
	cmd.Env = append(append(os.Environ(), l.env...), "PORT="+port, "FLETCH_ADDR="+addr, "FLETCH_DEV=1", "FLETCH_HTTPS=0")
	if s.publicURL != "" {
		cmd.Env = append(cmd.Env, "FLETCH_DEV_PROXY="+s.publicURL)
	}
	if s.color {
		cmd.Env = append(cmd.Env, "CLICOLOR_FORCE=1")
	}
	var dashAddr string
	if s.dashURL != "" {
		if dashAddr, err = freePort(); err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "FLETCH_DASHBOARD_ADDR="+dashAddr, "FLETCH_DEV_DASHBOARD="+s.dashURL)
	} else {
		cmd.Env = append(cmd.Env, "FLETCH_NO_DASHBOARD=1")
	}
	out := io.MultiWriter(&s.logs, prefixWriter(s.log, fmt.Sprintf("app[%d] ", seq)))
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the app: %w", err)
	}
	p := &appProc{cmd: cmd, addr: addr, done: make(chan struct{}), idle: make(chan struct{})}
	if dashAddr != "" {
		p.dash = dashboardProxy(dashAddr)
	}
	s.procs.Add(1)
	go func() {
		defer s.procs.Done()
		err := cmd.Wait()
		close(p.done)
		s.exited(p, err)
	}()
	target := &url.URL{Scheme: "http", Host: addr}
	p.transport = http.DefaultTransport.(*http.Transport).Clone()
	// A page loads many images at once; with the default of 2 idle
	// connections the rest are closed and redialed on every burst.
	p.transport.MaxIdleConnsPerHost = 16
	p.proxy = &httputil.ReverseProxy{
		Transport: p.transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
			r.Out.Header.Del("Accept-Encoding")
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusInternalServerError && resp.Header.Get(liveErrorHeader) != "" {
				return s.liveErrorOverlay(resp)
			}
			return injectDevScript(resp, p.currentRewrites())
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// The browser left, as on a fast Back: there is no one to show
			// an overlay to.
			if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
				return
			}
			s.overlay(w, r, http.StatusBadGateway, []ax.Diagnostic{devDiag("W5000", "the app did not answer: "+err.Error(), "see the app log above")})
		},
	}
	deadline := time.Now().Add(s.startTimeout)
	for {
		if p.exited() {
			return nil, fmt.Errorf("the app exited before it accepted connections; last output:\n%s", strings.Join(s.logs.tail(10, ""), "\n"))
		}
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return p, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			s.stop(p)
			return nil, fmt.Errorf("the app did not listen on %s (PORT=%s) within %s", addr, port, s.startTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// exited clears the upstream when its process ends on its own.
func (s *devServer) exited(p *appProc, err error) {
	s.mu.Lock()
	if s.cur != p {
		s.mu.Unlock()
		return
	}
	s.cur = nil
	s.ready = make(chan struct{})
	msg := "the app exited"
	if err != nil {
		msg += ": " + err.Error()
	}
	d := devDiag("W5000", msg, "fletch dev restarts it on the next save")
	s.lastErr = &d
	s.mu.Unlock()
	s.logf("%s", msg)
	s.hub.broadcast(devEvent{Type: "error"})
}

// swap makes p the upstream, clears the build error, tells browsers to
// reload, and retires the old process once its requests finish.
func (s *devServer) swap(p *appProc) {
	s.mu.Lock()
	old := s.cur
	s.cur = p
	if old == nil {
		close(s.ready)
	}
	s.buildDiags = nil
	s.mu.Unlock()
	s.hub.broadcast(devEvent{Type: "reload"})
	if old != nil {
		old.retire()
		go func() {
			select {
			case <-old.idle:
			case <-time.After(s.stopTimeout):
			}
			s.stop(old)
		}()
	}
}

// stop asks a process to exit, then kills it after stopTimeout.
func (s *devServer) stop(p *appProc) {
	defer p.transport.CloseIdleConnections()
	if p.exited() {
		return
	}
	if runtime.GOOS == "windows" {
		_ = p.cmd.Process.Kill()
	} else {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-p.done:
	case <-time.After(s.stopTimeout):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// shutdown stops the current process and waits for every process.
func (s *devServer) shutdown() {
	s.mu.Lock()
	p := s.cur
	s.cur = nil
	s.mu.Unlock()
	if p != nil {
		s.stop(p)
	}
	s.procs.Wait()
}

// acquire returns the current process with a request counted on it,
// waiting up to hold for one to come up. It returns the diagnostics to
// show instead when the build is broken or nothing comes up.
func (s *devServer) acquire(ctx context.Context) (*appProc, []ax.Diagnostic) {
	timer := time.NewTimer(s.hold)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if diags := s.currentDiags(); diags != nil {
			s.mu.Unlock()
			return nil, diags
		}
		if p := s.cur; p != nil {
			p.mu.Lock()
			p.active++
			p.mu.Unlock()
			s.mu.Unlock()
			return p, nil
		}
		ready := s.ready
		last := s.lastErr
		s.mu.Unlock()
		select {
		case <-ready:
		case <-timer.C:
			if last != nil {
				return nil, []ax.Diagnostic{*last}
			}
			return nil, []ax.Diagnostic{devDiag("W5000", "the app is not running yet", "wait for the build to finish")}
		case <-ctx.Done():
			return nil, []ax.Diagnostic{devDiag("W5000", "request canceled while the app was starting", "")}
		}
	}
}

// currentDiags is what the overlay shows; callers hold mu.
func (s *devServer) currentDiags() []ax.Diagnostic {
	if s.buildDiags == nil && s.assetDiags == nil {
		return nil
	}
	return append(slices.Clone(s.buildDiags), s.assetDiags...)
}

func (s *devServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/_fletch/dev":
		s.events(w, r)
		return
	case r.URL.Path == browserLogsPath:
		s.browser.serveHTTP(w, r)
		return
	case r.URL.Path == "/_fletch/dev.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, devScript)
		return
	case s.assetsProxy != nil && strings.HasPrefix(r.URL.Path, "/assets/"):
		if s.serveDevAsset(w, r) {
			return
		}
	case strings.HasPrefix(path.Clean("/"+r.URL.Path)+"/", "/_fletch/ax/"):
		// Runtime tools go through the dev socket only; a page must not reach
		// the app's query tool through the proxy.
		http.NotFound(w, r)
		return
	}
	p, diags := s.acquire(r.Context())
	if p == nil {
		if r.Context().Err() != nil {
			return
		}
		s.overlay(w, r, http.StatusInternalServerError, diags)
		return
	}
	defer p.release()
	p.proxy.ServeHTTP(w, r)
}

// serveDevAsset answers from the dev asset pipeline and reports whether it
// did. A 404 from the pipeline is not an answer: the app may serve the
// path itself, such as a fingerprinted file under public/dist, so the
// request falls through to the app.
func (s *devServer) serveDevAsset(w http.ResponseWriter, r *http.Request) bool {
	orig := w.Header().Clone()
	mw := &missWriter{ResponseWriter: w}
	s.assetsProxy.ServeHTTP(mw, r)
	if !mw.missed {
		return true
	}
	h := w.Header()
	for k := range h {
		delete(h, k)
	}
	for k, v := range orig {
		h[k] = v
	}
	return false
}

// missWriter drops a 404 and its body so the caller can try another
// handler.
type missWriter struct {
	http.ResponseWriter
	missed bool
}

func (m *missWriter) WriteHeader(code int) {
	if code == http.StatusNotFound {
		m.missed = true
		return
	}
	m.ResponseWriter.WriteHeader(code)
}

func (m *missWriter) Write(b []byte) (int, error) {
	if m.missed {
		return len(b), nil
	}
	return m.ResponseWriter.Write(b)
}

func (m *missWriter) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok && !m.missed {
		f.Flush()
	}
}

// events is the server-sent event stream browsers listen to.
func (s *devServer) events(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)
	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if _, err := io.WriteString(w, ": fletch dev\n\n"); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		var err error
		select {
		case e := <-ch:
			b, _ := json.Marshal(e)
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, b)
		case <-ping.C:
			_, err = io.WriteString(w, ": ping\n\n")
		case <-r.Context().Done():
			return
		}
		if err == nil {
			err = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

//go:embed devclient.js
var devScript string

const devScriptTag = `<script src="/_fletch/dev.js" defer></script>`

// injectDevScript adds the dev client to HTML pages and applies the
// template text rewrites of the process that answered.
func injectDevScript(resp *http.Response, rewrites []htmlPatch) error {
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") || resp.Header.Get("Content-Encoding") != "" || resp.Request.Method == http.MethodHead {
		return nil
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		resp.Body.Close()
		return err
	}
	if len(body) > limit {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		return nil
	}
	resp.Body.Close()
	out := addScript(applyHTMLPatches(body, rewrites))
	setBody(resp, out)
	return nil
}

func addScript(body []byte) []byte {
	i := bytes.LastIndex(bytes.ToLower(body), []byte("</body>"))
	if i < 0 {
		return append(body, devScriptTag...)
	}
	out := make([]byte, 0, len(body)+len(devScriptTag))
	out = append(out, body[:i]...)
	out = append(out, devScriptTag...)
	return append(out, body[i:]...)
}

var overlayTmpl = template.Must(template.New("overlay").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Build error · fletch dev</title>
<style>
body{margin:0;font:15px/1.5 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;background:#1b1d23;color:#e6e6e6}
main{max-width:960px;margin:0 auto;padding:32px 24px}
h1{font-size:18px;color:#ff8a80;margin:0 0 24px}
article{border-left:3px solid #ff8a80;padding:4px 0 4px 16px;margin:0 0 24px}
article.warning{border-color:#ffd180}
.pos{color:#9fa8da}.code{color:#ffd180}.hint{color:#a5d6a7;margin-top:4px}
pre{white-space:pre-wrap;margin:6px 0 0}
</style></head>
<body><main><h1>fletch dev: the app needs a fix</h1>
{{range .}}<article class="{{.Severity}}"><div><span class="pos">{{if .File}}{{.File}}:{{.Line}}:{{.Col}}{{else}}fletch dev{{end}}</span> <span class="code">{{.Code}}</span></div>
<pre>{{.Message}}</pre>{{if .Hint}}<div class="hint">{{.Hint}}</div>{{end}}</article>
{{end}}<p>This page reloads when a build succeeds.</p></main>
` + devScriptTag + `</body></html>`))

// overlay answers with the diagnostics: an HTML page for browsers, JSON
// for everything else.
func (s *devServer) overlay(w http.ResponseWriter, r *http.Request, status int, diags []ax.Diagnostic) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = overlayTmpl.Execute(w, diags)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeOverlayJSON(w, "build_failed", diags)
}

func writeOverlayJSON(w io.Writer, kind string, diags []ax.Diagnostic) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"error": kind, "diagnostics": diags})
}

// liveErrorHeader is set by a Live page (live.DevErrorHeader) when its Mount
// failed in a fletch dev app; the body is the error text.
const liveErrorHeader = "X-Fletch-Live-Error"

// liveErrorOverlay replaces a Live page's bare 500 with the overlay, so the
// Mount error shows in the browser as well as in the app log.
func (s *devServer) liveErrorOverlay(resp *http.Response) error {
	msg, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err != nil {
		return err
	}
	diags := []ax.Diagnostic{devDiag("W5001", "Live Mount failed: "+strings.TrimSpace(string(msg)),
		"Mount returned this error; fix it and save, the page reloads. Return &live.StatusError{Code: 404} to answer a status instead.")}
	var out bytes.Buffer
	ct := "application/json"
	if strings.Contains(resp.Request.Header.Get("Accept"), "text/html") {
		ct = "text/html; charset=utf-8"
		_ = overlayTmpl.Execute(&out, diags)
	} else {
		writeOverlayJSON(&out, "live_mount_failed", diags)
	}
	resp.Header.Del(liveErrorHeader)
	resp.Header.Set("Content-Type", ct)
	resp.Header.Set("Cache-Control", "no-store")
	setBody(resp, out.Bytes())
	return nil
}

// setBody replaces a fully read upstream body with b. The upstream's
// chunked framing and trailers belong to the old body: the new one is sent
// with a Content-Length and no trailers.
func setBody(resp *http.Response, b []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	resp.TransferEncoding = nil
	resp.Trailer = nil
	resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
}

// prefixWriter writes each line of output to w with a prefix.
func prefixWriter(w io.Writer, prefix string) io.Writer {
	return &linePrefixer{w: w, prefix: prefix}
}

type linePrefixer struct {
	mu     sync.Mutex
	w      io.Writer
	prefix string
	part   []byte
}

func (l *linePrefixer) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part = append(l.part, b...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			return len(b), nil
		}
		fmt.Fprintf(l.w, "%s%s\n", l.prefix, l.part[:i])
		l.part = l.part[i+1:]
	}
}

// appRuntimeTools are the runtime tools the app itself answers at
// /_fletch/ax/<tool>; logs, browser_logs, and last_error are answered
// here. schema (live:true) and db_connections reach it through the static
// tools of the same name.
var appRuntimeTools = []string{"live_state", "query", "jobs", "schema", "db_connections"}

// axHandler serves the runtime AX endpoint on the dev socket.
func (s *devServer) axHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		st := map[string]any{"app": "", "build_ok": s.buildDiags == nil, "assets_ok": s.assetDiags == nil}
		if s.cur != nil {
			st["app"] = s.cur.addr
		}
		s.mu.Unlock()
		writeAX(w, http.StatusOK, st)
	})
	mux.HandleFunc("POST /tools/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		args, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeAXError(w, http.StatusBadRequest, &ax.ToolError{Code: "bad_arguments", Message: err.Error()})
			return
		}
		if len(bytes.TrimSpace(args)) == 0 {
			args = []byte("{}")
		}
		switch {
		case name == "logs":
			var a struct {
				N        int    `json:"n"`
				Contains string `json:"contains"`
				Level    string `json:"level"`
				Since    string `json:"since"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				writeAXError(w, http.StatusBadRequest, &ax.ToolError{Code: "bad_arguments", Message: err.Error()})
				return
			}
			f, terr := newLogFilter(a.Level, a.Since, time.Now())
			if terr != nil {
				writeAXError(w, http.StatusBadRequest, terr)
				return
			}
			f.contains = a.Contains
			if a.N <= 0 || a.N > s.logs.max {
				a.N = 100
			}
			writeAX(w, http.StatusOK, map[string][]string{"lines": s.logs.filter(a.N, f)})
		case name == "browser_logs":
			var a struct {
				N     int    `json:"n"`
				Level string `json:"level"`
				Since string `json:"since"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				writeAXError(w, http.StatusBadRequest, &ax.ToolError{Code: "bad_arguments", Message: err.Error()})
				return
			}
			f, terr := newLogFilter(a.Level, a.Since, time.Now())
			if terr != nil {
				writeAXError(w, http.StatusBadRequest, terr)
				return
			}
			if a.N <= 0 {
				a.N = 100
			}
			a.N = min(a.N, browserLogMax)
			writeAX(w, http.StatusOK, map[string][]browserLog{"entries": s.browser.filter(a.N, f)})
		case name == "last_error":
			s.mu.Lock()
			last := s.lastErr
			s.mu.Unlock()
			writeAX(w, http.StatusOK, last)
		case slices.Contains(appRuntimeTools, name):
			s.forwardTool(w, r, name, args)
		default:
			writeAXError(w, http.StatusNotFound, &ax.ToolError{Code: "unknown_tool", Message: name + " is not a runtime tool", Hint: "static tools run in fletch mcp or fletch inspect"})
		}
	})
	return mux
}

// forwardTool passes a runtime tool call to the app's own AX endpoint.
func (s *devServer) forwardTool(w http.ResponseWriter, r *http.Request, name string, args []byte) {
	s.mu.Lock()
	p := s.cur
	s.mu.Unlock()
	if p == nil {
		writeAXError(w, http.StatusServiceUnavailable, &ax.ToolError{Code: "app_not_running", Message: "the dev app is not running", Hint: "fix the build error (see last_error) and save"})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+p.addr+"/_fletch/ax/"+name, bytes.NewReader(args))
	if err != nil {
		writeAXError(w, http.StatusInternalServerError, &ax.ToolError{Code: "dev_error", Message: err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeAXError(w, http.StatusBadGateway, &ax.ToolError{Code: "app_not_running", Message: "the dev app did not answer: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		writeAXError(w, http.StatusNotImplemented, &ax.ToolError{
			Code:    "unsupported",
			Message: "the app does not serve the " + name + " tool",
			Hint:    "the app answers runtime tools at POST /_fletch/ax/" + name + " when built with the fletchdev tag",
		})
	case resp.StatusCode != http.StatusOK:
		var e struct {
			Error *ax.ToolError `json:"error"`
		}
		if json.Unmarshal(body, &e) != nil || e.Error == nil {
			e.Error = &ax.ToolError{Code: "app_error", Message: fmt.Sprintf("the app answered %s", resp.Status)}
		}
		writeAXError(w, resp.StatusCode, e.Error)
	default:
		if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "application/json" || !json.Valid(body) {
			writeAXError(w, http.StatusBadGateway, &ax.ToolError{
				Code:    "app_bad_response",
				Message: fmt.Sprintf("the app answered the %s tool with %q, not JSON; a catch-all route may have caught it", name, resp.Header.Get("Content-Type")),
				Hint:    "build the app with the fletchdev tag (fletch dev does) so fletch.New mounts POST /_fletch/ax/" + name,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

func writeAX(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeAXError(w http.ResponseWriter, status int, e *ax.ToolError) {
	writeAX(w, status, map[string]*ax.ToolError{"error": e})
}
