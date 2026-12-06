package fletch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fletch.page/cache"
	"fletch.page/data"
	"fletch.page/mail"
	"fletch.page/quiver"
)

// spanRingSize is how many watcher entries the dashboard keeps.
const spanRingSize = 2000

// defaultSlowQuery is the slow-query threshold when DevDashboard sets none.
const defaultSlowQuery = 100 * time.Millisecond

// Span kinds: what a request did besides its SQL, logs, and dumps.
const (
	spanHTTP   = "http"
	spanCache  = "cache"
	spanRender = "render"
	spanJob    = "job"
	spanMail   = "mail"
	spanGate   = "gate"
)

// devSpan is one thing a watcher saw: an outbound HTTP call, a cache
// operation, a page render, a queued job, a captured mail, or an RBAC
// decision. RequestID ties it to the request that caused it.
type devSpan struct {
	ID         int64             `json:"id"`
	Time       time.Time         `json:"time"`
	RequestID  string            `json:"request_id,omitempty"`
	Kind       string            `json:"kind"`
	Label      string            `json:"label"`
	Status     string            `json:"status,omitempty"`
	DurationMS float64           `json:"duration_ms"`
	Error      string            `json:"error,omitempty"`
	Detail     map[string]string `json:"detail,omitempty"`
}

// recordSpan stores s, tied to ctx's request, while a dashboard runs.
func recordSpan(ctx context.Context, s devSpan) {
	if !devHub.isActive() {
		return
	}
	if ctx != nil {
		s.RequestID = RequestIDFrom(ctx)
	}
	e := devHub.spans.add(func(id int64) devSpan {
		s.ID = id
		return s
	})
	devHub.events.publish("span", e)
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// ObserveTransport wraps rt, or http.DefaultTransport when rt is nil, so
// every outbound request shows in the dev dashboard's request timeline,
// tied to the request whose context it carries. The time is to the
// response headers. Query values that carry credentials are redacted. It
// does nothing extra unless a dev dashboard is running.
func ObserveTransport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	return devTransport{next: rt}
}

// WrapHTTPClient returns a copy of c, or of http.DefaultClient when c is
// nil, whose transport is ObserveTransport of c's.
func WrapHTTPClient(c *http.Client) *http.Client {
	if c == nil {
		c = http.DefaultClient
	}
	out := *c
	out.Transport = ObserveTransport(c.Transport)
	return &out
}

type devTransport struct{ next http.RoundTripper }

func (t devTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !devHub.isActive() {
		return t.next.RoundTrip(r)
	}
	start := time.Now()
	res, err := t.next.RoundTrip(r)
	u := *r.URL
	u.User = nil
	u.RawQuery = url.Values(redactQuery(r.URL.Query())).Encode()
	s := devSpan{Time: start, Kind: spanHTTP, Label: r.Method + " " + u.String(), DurationMS: millis(time.Since(start))}
	if err != nil {
		s.Status, s.Error = "error", err.Error()
	} else {
		s.Status = strconv.Itoa(res.StatusCode)
	}
	recordSpan(r.Context(), s)
	return res, err
}

// ObserveCache wraps c so its gets (hit or miss), sets, and deletes show
// in the dev dashboard, tied to the request whose context they carry. The
// wrapper keeps cache.Appender when c has it. The app's default cache is
// already observed; wrap one given to WithCache to see it too. It does
// nothing extra unless a dev dashboard is running.
func ObserveCache(c cache.Cache) cache.Cache {
	if a, ok := c.(cache.Appender); ok {
		return observedAppendCache{observedCache{c}, a}
	}
	return observedCache{c}
}

type observedCache struct{ next cache.Cache }

func cacheSpan(ctx context.Context, op, key, status string, start time.Time, err error) {
	if !devHub.isActive() {
		return
	}
	s := devSpan{Time: start, Kind: spanCache, Label: op + " " + key, Status: status, DurationMS: millis(time.Since(start))}
	if err != nil {
		s.Status, s.Error = "error", err.Error()
	}
	recordSpan(ctx, s)
}

func hitOrMiss(ok bool) string {
	if ok {
		return "hit"
	}
	return "miss"
}

func (c observedCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	start := time.Now()
	v, ok, err := c.next.Get(ctx, key)
	cacheSpan(ctx, "get", key, hitOrMiss(ok), start, err)
	return v, ok, err
}

