package fletch

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// devHub is the dev state that outlives one dashboard and that package
// functions such as Dump reach: the log and dump rings and the events they
// publish. It is active while at least one dashboard runs.
var devHub = &hub{logs: ring[devLog]{size: logRingSize}, dumps: ring[devDump]{size: dumpRingSize},
	spans: ring[devSpan]{size: spanRingSize}, scheduleRuns: ring[scheduleRun]{size: scheduleRunRingSize}}

type hub struct {
	events eventHub
	logs   ring[devLog]
	dumps  ring[devDump]
	// spans, scheduleRuns, and exceptions are the watchers' records.
	spans        ring[devSpan]
	scheduleRuns ring[scheduleRun]
	exceptions   exceptionBook

	mu      sync.Mutex
	active  int
	on      atomic.Bool
	restore func()
}

// activate starts capturing logs for the dashboard; the returned func
// stops it once the last dashboard is gone.
func (h *hub) activate() func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.active++
	if h.active == 1 {
		h.restore = installLogTee(h)
		h.on.Store(true)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.active--
			if h.active == 0 && h.restore != nil {
				h.on.Store(false)
				h.restore()
				h.restore = nil
			}
		})
	}
}

func (h *hub) isActive() bool { return h.on.Load() }

// dashEvent is one server-sent event for every open dashboard.
type dashEvent struct {
	name string
	data any
}

type eventHub struct {
	mu   sync.Mutex
	subs map[chan dashEvent]struct{}
}

func (e *eventHub) publish(name string, data any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for ch := range e.subs {
		select {
		case ch <- dashEvent{name, data}:
		default:
		}
	}
}

func (e *eventHub) subscribe() (chan dashEvent, func()) {
	ch := make(chan dashEvent, 64)
	e.mu.Lock()
	if e.subs == nil {
		e.subs = map[chan dashEvent]struct{}{}
	}
	e.subs[ch] = struct{}{}
	e.mu.Unlock()
	return ch, func() {
		e.mu.Lock()
		delete(e.subs, ch)
		e.mu.Unlock()
	}
}

// ring keeps the latest size entries, each with an increasing ID.
type ring[T any] struct {
	mu   sync.Mutex
	size int
	seq  int64
	buf  []T
}

// add stores the entry that mk builds for the next ID and returns it.
func (r *ring[T]) add(mk func(id int64) T) T {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	e := mk(r.seq)
	if len(r.buf) == r.size {
		r.buf = slices.Delete(r.buf, 0, 1)
	}
	r.buf = append(r.buf, e)
	return e
}

// list returns the entries newest first.
func (r *ring[T]) list() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.buf)
	slices.Reverse(out)
	return out
}

func (r *ring[T]) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.buf)
}

func (r *ring[T]) clear() {
	r.mu.Lock()
	r.buf = nil
	r.mu.Unlock()
}

// logRingSize is how many log records the dashboard keeps.
const logRingSize = 500

