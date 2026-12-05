package obs

import (
	"bufio"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

var (
	durationBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
	aiBuckets       = []float64{.1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120}
	memoryBuckets   = []float64{1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20}
)

type metrics struct {
	httpRequests *family
	httpDuration *family

	liveActive    *family
	liveDetached  *family
	liveEvents    *family
	liveEventDur  *family
	liveSessMem   *family
	liveMemTotal  *family
	liveEvictions *family

	quiverEnqueued *family
	quiverJobs     *family
	quiverJobDur   *family

	sqlQueries  *family
	sqlDuration *family

	aiTokens     *family
	aiSteps      *family
	aiStepDur    *family
	aiToolCalls  *family
	aiFailovers  *family
	aiGuardrails *family
	aiApprovals  *family
	aiStops      *family

	all []*family
}

func newMetrics() *metrics {
	m := &metrics{}
	add := func(f *family) *family { m.all = append(m.all, f); return f }
	m.httpRequests = add(newFamily("fletch_http_requests_total", "HTTP requests served, by route and status.", "counter", nil, "method", "route", "status"))
	m.httpDuration = add(newFamily("fletch_http_request_duration_seconds", "Time to serve an HTTP request.", "histogram", durationBuckets, "method", "route"))
	m.liveActive = add(newFamily("fletch_live_sessions_active", "Live sessions with a client attached or about to attach.", "gauge", nil, "view"))
	m.liveDetached = add(newFamily("fletch_live_sessions_detached", "Live sessions waiting for their client to come back.", "gauge", nil, "view"))
	m.liveEvents = add(newFamily("fletch_live_events_total", "Live actions run, by outcome.", "counter", nil, "view", "status"))
	m.liveEventDur = add(newFamily("fletch_live_event_duration_seconds", "Time to run a Live action.", "histogram", durationBuckets, "view"))
	m.liveSessMem = add(newFamily("fletch_live_session_memory_bytes", "Estimated memory of one Live session, sampled each time it changes.", "histogram", memoryBuckets, "view"))
	m.liveMemTotal = add(newFamily("fletch_live_memory_bytes_total", "Estimated memory of all Live sessions of a view.", "gauge", nil, "view"))
	m.liveEvictions = add(newFamily("fletch_live_session_evictions_total", "Live sessions closed early to make room or after a failure.", "counter", nil, "view"))
	m.quiverEnqueued = add(newFamily("fletch_quiver_jobs_enqueued_total", "Jobs enqueued, by outcome.", "counter", nil, "kind", "status"))
	m.quiverJobs = add(newFamily("fletch_quiver_jobs_total", "Job deliveries run, by outcome: succeeded, retried, snoozed, or failed (buried or discarded).", "counter", nil, "kind", "status"))
	m.quiverJobDur = add(newFamily("fletch_quiver_job_duration_seconds", "Time to run a job's handler.", "histogram", durationBuckets, "kind"))
	m.sqlQueries = add(newFamily("fletch_sql_queries_total", "SQL statements run, by op and outcome.", "counter", nil, "op", "status"))
	m.sqlDuration = add(newFamily("fletch_sql_query_duration_seconds", "Time until the driver answered a SQL statement.", "histogram", durationBuckets, "op"))
	m.aiTokens = add(newFamily("fletch_ai_tokens_total", "Model tokens used, by kind: input, output, cache_read, cache_write, reasoning.", "counter", nil, "provider", "model", "kind"))
	m.aiSteps = add(newFamily("fletch_ai_steps_total", "Model calls made, by outcome.", "counter", nil, "provider", "model", "status"))
	m.aiStepDur = add(newFamily("fletch_ai_step_duration_seconds", "Time a model call took.", "histogram", aiBuckets, "provider", "model"))
	m.aiToolCalls = add(newFamily("fletch_ai_tool_calls_total", "Tool calls run, by outcome: ok, tool_error, or error.", "counter", nil, "tool", "status"))
	m.aiFailovers = add(newFamily("fletch_ai_failovers_total", "Switches to a fallback model.", "counter", nil, "from", "to"))
	m.aiGuardrails = add(newFamily("fletch_ai_guardrail_trips_total", "Steps a guardrail refused.", "counter", nil))
	m.aiApprovals = add(newFamily("fletch_ai_approvals_total", "Tool approvals, by outcome: requested, approved, or rejected.", "counter", nil, "outcome"))
	m.aiStops = add(newFamily("fletch_ai_stops_total", "Runs stopped by middleware, such as a budget.", "counter", nil))
	return m
}

func (m *metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	bw := bufio.NewWriter(w)
	for _, f := range m.all {
		f.write(bw)
	}
	bw.Flush()
}

// family is one metric name with its label sets.
type family struct {
	name, help, typ string
	labels          []string
	buckets         []float64

	mu     sync.Mutex
	series map[string]*series
}

type series struct {
	values []string
	value  float64
	counts []uint64 // per bucket, not cumulative
	sum    float64
	count  uint64
}

func newFamily(name, help, typ string, buckets []float64, labels ...string) *family {
	return &family{name: name, help: help, typ: typ, labels: labels, buckets: buckets, series: map[string]*series{}}
}

func (f *family) get(values []string) *series {
	key := strings.Join(values, "\xff")
	s := f.series[key]
	if s == nil {
		s = &series{values: values}
		if f.buckets != nil {
			s.counts = make([]uint64, len(f.buckets))
		}
		f.series[key] = s
	}
	return s
}

func (f *family) add(v float64, values ...string) {
	f.mu.Lock()
	f.get(values).value += v
	f.mu.Unlock()
}

func (f *family) observe(v float64, values ...string) {
	f.mu.Lock()
	s := f.get(values)
	if i, _ := slices.BinarySearch(f.buckets, v); i < len(s.counts) {
		s.counts[i]++
	}
	s.sum += v
	s.count++
	f.mu.Unlock()
}

func (f *family) write(w *bufio.Writer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = w.WriteString("# HELP " + f.name + " " + f.help + "\n")
	_, _ = w.WriteString("# TYPE " + f.name + " " + f.typ + "\n")
	keys := make([]string, 0, len(f.series))
	for k := range f.series {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		s := f.series[k]
		if f.typ != "histogram" {
			writeSample(w, f.name, f.labels, s.values, "", "", s.value)
			continue
		}
		var cum uint64
		for i, b := range f.buckets {
			cum += s.counts[i]
			writeSample(w, f.name+"_bucket", f.labels, s.values, "le", formatFloat(b), float64(cum))
		}
		writeSample(w, f.name+"_bucket", f.labels, s.values, "le", "+Inf", float64(s.count))
		writeSample(w, f.name+"_sum", f.labels, s.values, "", "", s.sum)
		writeSample(w, f.name+"_count", f.labels, s.values, "", "", float64(s.count))
	}
}

func writeSample(w *bufio.Writer, name string, labels, values []string, extraName, extraValue string, v float64) {
	_, _ = w.WriteString(name)
	if len(labels) > 0 || extraName != "" {
		_ = w.WriteByte('{')
		for i, l := range labels {
			if i > 0 {
				_ = w.WriteByte(',')
			}
			_, _ = w.WriteString(l + `="` + escapeLabel(values[i]) + `"`)
		}
		if extraName != "" {
			if len(labels) > 0 {
				_ = w.WriteByte(',')
			}
			_, _ = w.WriteString(extraName + `="` + extraValue + `"`)
		}
		_ = w.WriteByte('}')
	}
	_ = w.WriteByte(' ')
	_, _ = w.WriteString(formatFloat(v))
	_ = w.WriteByte('\n')
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
