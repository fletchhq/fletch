package obs_test

import (
	"context"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/obs"
	"github.com/fletchhq/fletch/quiver"
)

var (
	sampleRE = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(?:[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\\n]|\\["\\n])*",?)*\})? (\S+)$`)
	typeRE   = regexp.MustCompile(`^# TYPE ([a-zA-Z_:][a-zA-Z0-9_:]*) (counter|gauge|histogram)$`)
	helpRE   = regexp.MustCompile(`^# HELP ([a-zA-Z_:][a-zA-Z0-9_:]*) .+$`)
)

// scrape GETs /metrics, checks it is valid Prometheus text format 0.0.4,
// and returns each sample's value by its name and labels.
func scrape(t *testing.T, e *env) map[string]float64 {
	t.Helper()
	res, err := http.Get(e.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); res.StatusCode != 200 || ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("/metrics: %d %q", res.StatusCode, ct)
	}
	b, _ := io.ReadAll(res.Body)
	samples := map[string]float64{}
	types := map[string]string{}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(line, "\n")
		if m := typeRE.FindStringSubmatch(line); m != nil {
			if _, dup := types[m[1]]; dup {
				t.Fatalf("second TYPE for %s", m[1])
			}
			types[m[1]] = m[2]
			continue
		}
		if helpRE.MatchString(line) {
			continue
		}
		m := sampleRE.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("invalid line %q", line)
		}
		family := m[1]
		if types[family] == "" {
			family = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(family, "_bucket"), "_sum"), "_count")
			if types[family] != "histogram" {
				t.Fatalf("sample %q before its TYPE", line)
			}
		}
		v, err := strconv.ParseFloat(m[3], 64)
		if err != nil && m[3] != "+Inf" {
			t.Fatalf("bad value in %q", line)
		}
		samples[m[1]+m[2]] = v
	}
	for key, count := range samples {
		name, labels, ok := strings.Cut(key, "_count{")
		if !ok || types[name] != "histogram" {
			continue
		}
		labels = "{" + labels
		inf := name + "_bucket" + strings.TrimSuffix(labels, "}") + `,le="+Inf"}`
		if samples[inf] != count {
			t.Fatalf("%s: +Inf bucket %v != count %v", name+labels, samples[inf], count)
		}
	}
	return samples
}

func positive(t *testing.T, samples map[string]float64, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, ok := samples[k]; !ok || !(v > 0) || math.IsInf(v, 0) {
			t.Errorf("%s = %v (present %v), want > 0", k, v, ok)
		}
	}
}

func TestMetricsScrape(t *testing.T) {
	e := newEnv(t, live.WithMaxSessions(1), live.WithGrace(time.Minute))
	v := `view="obs_test.orderView"`

	sid, fp := e.deadRender()
	ws := e.join(sid, fp)
	ws.event(1, "h0")
	ws.event(2, "h1")
	ws.c.CloseNow()
	eventually(t, "the session to detach", func() bool { return e.lh.Stats().Detached == 1 })
	runJobs(t, e.q)
	e.get("/api/orders/1")
	e.get("/api/orders/0")

	s := scrape(t, e)
	positive(t, s,
		`fletch_http_requests_total{method="GET",route="/page",status="200"}`,
		`fletch_http_requests_total{method="GET",route="/api/orders/{id}",status="500"}`,
		`fletch_http_request_duration_seconds_count{method="GET",route="/api/orders/{id}"}`,
		`fletch_http_request_duration_seconds_sum{method="GET",route="/page"}`,
		`fletch_live_sessions_detached{`+v+`}`,
		`fletch_live_events_total{`+v+`,status="ok"}`,
		`fletch_live_events_total{`+v+`,status="error"}`,
		`fletch_live_event_duration_seconds_count{`+v+`}`,
		`fletch_live_event_duration_seconds_bucket{`+v+`,le="+Inf"}`,
		`fletch_live_session_memory_bytes_count{`+v+`}`,
		`fletch_live_session_memory_bytes_sum{`+v+`}`,
		`fletch_quiver_jobs_enqueued_total{kind="email",status="ok"}`,
		`fletch_quiver_jobs_total{kind="email",status="succeeded"}`,
		`fletch_quiver_job_duration_seconds_count{kind="email"}`,
		`fletch_sql_queries_total{op="query",status="ok"}`,
		`fletch_sql_queries_total{op="exec",status="ok"}`,
		`fletch_sql_queries_total{op="exec",status="error"}`,
		`fletch_sql_query_duration_seconds_count{op="exec"}`,
	)
	if got := s[`fletch_live_events_total{`+v+`,status="error"}`]; got != 1 {
		t.Errorf("failed events = %v, want 1", got)
	}
	if got, want := s[`fletch_live_memory_bytes_total{`+v+`}`], float64(e.lh.Stats().MemoryBytes); got != want || got <= 0 {
		t.Errorf("fletch_live_memory_bytes_total = %v, Stats().MemoryBytes = %v", got, want)
	}

	// A new session over the limit evicts the detached one.
	e.deadRender()
	s = scrape(t, e)
	positive(t, s, `fletch_live_session_evictions_total{`+v+`}`, `fletch_live_sessions_active{`+v+`}`)
	if got := s[`fletch_live_sessions_detached{`+v+`}`]; got != 0 {
		t.Errorf("detached after eviction = %v", got)
	}
	if got := s[`fletch_http_requests_total{method="GET",route="/metrics",status="200"}`]; got != 1 {
		t.Errorf("the first scrape counted %v times", got)
	}
}

func TestConcurrentUse(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	q := quiver.Memory(quiver.WithObserver(e.p.QuiverObserver()), quiver.WithPollInterval(time.Millisecond), quiver.WithConcurrency(4))
	var ran sync.WaitGroup
	quiver.Handle(q, func(ctx context.Context, a emailArgs) error {
		defer ran.Done()
		_, err := e.db.ExecContext(ctx, "insert into sent")
		return err
	})
	done := make(chan struct{})
	go func() { q.Run(ctx); close(done) }()

	const workers, each = 8, 25
	ran.Add(workers * each)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range each {
				if code, _ := e.get("/api/orders/1"); code != 200 {
					t.Errorf("GET = %d", code)
				}
				if err := quiver.Enqueue(ctx, q, emailArgs{}); err != nil {
					t.Error(err)
				}
				if i%5 == 0 {
					e.deadRender()
					scrape(t, e)
				}
			}
		})
	}
	wg.Wait()
	ran.Wait()
	cancel()
	<-done

	s := scrape(t, e)
	if got := s[`fletch_http_requests_total{method="GET",route="/api/orders/{id}",status="200"}`]; got != workers*each {
		t.Errorf("api requests = %v, want %d", got, workers*each)
	}
	if got := s[`fletch_quiver_jobs_total{kind="email",status="succeeded"}`]; got != workers*each {
		t.Errorf("jobs = %v, want %d", got, workers*each)
	}
	if n := len(e.rec.Ended()); n < workers*each*4 {
		t.Errorf("%d spans ended", n)
	}
}

func TestDescribe(t *testing.T) {
	p := obs.New(obs.WithMetricsPath("/metrics"))
	provider, settings := p.Describe()
	if provider == "" || settings["metrics_path"] != "/metrics" || settings["tracer_provider"] == "" {
		t.Fatalf("Describe = %q %v", provider, settings)
	}
	if p := obs.New(); p.MetricsPath() != "" {
		t.Fatalf("default MetricsPath = %q, want none", p.MetricsPath())
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