func (c observedCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	start := time.Now()
	err := c.next.Set(ctx, key, val, ttl)
	cacheSpan(ctx, "set", key, "set", start, err)
	return err
}

func (c observedCache) Delete(ctx context.Context, key string) error {
	start := time.Now()
	err := c.next.Delete(ctx, key)
	cacheSpan(ctx, "delete", key, "delete", start, err)
	return err
}

func (c observedCache) Describe() cache.Description { return c.next.Describe() }

// Close closes the wrapped cache when it has a Close method.
func (c observedCache) Close() error {
	switch x := c.next.(type) {
	case interface{ Close() error }:
		return x.Close()
	case interface{ Close() }:
		x.Close()
	}
	return nil
}

type observedAppendCache struct {
	observedCache
	app cache.Appender
}

func (c observedAppendCache) AppendGet(ctx context.Context, dst []byte, key string) ([]byte, bool, error) {
	start := time.Now()
	out, ok, err := c.app.AppendGet(ctx, dst, key)
	cacheSpan(ctx, "get", key, hitOrMiss(ok), start, err)
	return out, ok, err
}

// renderSpan is the router's render observer: page render times in the
// request timeline.
func renderSpan(ctx context.Context, page string, d time.Duration, err error) {
	if !devHub.isActive() {
		return
	}
	s := devSpan{Time: time.Now().Add(-d), Kind: spanRender, Label: page, Status: "ok", DurationMS: millis(d)}
	if err != nil {
		s.Status, s.Error = "error", err.Error()
	}
	recordSpan(ctx, s)
}

// DecisionObserver sees access decisions. auth/rbac's Policy.Observe takes
// it: policy.Observe(app.GateObserver()).
type DecisionObserver interface {
	ObserveDecision(ctx context.Context, subject, action, resource string, allowed bool, reason string)
}

// GateObserver returns a DecisionObserver that logs every decision in the
// dev dashboard, tied to its request, while one is running.
func (a *App) GateObserver() DecisionObserver { return devGateObserver{} }

type devGateObserver struct{}

func (devGateObserver) ObserveDecision(ctx context.Context, subject, action, resource string, allowed bool, reason string) {
	status := "deny"
	if allowed {
		status = "allow"
	}
	detail := map[string]string{"subject": subject, "action": action}
	if resource != "" {
		detail["resource"] = resource
	}
	if reason != "" {
		detail["reason"] = reason
	}
	recordSpan(ctx, devSpan{Time: time.Now(), Kind: spanGate, Label: action, Status: status, Detail: detail})
}

// JobObserver returns a quiver.Observer that shows enqueued jobs in the
// dev dashboard's request timeline and keeps the run history of
// schedules, for a queue the app does not build itself (pass it with
// quiver.WithObserver). The app's default queue already has it.
func (a *App) JobObserver() quiver.Observer { return devJobObserver{} }

// devJobObserver records enqueues and schedule runs, then calls next.
type devJobObserver struct{ next quiver.Observer }

func (o devJobObserver) StartEnqueue(ctx context.Context, kind string) (context.Context, string, func(error)) {
	trace, end := "", func(error) {}
	if o.next != nil {
		ctx, trace, end = o.next.StartEnqueue(ctx, kind)
	}
	if !devHub.isActive() {
		return ctx, trace, end
	}
	start := time.Now()
	return ctx, trace, func(err error) {
		end(err)
		s := devSpan{Time: start, Kind: spanJob, Label: kind, Status: "queued", DurationMS: millis(time.Since(start))}
		if err != nil {
			s.Status, s.Error = "error", err.Error()
		}
		recordSpan(ctx, s)
	}
}

func (o devJobObserver) StartJob(ctx context.Context, job *quiver.RawJob) (context.Context, func(error)) {
	end := func(error) {}
	if o.next != nil {
		ctx, end = o.next.StartJob(ctx, job)
	}
	name := job.Meta[quiver.ScheduleMetaKey]
	if name == "" || !devHub.isActive() {
		return ctx, end
	}
	start := time.Now()
	return ctx, func(err error) {
		end(err)
		run := scheduleRun{Name: name, Kind: job.Kind, JobID: job.ID, Attempt: job.Attempt, Time: start, DurationMS: millis(time.Since(start)), Status: "ok"}
		if err != nil {
			run.Status, run.Error = "error", err.Error()
		}
		devHub.scheduleRuns.add(func(id int64) scheduleRun {
			run.ID = id
			return run
		})
		devHub.events.publish("schedule_run", run)
	}
}