// devLog is one slog record in the dashboard.
type devLog struct {
	ID      int64          `json:"id"`
	Time    time.Time      `json:"time"`
	Level   string         `json:"level"`
	Message string         `json:"message"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Source  string         `json:"source,omitempty"`
	// RequestID is the request whose context the record was logged with.
	RequestID string `json:"request_id,omitempty"`
}

// logTee sends every record to next and, at any level, to the hub's ring.
type logTee struct {
	next   slog.Handler
	hub    *hub
	attrs  []slog.Attr
	groups []string
}

func (t *logTee) Enabled(context.Context, slog.Level) bool { return true }

func (t *logTee) Handle(ctx context.Context, r slog.Record) error {
	attrs := map[string]any{}
	prefix := strings.Join(t.groups, ".")
	for _, a := range t.attrs {
		flattenAttr(attrs, "", a)
	}
	r.Attrs(func(a slog.Attr) bool {
		flattenAttr(attrs, prefix, a)
		return true
	})
	if len(attrs) == 0 {
		attrs = nil
	}
	src := ""
	if s := r.Source(); s != nil && s.File != "" {
		src = s.File + ":" + strconv.Itoa(s.Line)
	}
	reqID := ""
	if ctx != nil {
		reqID = RequestIDFrom(ctx)
	}
	e := t.hub.logs.add(func(id int64) devLog {
		return devLog{ID: id, Time: r.Time, Level: r.Level.String(), Message: r.Message, Attrs: attrs, Source: src, RequestID: reqID}
	})
	t.hub.events.publish("log", e)
	if t.next.Enabled(ctx, r.Level) {
		return t.next.Handle(ctx, r)
	}
	return nil
}

func (t *logTee) WithAttrs(as []slog.Attr) slog.Handler {
	c := *t
	c.next = t.next.WithAttrs(as)
	prefix := strings.Join(t.groups, ".")
	c.attrs = slices.Clone(t.attrs)
	for _, a := range as {
		if prefix != "" {
			a = slog.Attr{Key: prefix + "." + a.Key, Value: a.Value}
		}
		c.attrs = append(c.attrs, a)
	}
	return &c
}

func (t *logTee) WithGroup(name string) slog.Handler {
	if name == "" {
		return t
	}
	c := *t
	c.next = t.next.WithGroup(name)
	c.groups = append(slices.Clone(t.groups), name)
	return &c
}

// devLogRedacted replaces the value of a sensitive attribute in the
// dashboard's log ring.
const devLogRedacted = "[redacted]"

var sensitiveLogKeyParts = []string{
	"password", "passwd", "secret", "token", "authorization", "cookie", "credential",
	"api_key", "apikey", "api-key", "private_key", "signature", "session",
	"ssn", "mrn", "dob", "phi", "patient", "diagnosis", "medication",
}

// sensitiveLogKey reports whether an attribute key names a secret or PHI.
func sensitiveLogKey(key string) bool {
	k := strings.ToLower(key)
	for _, part := range sensitiveLogKeyParts {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

// redactJSONValue masks the values of sensitive keys inside a decoded JSON
// value, in place; v is always a private copy.
func redactJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if sensitiveLogKey(k) {
				t[k] = devLogRedacted
			} else {
				t[k] = redactJSONValue(e)
			}
		}
	case []any:
		for i, e := range t {
			t[i] = redactJSONValue(e)
		}
	}
	return v
}

// snapshotLogValue turns v into a JSON-safe private copy, so the ring never
// holds a live map or slice the application may keep mutating. Encoding goes
// through the value's own marshaler, so obs.Sensitive and config.Secret
// stay redacted.
func snapshotLogValue(v any) (out any) {
	defer func() {
		if recover() != nil {
			out = "[unserializable " + reflect.TypeOf(v).String() + "]"
		}
	}()
	switch t := v.(type) {
	case nil:
		return nil
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return t
	case error:
		return t.Error()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "[unserializable " + reflect.TypeOf(v).String() + "]"
	}
	var cp any
	if json.Unmarshal(b, &cp) != nil {
		return string(b)
	}
	return redactJSONValue(cp)
}

func flattenAttr(out map[string]any, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	if v.Kind() == slog.KindGroup {
		for _, g := range v.Group() {
			flattenAttr(out, key, g)
		}
		return
	}
	if key == "" {
		return
	}
	if sensitiveLogKey(key) {
		out[key] = devLogRedacted
		return
	}
	switch v.Kind() {
	case slog.KindAny:
		out[key] = snapshotLogValue(v.Any())
	case slog.KindTime:
		out[key] = v.Time().Format(time.RFC3339Nano)
	case slog.KindDuration:
		out[key] = v.Duration().String()
	default:
		out[key] = v.Any()
	}
}

// installLogTee makes the default slog logger also feed the dashboard and
// returns the func that puts the previous logger back. The standard
// library's own default handler writes through the log package, which
// slog.SetDefault redirects to the new handler; wrapping it would loop, so
// in that case records go to a text handler on stderr instead.
func installLogTee(h *hub) func() {
	prev := slog.Default()
	logOut, logFlags := log.Writer(), log.Flags()
	next := prev.Handler()
	if reflect.TypeOf(next).String() == "*slog.defaultHandler" {
		next = slog.NewTextHandler(os.Stderr, nil)
	}
	slog.SetDefault(slog.New(&logTee{next: next, hub: h}))
	return func() {
		slog.SetDefault(prev)
		log.SetOutput(logOut)
		log.SetFlags(logFlags)
	}
}

var logLevels = map[string]slog.Level{"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError}

// logs lists the captured records, newest first: ?level= keeps that level
// and above, ?q= a case-folded substring of the message or an attribute.
func (d *dashboard) logs(w http.ResponseWriter, r *http.Request) {
	minLevel, filterLevel := logLevels[strings.ToLower(r.URL.Query().Get("level"))]
	q := strings.ToLower(r.URL.Query().Get("q"))
	out := []devLog{}
	for _, e := range devHub.logs.list() {
		var lv slog.Level
		if filterLevel && lv.UnmarshalText([]byte(e.Level)) == nil && lv < minLevel {
			continue
		}
		if q != "" && !logMatches(e, q) {
			continue
		}
		out = append(out, e)
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"entries": out, "capacity": logRingSize})
}

func logMatches(e devLog, q string) bool {
	if strings.Contains(strings.ToLower(e.Message), q) {
		return true
	}
	for k, v := range e.Attrs {
		if strings.Contains(strings.ToLower(k), q) || strings.Contains(strings.ToLower(fmt.Sprint(v)), q) {
			return true
		}
	}
	return false
}
