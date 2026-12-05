package fletch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/live"
)

// devLive tracks mounted Live views for the live_state tool. It is nil,
// and nothing is tracked, unless the app is built with the fletchdev tag.
var devLive *liveSessions

// queryRowLimit caps the rows the query tool returns.
const queryRowLimit = 200

// mountDevAX registers the runtime AX tools fletch dev forwards to the app:
// POST /_fletch/ax/{live_state,query,jobs,schema,db_connections}. They
// answer only a local, direct, non-browser caller (see devAXCaller).
func mountDevAX(a *App) {
	tools := map[string]func(*http.Request, json.RawMessage) (any, *ax.ToolError){
		"live_state": func(_ *http.Request, args json.RawMessage) (any, *ax.ToolError) { return devLive.state(args) },
		"query":      a.devQuery,
		"jobs":       a.devJobs,
		"schema":     a.devSchema,
		"db_connections": func(r *http.Request, _ json.RawMessage) (any, *ax.ToolError) {
			return orEmpty(a.dbConnections(r.Context())), nil
		},
	}
	for name, fn := range tools {
		a.router.Handle(http.MethodPost, "/_fletch/ax/"+name, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if why := devAXCaller(r); why != "" {
				writeDevAX(w, http.StatusForbidden, nil, &ax.ToolError{Code: "forbidden", Message: "runtime AX tools answer local callers only: " + why})
				return
			}
			if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
				writeDevAX(w, http.StatusUnsupportedMediaType, nil, &ax.ToolError{Code: "bad_arguments", Message: "send the arguments as application/json"})
				return
			}
			var args json.RawMessage
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&args); err != nil {
				writeDevAX(w, http.StatusBadRequest, nil, &ax.ToolError{Code: "bad_arguments", Message: err.Error()})
				return
			}
			v, terr := fn(r, args)
			if terr != nil {
				writeDevAX(w, http.StatusBadRequest, nil, terr)
				return
			}
			writeDevAX(w, http.StatusOK, v, nil)
		}))
	}
}

// devAXCaller returns why r may not call a runtime AX tool, or "". The peer
// must be loopback; the Host must name a loopback address, which defeats DNS
// rebinding; and requests from browsers (Origin, fetch metadata) or relayed
// by a proxy or tunnel on the same machine (forwarding headers) are refused,
// since fletch dev calls the tools directly.
func devAXCaller(r *http.Request) string {
	switch {
	case !loopback(r.RemoteAddr):
		return "the peer is not a loopback address"
	case !loopbackHost(r.Host):
		return "the Host header is not a loopback name"
	case r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "":
		return "browser requests are refused"
	}
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip"} {
		if r.Header.Get(h) != "" {
			return "proxied requests are refused"
		}
	}
	return ""
}

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || loopback(host)
}

func loopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeDevAX(w http.ResponseWriter, status int, v any, terr *ax.ToolError) {
	if terr != nil {
		v = map[string]*ax.ToolError{"error": terr}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// QueryResult is the answer of the query tool.
type QueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
	ReadOnly  bool     `json:"read_only"`
}

func (a *App) devQuery(r *http.Request, args json.RawMessage) (any, *ax.ToolError) {
	var in struct {
		SQL string `json:"sql"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.SQL == "" {
		return nil, &ax.ToolError{Code: "bad_arguments", Message: "query needs {\"sql\": \"...\"}"}
	}
	if a.db == nil {
		return nil, &ax.ToolError{Code: "no_database", Message: "the app has no database", Hint: "give fletch.New a database with fletch.WithDB"}
	}
	dialect := data.SQLite
	if isPostgres(a.db) {
		dialect = data.Postgres
	}
	res := QueryResult{Columns: []string{}, Rows: [][]any{}, ReadOnly: true}
	err := data.ReadOnlyTx(r.Context(), a.db, dialect, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, in.SQL)
		if err != nil {
			return err
		}
		defer rows.Close()
		if res.Columns, err = rows.Columns(); err != nil {
			return err
		}
		for rows.Next() {
			if len(res.Rows) == queryRowLimit {
				res.Truncated = true
				break
			}
			vals := make([]any, len(res.Columns))
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					vals[i] = string(b)
				}
			}
			res.Rows = append(res.Rows, vals)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, &ax.ToolError{Code: "query_failed", Message: err.Error(), Hint: "the query runs in a read-only transaction; writes are refused"}
	}
	return res, nil
}

// liveSchema is the answer of the schema tool with live:true: the tables
// of the dev database as it is, not as the code declares it.
type liveSchema struct {
	Live    bool        `json:"live"`
	Dialect string      `json:"dialect"`
	Tables  []liveTable `json:"tables"`
}

type liveTable struct {
	Name    string       `json:"name"`
	Columns []dashColumn `json:"columns"`
	Indexes []dashIndex  `json:"indexes"`
}

func (a *App) devSchema(r *http.Request, args json.RawMessage) (any, *ax.ToolError) {
	var in struct {
		Table string `json:"table"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &ax.ToolError{Code: "bad_arguments", Message: err.Error()}
	}
	if a.db == nil {
		return nil, &ax.ToolError{Code: "no_database", Message: "the app has no database", Hint: "give fletch.New a database with fletch.WithDB or fletch.WithNock"}
	}
	dialect := data.SQLite
	if isPostgres(a.db) {
		dialect = data.Postgres
	}
	ctx := r.Context()
	names, err := tableNames(ctx, a.db, dialect)
	if err != nil {
		return nil, &ax.ToolError{Code: "schema_failed", Message: err.Error()}
	}
	out := liveSchema{Live: true, Dialect: string(dialect), Tables: []liveTable{}}
	for _, name := range names {
		if in.Table != "" && name != in.Table {
			continue
		}
		t := liveTable{Name: name}
		if t.Columns, err = tableColumns(ctx, a.db, dialect, name); err != nil {
			return nil, &ax.ToolError{Code: "schema_failed", Message: err.Error()}
		}
		if t.Indexes, err = tableIndexes(ctx, a.db, dialect, name); err != nil {
			return nil, &ax.ToolError{Code: "schema_failed", Message: err.Error()}
		}
		t.Columns, t.Indexes = orEmpty(t.Columns), orEmpty(t.Indexes)
		out.Tables = append(out.Tables, t)
	}
	if in.Table != "" && len(out.Tables) == 0 {
		return nil, &ax.ToolError{Code: "unknown_table", Message: "the dev database has no table " + in.Table}
	}
	return out, nil
}

// JobsResult is the answer of the jobs tool. Summary is nil when the queue
// provider cannot be summarized.
type JobsResult struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
	Summary  *JobsSummary      `json:"summary"`
}

// JobsSummary counts the jobs of a database-backed queue. Delayed jobs
// include jobs in flight, whose visibility the worker has pushed out.
type JobsSummary struct {
	Pending   int              `json:"pending"`
	Delayed   int              `json:"delayed"`
	Dead      int              `json:"dead"`
	Schedules []ScheduleStatus `json:"schedules"`
}

// ScheduleStatus is one periodic job and its next run.
type ScheduleStatus struct {
	Name    string `json:"name"`
	Spec    string `json:"spec"`
	NextRun string `json:"next_run"`
}

var sqlIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (a *App) devJobs(r *http.Request, _ json.RawMessage) (any, *ax.ToolError) {
	d := a.queue.Describe()
	res := JobsResult{Provider: d.Provider, Settings: d.Settings}
	jobs, sched := d.Settings["jobs_table"], d.Settings["schedules_table"]
	if d.Provider != "quiver.sqlite" || a.db == nil || !sqlIdent.MatchString(jobs) || !sqlIdent.MatchString(sched) {
		return res, nil
	}
	sum := &JobsSummary{Schedules: []ScheduleStatus{}}
	err := data.ReadOnlyTx(r.Context(), a.db, data.SQLite, func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().UnixNano()
		err := tx.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(CASE WHEN state = 'pending' AND scheduled_at <= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state = 'pending' AND scheduled_at > ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state = 'failed' THEN 1 ELSE 0 END), 0)
			FROM `+jobs, now, now).Scan(&sum.Pending, &sum.Delayed, &sum.Dead)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT name, spec, next_run FROM `+sched+` ORDER BY name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s ScheduleStatus
			var next int64
			if err := rows.Scan(&s.Name, &s.Spec, &next); err != nil {
				return err
			}
			s.NextRun = time.Unix(0, next).UTC().Format(time.RFC3339)
			sum.Schedules = append(sum.Schedules, s)
		}
		return rows.Err()
	})
	if err != nil {
		// The queue creates its tables on first use; before that there is
		// nothing to summarize.
		if strings.Contains(err.Error(), "no such table") {
			return res, nil
		}
		return nil, &ax.ToolError{Code: "jobs_failed", Message: err.Error()}
	}
	res.Summary = sum
	return res, nil
}

// liveSessions is the set of mounted Live views.
type liveSessions struct {
	mu   sync.Mutex
	next int
	all  []*LiveSessionInfo
}

// LiveSessionInfo is one mounted Live view in the live_state answer.
type LiveSessionInfo struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	View    string `json:"view"`
	Mounted string `json:"mounted"`
	// State is the view's exported fields after its last render. Fields
	// tagged fletch:"phi" read "[redacted]"; unexported ones are left out.
	State map[string]any `json:"state,omitempty"`

	comp live.Component
}

func (l *liveSessions) add(c *live.Ctx, comp live.Component) {
	if l == nil {
		return
	}
	info := &LiveSessionInfo{View: viewName(comp), Mounted: time.Now().UTC().Format(time.RFC3339), comp: comp}
	if r := c.Request(); r != nil {
		info.Path = r.URL.Path
	}
	l.mu.Lock()
	l.next++
	info.ID = strconv.Itoa(l.next)
	l.all = append(l.all, info)
	l.mu.Unlock()
	context.AfterFunc(c.Context, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.all = slices.DeleteFunc(l.all, func(x *LiveSessionInfo) bool { return x == info })
	})
}

// snapshot records comp's state after a render. It runs on the session's
// goroutine, the only one that touches the view.
func (l *liveSessions) snapshot(comp live.Component) {
	if l == nil {
		return
	}
	st := inspectState(comp)
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.all {
		if s.comp == comp {
			s.State = st
		}
	}
}

// stateDepth bounds how deep inspectState walks nested values, and
// stateItems how many elements of a slice or map it shows.
const (
	stateDepth = 4
	stateItems = 50
)

// inspectState is v's exported fields as JSON-ready values, with fields
// tagged fletch:"phi" (at any depth) replaced by "[redacted]".
func inspectState(v any) map[string]any {
	out, _ := stateValue(reflect.ValueOf(v), 0).(map[string]any)
	return out
}

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[interface{ MarshalText() ([]byte, error) }]()
)

func marshals(t reflect.Type) bool {
	return t.Implements(jsonMarshalerType) || t.Implements(textMarshalerType) ||
		reflect.PointerTo(t).Implements(jsonMarshalerType) || reflect.PointerTo(t).Implements(textMarshalerType)
}

func isPHIField(f reflect.StructField) bool {
	return slices.Contains(strings.Split(f.Tag.Get("fletch"), ","), "phi")
}

func stateValue(rv reflect.Value, depth int) any {
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	if depth < stateDepth && !marshals(rv.Type()) {
		switch rv.Kind() {
		case reflect.Struct:
			t := rv.Type()
			m := map[string]any{}
			for i := range t.NumField() {
				f := t.Field(i)
				switch {
				case !f.IsExported():
				case isPHIField(f):
					m[f.Name] = redacted
				default:
					m[f.Name] = stateValue(rv.Field(i), depth+1)
				}
			}
			return m
		case reflect.Slice, reflect.Array:
			n := min(rv.Len(), stateItems)
			items := make([]any, n)
			for i := range n {
				items[i] = stateValue(rv.Index(i), depth+1)
			}
			return items
		case reflect.Map:
			if rv.Type().Key().Kind() == reflect.String {
				m := map[string]any{}
				for i, it := 0, rv.MapRange(); it.Next() && i < stateItems; i++ {
					m[it.Key().String()] = stateValue(it.Value(), depth+1)
				}
				return m
			}
		}
	}
	if !rv.CanInterface() {
		return nil
	}
	b, err := json.Marshal(rv.Interface())
	if err != nil {
		return "<" + rv.Type().String() + ">"
	}
	return json.RawMessage(b)
}

func (l *liveSessions) state(args json.RawMessage) (any, *ax.ToolError) {
	var in struct {
		Session string `json:"session"`
	}
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, &ax.ToolError{Code: "bad_arguments", Message: err.Error()}
		}
	}
	out := []LiveSessionInfo{}
	if l != nil {
		l.mu.Lock()
		for _, s := range l.all {
			if in.Session == "" || s.ID == in.Session {
				out = append(out, *s)
			}
		}
		l.mu.Unlock()
	}
	if in.Session != "" && len(out) == 0 {
		return nil, &ax.ToolError{Code: "unknown_session", Message: fmt.Sprintf("no Live session %q", in.Session), Hint: "call live_state with no session to list them"}
	}
	return map[string][]LiveSessionInfo{"sessions": out}, nil
}

func viewName(c live.Component) string {
	t := reflect.TypeOf(c)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	return t.PkgPath() + "." + t.Name()
}