// scheduleRunRingSize is how many schedule runs the dashboard keeps.
const scheduleRunRingSize = 500

// scheduleRun is one delivery of a job a quiver schedule enqueued.
type scheduleRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	JobID      string    `json:"job_id"`
	Attempt    int       `json:"attempt"`
	Time       time.Time `json:"time"`
	DurationMS float64   `json:"duration_ms"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
}

// observeOutbox ties every message the dev outbox records to its request.
func observeOutbox(m mail.Mailer) func() {
	o, ok := m.(*mail.OutboxMailer)
	if !ok {
		return func() {}
	}
	return o.OnSend(func(ctx context.Context, e mail.OutboxEntry) {
		recordSpan(ctx, devSpan{Time: e.SentAt, Kind: spanMail, Label: e.Subject, Status: "captured",
			Detail: map[string]string{"id": e.ID, "to": strings.Join(e.To, ", ")}})
	})
}

// --- exceptions --------------------------------------------------------

// exceptionLimit is how many exception groups the dashboard keeps.
const exceptionLimit = 200

// exceptionRequestIDs is how many request IDs a group remembers.
const exceptionRequestIDs = 20

// stackFrame is one frame of a stack trace. App marks frames of the app's
// own module, as opposed to Fletch and the standard library.
type stackFrame struct {
	Func string `json:"func"`
	File string `json:"file"`
	Line int    `json:"line"`
	App  bool   `json:"app"`
}

// exceptionGroup is every panic or server error with one fingerprint: the
// error type and the top frame of the app's own code.
type exceptionGroup struct {
	Fingerprint string       `json:"fingerprint"`
	Source      string       `json:"source"`
	Type        string       `json:"type"`
	Message     string       `json:"message"`
	Location    string       `json:"location,omitempty"`
	Count       int          `json:"count"`
	FirstSeen   time.Time    `json:"first_seen"`
	LastSeen    time.Time    `json:"last_seen"`
	RequestIDs  []string     `json:"request_ids,omitempty"`
	Frames      []stackFrame `json:"frames,omitempty"`
}

type exceptionBook struct {
	mu     sync.Mutex
	groups map[string]*exceptionGroup
}

func (b *exceptionBook) record(source, typ, msg, requestID string, frames []stackFrame, at time.Time) exceptionGroup {
	loc := ""
	for _, f := range frames {
		if f.App {
			loc = f.Func + " " + baseFile(f.File) + ":" + strconv.Itoa(f.Line)
			break
		}
	}
	key := typ + "\x00" + loc
	if loc == "" {
		key += "\x00" + normalizeMessage(msg)
	}
	sum := sha256.Sum256([]byte(source + "\x00" + key))
	fp := hex.EncodeToString(sum[:6])
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.groups == nil {
		b.groups = map[string]*exceptionGroup{}
	}
	g := b.groups[fp]
	if g == nil {
		if len(b.groups) >= exceptionLimit {
			b.evictOldestLocked()
		}
		g = &exceptionGroup{Fingerprint: fp, Source: source, Type: typ, Location: loc, FirstSeen: at}
		b.groups[fp] = g
	}
	g.Count++
	g.Message, g.LastSeen = msg, at
	if len(frames) > 0 {
		g.Frames = frames
	}
	if requestID != "" && !slices.Contains(g.RequestIDs, requestID) {
		g.RequestIDs = append(g.RequestIDs, requestID)
		if len(g.RequestIDs) > exceptionRequestIDs {
			g.RequestIDs = g.RequestIDs[1:]
		}
	}
	out := *g
	out.RequestIDs = slices.Clone(g.RequestIDs)
	return out
}

func (b *exceptionBook) evictOldestLocked() {
	var oldest *exceptionGroup
	for _, g := range b.groups {
		if oldest == nil || g.LastSeen.Before(oldest.LastSeen) {
			oldest = g
		}
	}
	delete(b.groups, oldest.Fingerprint)
}

// list returns the groups, most recently seen first.
func (b *exceptionBook) list() []exceptionGroup {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]exceptionGroup, 0, len(b.groups))
	for _, g := range b.groups {
		c := *g
		c.RequestIDs = slices.Clone(g.RequestIDs)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

func (b *exceptionBook) forRequest(requestID string) *exceptionGroup {
	if requestID == "" {
		return nil
	}
	for _, g := range b.list() {
		if slices.Contains(g.RequestIDs, requestID) {
			return &g
		}
	}
	return nil
}

func (b *exceptionBook) clear() {
	b.mu.Lock()
	b.groups = nil
	b.mu.Unlock()
}

// recordPanic groups a panic the dev request log saw.
func recordPanic(pt *panicTrace, requestID string, at time.Time) {
	if !devHub.isActive() || pt.value == "" {
		return
	}
	typ := cmpOr(pt.typ, "panic")
	g := devHub.exceptions.record("panic", typ, pt.value, requestID, parseStack(pt.stack, mainModule()), at)
	devHub.events.publish("exception", g)
}

// recordServerError groups an error a handler returned with a 5xx status.
func recordServerError(ctx context.Context, err error) {
	if !devHub.isActive() || err == nil {
		return
	}
	typ := fmt.Sprintf("%T", innermost(err))
	g := devHub.exceptions.record("error", typ, err.Error(), RequestIDFrom(ctx), nil, time.Now())
	devHub.events.publish("exception", g)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// innermost is the deepest error in err's Unwrap chain.
func innermost(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// normalizeMessage replaces digit runs, so "user 42 not found" and
// "user 7 not found" group together.
func normalizeMessage(s string) string {
	var b strings.Builder
	digits := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			if !digits {
				b.WriteByte('#')
			}
			digits = true
			continue
		}
		digits = false
		b.WriteRune(r)
	}
	return b.String()
}

var mainModulePath = sync.OnceValue(func() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Path
	}
	return ""
})

func mainModule() string { return mainModulePath() }

// parseStack reads a debug.Stack trace into frames, dropping the frames of
// the panic machinery above the panic itself. A frame is App when its
// package is in module (the app's main module), or, when module is unknown
// or is Fletch itself, when it is neither Fletch nor the standard library.
func parseStack(stack, module string) []stackFrame {
	lines := strings.Split(strings.TrimSpace(stack), "\n")
	var frames []stackFrame
	for i := 1; i+1 < len(lines); i += 2 {
		fn := strings.TrimSpace(lines[i])
		if p := strings.LastIndexByte(fn, '('); p > 0 {
			fn = fn[:p]
		}
		loc := strings.TrimSpace(lines[i+1])
		if sp := strings.IndexByte(loc, ' '); sp > 0 {
			loc = loc[:sp]
		}
		file, line := loc, 0
		if c := strings.LastIndexByte(loc, ':'); c > 0 {
			file = loc[:c]
			line, _ = strconv.Atoi(loc[c+1:])
		}
		frames = append(frames, stackFrame{Func: fn, File: file, Line: line, App: appFrame(fn, module)})
	}
	for i, f := range frames {
		if f.Func == "panic" || f.Func == "runtime.gopanic" {
			return frames[i+1:]
		}
	}
	return frames
}

func appFrame(fn, module string) bool {
	pkg := funcPackage(fn)
	if pkg == "main" {
		return true
	}
	if module != "" && module != fletchModule && module != "command-line-arguments" {
		return pkg == module || strings.HasPrefix(pkg, module+"/")
	}
	first, _, _ := strings.Cut(pkg, "/")
	return strings.Contains(first, ".") && pkg != fletchModule && !strings.HasPrefix(pkg, fletchModule+"/") && !strings.HasPrefix(pkg, "github.com/fletchhq/")
}

// fletchModule is the Fletch module path. Ecosystem modules sit under it
// too, and under github.com/fletchhq before v0.5.0.
const fletchModule = "fletch.page"

// funcPackage is the import path of a function name such as
// "github.com/a/b.(*T).M" or "net/http.(*conn).serve".
func funcPackage(fn string) string {
	slash := strings.LastIndexByte(fn, '/')
	dot := strings.IndexByte(fn[slash+1:], '.')
	if dot >= 0 {
		fn = fn[:slash+1+dot]
	}
	return strings.ReplaceAll(fn, "%2e", ".")
}

func baseFile(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (d *dashboard) exceptions(w http.ResponseWriter, _ *http.Request) {
	writeDashJSON(w, http.StatusOK, map[string]any{"groups": devHub.exceptions.list(), "capacity": exceptionLimit})
}

// --- query insights ------------------------------------------------------

// slowQueryNS is the slow-query threshold of the running dashboard.
var slowQueryNS atomic.Int64

func slowQueryMS() float64 {
	ns := slowQueryNS.Load()
	if ns <= 0 {
		ns = int64(defaultSlowQuery)
	}
	return float64(ns) / 1e6
}

// queryShape is sql with its literals and placeholders replaced by "?" and
// its spaces collapsed, so statements that differ only in values match: the
// N+1 detector groups by it.
func queryShape(sql string) string {
	var b strings.Builder
	space := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case c == '\'':
			j := i + 1
			for j < len(sql) {
				if sql[j] == '\'' {
					if j+1 < len(sql) && sql[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j
			b.WriteByte('?')
		case c == '$' && i+1 < len(sql) && isDigit(sql[i+1]):
			for i+1 < len(sql) && isDigit(sql[i+1]) {
				i++
			}
			b.WriteByte('?')
		case isDigit(c) && (i == 0 || !isIdent(sql[i-1])):
			for i+1 < len(sql) && (isDigit(sql[i+1]) || sql[i+1] == '.') {
				i++
			}
			b.WriteByte('?')
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		default:
			b.WriteByte(c)
		}
		space = false
	}
	shape := strings.TrimSpace(b.String())
	for {
		next := strings.ReplaceAll(strings.ReplaceAll(shape, "?, ?", "?"), "?,?", "?")
		if next == shape {
			return shape
		}
		shape = next
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdent(c byte) bool {
	return c == '_' || isDigit(c) || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// queryGroup is the statements of one shape: within a request, a count
// above one is a duplicate, the usual sign of an N+1 loop.
type queryGroup struct {
	Shape     string  `json:"shape"`
	SQL       string  `json:"sql"`
	Count     int     `json:"count"`
	TotalMS   float64 `json:"total_ms"`
	MaxMS     float64 `json:"max_ms"`
	Caller    string  `json:"caller,omitempty"`
	Duplicate bool    `json:"duplicate"`
	QueryIDs  []int64 `json:"query_ids"`
}

func groupQueries(qs []devQuery) []queryGroup {
	byShape := map[string]*queryGroup{}
	var order []string
	for _, q := range qs {
		g := byShape[q.Shape]
		if g == nil {
			g = &queryGroup{Shape: q.Shape, SQL: q.SQL, Caller: q.Caller}
			byShape[q.Shape] = g
			order = append(order, q.Shape)
		}
		g.Count++
		g.TotalMS += q.DurationMS
		g.MaxMS = max(g.MaxMS, q.DurationMS)
		g.QueryIDs = append(g.QueryIDs, q.ID)
	}
	out := make([]queryGroup, 0, len(order))
	for _, s := range order {
		g := byShape[s]
		g.Duplicate = g.Count > 1
		out = append(out, *g)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].TotalMS > out[j].TotalMS
	})
	return out
}

// nPlusOne is one request that ran a statement shape more than once.
type nPlusOne struct {
	RequestID string     `json:"request_id"`
	Group     queryGroup `json:"group"`
}

// queryInsights is GET /api/query-insights: the slow-query threshold, the
// slowest recent statements, and the repeated shapes per request.
func (d *dashboard) queryInsights(w http.ResponseWriter, _ *http.Request) {
	qs := devQueries.list()
	threshold := slowQueryMS()
	slow := []devQuery{}
	byReq := map[string][]devQuery{}
	var reqOrder []string
	for _, q := range qs {
		if q.DurationMS >= threshold {
			slow = append(slow, q)
		}
		if q.RequestID == "" {
			continue
		}
		if _, ok := byReq[q.RequestID]; !ok {
			reqOrder = append(reqOrder, q.RequestID)
		}
		byReq[q.RequestID] = append(byReq[q.RequestID], q)
	}
	sort.SliceStable(slow, func(i, j int) bool { return slow[i].DurationMS > slow[j].DurationMS })
	slowest := slices.Clone(qs)
	sort.SliceStable(slowest, func(i, j int) bool { return slowest[i].DurationMS > slowest[j].DurationMS })
	if len(slowest) > 10 {
		slowest = slowest[:10]
	}
	dups := []nPlusOne{}
	for _, id := range reqOrder {
		for _, g := range groupQueries(byReq[id]) {
			if g.Duplicate {
				dups = append(dups, nPlusOne{RequestID: id, Group: g})
			}
		}
	}
	writeDashJSON(w, http.StatusOK, map[string]any{
		"slow_ms":    threshold,
		"total":      len(qs),
		"slow":       slow,
		"slowest":    slowest,
		"duplicates": dups,
	})
}

// --- request detail ------------------------------------------------------

// countRequestQueries counts the recorded statements of a request.
func countRequestQueries(requestID string) int {
	if requestID == "" || !devHub.isActive() {
		return 0
	}
	n := 0
	for _, q := range devQueries.list() {
		if q.RequestID == requestID {
			n++
		}
	}
	return n
}

// timelineItem is one entry of a request's timeline, at an offset from the
// request's start.
type timelineItem struct {
	Kind       string            `json:"kind"`
	Label      string            `json:"label"`
	OffsetMS   float64           `json:"offset_ms"`
	DurationMS float64           `json:"duration_ms"`
	Status     string            `json:"status,omitempty"`
	Error      string            `json:"error,omitempty"`
	Ref        int64             `json:"ref,omitempty"`
	Detail     map[string]string `json:"detail,omitempty"`
}

// handlerBreakdown splits a request's time between its statements,
// outbound calls, renders, and everything else.
type handlerBreakdown struct {
	TotalMS  float64 `json:"total_ms"`
	Queries  int     `json:"queries"`
	QueryMS  float64 `json:"query_ms"`
	HTTPMS   float64 `json:"http_ms"`
	RenderMS float64 `json:"render_ms"`
	OtherMS  float64 `json:"other_ms"`
}

// requestDetail is a request with everything the watchers tied to it.
type requestDetail struct {
	devRequest
	Timeline    []timelineItem   `json:"timeline"`
	Breakdown   handlerBreakdown `json:"breakdown"`
	Queries     []devQuery       `json:"queries"`
	QueryGroups []queryGroup     `json:"query_groups"`
	Logs        []devLog         `json:"logs"`
	Dumps       []devDump        `json:"dumps"`
	Spans       []devSpan        `json:"spans"`
	Exception   *exceptionGroup  `json:"exception,omitempty"`
	Frames      []stackFrame     `json:"frames,omitempty"`
	SlowMS      float64          `json:"slow_ms"`
}

func filterByRequest[T any](items []T, id string, reqID func(T) string) []T {
	out := []T{}
	if id == "" {
		return out
	}
	for _, it := range items {
		if reqID(it) == id {
			out = append(out, it)
		}
	}
	slices.Reverse(out)
	return out
}

func buildRequestDetail(e devRequest) requestDetail {
	rd := requestDetail{devRequest: e, SlowMS: slowQueryMS()}
	id := e.RequestID
	rd.Queries = filterByRequest(devQueries.list(), id, func(q devQuery) string { return q.RequestID })
	rd.Logs = filterByRequest(devHub.logs.list(), id, func(l devLog) string { return l.RequestID })
	rd.Dumps = filterByRequest(devHub.dumps.list(), id, func(d devDump) string { return d.RequestID })
	rd.Spans = filterByRequest(devHub.spans.list(), id, func(s devSpan) string { return s.RequestID })
	rd.QueryGroups = groupQueries(rd.Queries)
	rd.Exception = devHub.exceptions.forRequest(id)
	if e.Stack != "" {
		rd.Frames = parseStack(e.Stack, mainModule())
	}
	off := func(t time.Time) float64 { return max(0, millis(t.Sub(e.Time))) }
	tl := []timelineItem{}
	b := handlerBreakdown{TotalMS: e.DurationMS, Queries: len(rd.Queries)}
	for _, q := range rd.Queries {
		status := "ok"
		if q.Error != "" {
			status = "error"
		} else if q.DurationMS >= rd.SlowMS {
			status = "slow"
		}
		tl = append(tl, timelineItem{Kind: "query", Label: q.SQL, OffsetMS: off(q.Time), DurationMS: q.DurationMS, Status: status, Error: q.Error, Ref: q.ID})
		b.QueryMS += q.DurationMS
	}
	for _, s := range rd.Spans {
		tl = append(tl, timelineItem{Kind: s.Kind, Label: s.Label, OffsetMS: off(s.Time), DurationMS: s.DurationMS, Status: s.Status, Error: s.Error, Ref: s.ID, Detail: s.Detail})
		switch s.Kind {
		case spanHTTP:
			b.HTTPMS += s.DurationMS
		case spanRender:
			b.RenderMS += s.DurationMS
		}
	}
	for _, l := range rd.Logs {
		tl = append(tl, timelineItem{Kind: "log", Label: l.Message, OffsetMS: off(l.Time), Status: strings.ToLower(l.Level), Ref: l.ID})
	}
	for _, dm := range rd.Dumps {
		tl = append(tl, timelineItem{Kind: "dump", Label: baseFile(dm.File) + ":" + strconv.Itoa(dm.Line), OffsetMS: off(dm.Time), Ref: dm.ID})
	}
	sort.SliceStable(tl, func(i, j int) bool { return tl[i].OffsetMS < tl[j].OffsetMS })
	rd.Timeline = tl
	b.OtherMS = max(0, b.TotalMS-b.QueryMS-b.HTTPMS-b.RenderMS)
	rd.Breakdown = b
	return rd
}

// --- EXPLAIN -------------------------------------------------------------

// explainable reports why sql may not be explained: EXPLAIN runs only one
// plain SELECT or WITH statement that writes nothing.
func explainable(sql string) error {
	words, statements := sqlWords(sql)
	if statements > 1 {
		return errors.New("explain takes one statement")
	}
	if len(words) == 0 || words[0] != "select" && words[0] != "with" {
		return errors.New("explain takes a SELECT or WITH statement only")
	}
	for _, w := range words {
		switch w {
		case "insert", "update", "delete", "merge", "upsert", "replace", "into", "drop", "alter", "create",
			"truncate", "grant", "revoke", "copy", "call", "do", "vacuum", "analyze", "attach", "detach",
			"pragma", "lock", "set", "reindex", "refresh", "execute", "prepare", "listen", "notify":
			return fmt.Errorf("explain refuses a statement that uses %s", strings.ToUpper(w))
		}
	}
	return nil
}

// sqlWords returns the lower-cased keywords and identifiers of sql outside
// strings, quoted names, and comments, and how many statements it holds.
func sqlWords(sql string) (words []string, statements int) {
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	tail := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			flush()
			j := i + 1
			for j < len(sql) && sql[j] != c {
				j++
			}
			i = j
			tail = true
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			flush()
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			flush()
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				i = len(sql)
			} else {
				i += end + 3
			}
		case c == ';':
			flush()
			if tail {
				statements++
			}
			tail = false
		case isIdent(c):
			cur.WriteByte(c)
			tail = true
		default:
			flush()
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				tail = true
			}
		}
	}
	flush()
	if tail {
		statements++
	}
	return words, statements
}

type explainRequest struct {
	ID int64 `json:"id"`
}

// explain is POST /api/queries/explain: the plan of a recorded statement,
// with its recorded arguments as parameters, in a read-only transaction.
// The database's EXPLAIN never runs the statement (no ANALYZE).
func (d *dashboard) explain(w http.ResponseWriter, r *http.Request) {
	var req explainRequest
	if !readDashJSON(w, r, &req) {
		return
	}
	var q *devQuery
	for _, x := range devQueries.list() {
		if x.ID == req.ID {
			q = &x
			break
		}
	}
	if q == nil {
		dashError(w, http.StatusNotFound, "no recorded statement "+strconv.FormatInt(req.ID, 10))
		return
	}
	if err := explainable(q.SQL); err != nil {
		dashError(w, http.StatusBadRequest, err.Error())
		return
	}
	if q.args == nil && len(q.Args) > 0 {
		dashError(w, http.StatusBadRequest, "the statement's arguments were not kept (only strings, numbers, booleans, times, and nulls are), so it cannot be explained")
		return
	}
	db, dialect, ok := d.dbDialect(w)
	if !ok {
		return
	}
	prefix := "EXPLAIN QUERY PLAN "
	if dialect == data.Postgres {
		prefix = "EXPLAIN "
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, prefix+q.SQL, q.args...)
	if err != nil {
		dashError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	plan := []string{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			dashError(w, http.StatusInternalServerError, err.Error())
			return
		}
		plan = append(plan, fmt.Sprint(jsonCell(vals[len(vals)-1])))
	}
	if err := rows.Err(); err != nil {
		dashError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"id": q.ID, "sql": q.SQL, "dialect": dialect, "plan": plan})
}
