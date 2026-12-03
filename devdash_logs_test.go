package fletch

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type logSecret struct{ v string }

func (logSecret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

type jsonSecret struct{ v string }

func (jsonSecret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

func TestDevLogCapturesRedactedValues(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, cliApp())
	slog.Info("login",
		"tok", logSecret{"hunter2"},
		"nested", map[string]any{"pw": jsonSecret{"hunter3"}, "password": "hunter4", "ok": "visible"},
		"password", "hunter5",
		"patient_mrn", "12345",
		slog.Group("req", slog.String("authorization", "Bearer abc"), slog.String("path", "/x")),
	)
	var logs struct{ Entries []devLog }
	s.json(http.MethodGet, "/api/logs", nil, 200, &logs)
	if len(logs.Entries) == 0 {
		t.Fatal("no log captured")
	}
	var all strings.Builder
	for _, e := range logs.Entries {
		for k, v := range e.Attrs {
			all.WriteString(k + "=" + strings.TrimSpace(toString(v)) + ";")
		}
	}
	got := all.String()
	for _, leak := range []string{"hunter2", "hunter3", "hunter4", "hunter5", "12345", "Bearer abc"} {
		if strings.Contains(got, leak) {
			t.Errorf("captured logs leak %q: %s", leak, got)
		}
	}
	for _, keep := range []string{"visible", "/x"} {
		if !strings.Contains(got, keep) {
			t.Errorf("captured logs lost %q: %s", keep, got)
		}
	}
}

func toString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestDevLogSnapshotsMutableAttrs(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, cliApp())
	m := map[string]int{"a": 1}
	list := []string{"x"}
	var mu sync.Mutex
	slog.Info("live refs", "m", m, "list", list)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			mu.Lock()
			m["k"] = i
			delete(m, "k")
			list[0] = "y"
			mu.Unlock()
		}
	}()
	for range 50 {
		s.json(http.MethodGet, "/api/logs", nil, 200, nil)
	}
	close(stop)
	wg.Wait()
}
