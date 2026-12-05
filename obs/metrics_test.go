package obs_test

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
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
	_ = ws.c.CloseNow()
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

const orderGauges = `{view="obs_test.orderView"}`

// waitGauges scrapes until the orderView Live gauges read active, detached,
// and memory total bytes, and returns that scrape.
func waitGauges(t *testing.T, e *env, active, detached, memory float64) map[string]float64 {
	t.Helper()
	want := [3]float64{active, detached, memory}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s := scrape(t, e)
		got := [3]float64{
			s[`fletch_live_sessions_active`+orderGauges],
			s[`fletch_live_sessions_detached`+orderGauges],
			s[`fletch_live_memory_bytes_total`+orderGauges],
		}
		if got == want {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("active, detached, memory bytes = %v, want %v", got, want)
		}
	}
}

// noEndSamples fails when a session's end was sampled into the per-session
// memory histogram: every real estimate is above its first bucket.
func noEndSamples(t *testing.T, s map[string]float64) {
	t.Helper()
	first := `fletch_live_session_memory_bytes_bucket{view="obs_test.orderView",le="1024"}`
	if got, ok := s[first]; !ok || got != 0 {
		t.Errorf("%s = %v (present %v), want 0", first, got, ok)
	}
	positive(t, s, `fletch_live_session_memory_bytes_count`+orderGauges)
}

func TestLiveGaugesZeroAfterLastSessionEnds(t *testing.T) {
	t.Run("expired before attach", func(t *testing.T) {
		e := newEnv(t, live.WithPendingTTL(50*time.Millisecond))
		e.deadRender()
		noEndSamples(t, waitGauges(t, e, 0, 0, 0))
	})
	t.Run("expired after detach", func(t *testing.T) {
		e := newEnv(t, live.WithGrace(300*time.Millisecond))
		sid, fp := e.deadRender()
		ws := e.join(sid, fp)
		ws.event(1, "h0")
		_ = ws.c.CloseNow()
		eventually(t, "the session to detach", func() bool { return e.lh.Stats().Detached == 1 })
		waitGauges(t, e, 0, 1, float64(e.lh.Stats().MemoryBytes))
		noEndSamples(t, waitGauges(t, e, 0, 0, 0))
	})
	t.Run("evicted after a crash", func(t *testing.T) {
		e := newEnv(t)
		sid, fp := e.deadRender()
		ws := e.join(sid, fp)
		ws.send(map[string]any{"t": "evt", "ref": 1, "h": "h2"})
		if got := ws.recv(); !strings.Contains(got, "W6006") {
			t.Fatalf("crash answered %s", got)
		}
		if _, _, err := ws.c.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusInternalError {
			t.Fatalf("after the crash the socket read %v", err)
		}
		s := waitGauges(t, e, 0, 0, 0)
		if got := s[`fletch_live_session_evictions_total`+orderGauges]; got != 1 {
			t.Errorf("evictions = %v, want 1", got)
		}
		noEndSamples(t, s)
	})
}

func deadRenderURL(t *testing.T, url string) (sid, fp string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	m := sidRE.FindSubmatch(b)
	if res.StatusCode != 200 || m == nil {
		t.Fatalf("dead render %d:\n%s", res.StatusCode, b)
	}
	return string(m[1]), string(fpRE.FindSubmatch(b)[1])
}

// Two handlers of the same view report the sum of their sessions, whether
// each has its own LiveObserver or they share one.
func TestLiveGaugesSumAcrossHandlers(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "observer per handler"
		if shared {
			name = "shared observer"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			obsA, obsB := e.p.LiveObserver(), e.p.LiveObserver()
			if shared {
				obsB = obsA
			}
			newView := func() live.Component { return &orderView{env: e} }
			opts := []live.Option{live.WithSecret([]byte("k")), live.WithGrace(300 * time.Millisecond)}
			a := live.New(newView, append(opts, live.WithObserver(obsA))...)
			b := live.New(newView, append(opts, live.WithObserver(obsB))...)
			mux := http.NewServeMux()
			mux.Handle("/a", a)
			mux.Handle("/b", b)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			sidA, fpA := deadRenderURL(t, srv.URL+"/a")
			sidB, fpB := deadRenderURL(t, srv.URL+"/b")
			one := a.Stats().MemoryBytes
			if one <= 0 || b.Stats().MemoryBytes != one {
				t.Fatalf("session memory a=%d b=%d", one, b.Stats().MemoryBytes)
			}
			waitGauges(t, e, 2, 0, float64(2*one))

			wa := joinURL(t, srv.URL+"/a", sidA, fpA)
			wb := joinURL(t, srv.URL+"/b", sidB, fpB)
			waitGauges(t, e, 2, 0, float64(a.Stats().MemoryBytes+b.Stats().MemoryBytes))
			_ = wa.c.CloseNow()
			_ = wb.c.CloseNow()
			eventually(t, "both sessions to detach", func() bool { return a.Stats().Detached == 1 && b.Stats().Detached == 1 })
			waitGauges(t, e, 0, 2, float64(a.Stats().MemoryBytes+b.Stats().MemoryBytes))

			noEndSamples(t, waitGauges(t, e, 0, 0, 0))
		})
	}
}

func TestConcurrentUse(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	q := quiver.Memory(quiver.WithObserver(e.p.QuiverObserver()), quiver.WithPollInterval(time.Millisecond), quiver.WithConcurrency(4))
	var ran sync.WaitGroup
	quiver.Handle(q, func(ctx context.Context, _ *quiver.Job[emailArgs]) error {
		defer ran.Done()
		_, err := e.db.ExecContext(ctx, "insert into sent")
		return err
	})
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()

	const workers, each = 8, 25
	ran.Add(workers * each)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range each {
				if code, _ := e.get("/api/orders/1"); code != 200 {
					t.Errorf("GET = %d", code)
				}
				if _, err := quiver.Enqueue(ctx, q, emailArgs{}); err != nil {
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
