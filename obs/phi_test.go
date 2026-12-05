package obs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/obs"
	"github.com/fletchhq/fletch/router"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recorded(t *testing.T, opts ...obs.Option) (*obs.Provider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return obs.New(append([]obs.Option{obs.WithTracerProvider(tp)}, opts...)...), rec
}

func spanText(s sdktrace.ReadOnlySpan) string {
	var b strings.Builder
	fmt.Fprint(&b, s.Status().Description)
	for _, a := range s.Attributes() {
		fmt.Fprint(&b, " ", a.Key, "=", a.Value.String())
	}
	for _, e := range s.Events() {
		for _, a := range e.Attributes {
			fmt.Fprint(&b, " ", a.Key, "=", a.Value.String())
		}
	}
	return b.String()
}

func TestErrorRedactorAndDropQueryText(t *testing.T) {
	phi := errors.New(`duplicate key: patient "Jane Doe" dob 1970-01-01`)
	p, rec := recorded(t, obs.WithErrorRedactor(func(error) string { return "database error" }), obs.WithDropQueryText())
	_, end := p.DataObserver().StartQuery(context.Background(), "exec", "insert into patients values ('Jane Doe')")
	end(phi)
	s := rec.Ended()[0]
	txt := spanText(s)
	if strings.Contains(txt, "Jane") || !strings.Contains(txt, "database error") {
		t.Fatalf("span leaks or lacks the redacted error: %s", txt)
	}

	plain, rec2 := recorded(t)
	_, end = plain.DataObserver().StartQuery(context.Background(), "exec", "insert into patients")
	end(phi)
	if txt := spanText(rec2.Ended()[0]); !strings.Contains(txt, "Jane") || !strings.Contains(txt, "insert into patients") {
		t.Fatalf("default provider should keep the error and statement: %s", txt)
	}
}

type patient struct {
	ID   int                           `json:"id"`
	Name obs.Sensitive[string]         `json:"name"`
	Card obs.Sensitive[[16]byte]       `json:"card"`
	Meta map[string]obs.Sensitive[int] `json:"meta"`
}

func TestSensitive(t *testing.T) {
	name := obs.NewSensitive("Jane Doe")
	if name.Value() != "Jane Doe" {
		t.Fatal("Value lost the value")
	}
	for _, got := range []string{fmt.Sprint(name), fmt.Sprintf("%s|%v|%+v|%#v", name, name, name, name)} {
		if strings.Contains(got, "Jane") {
			t.Fatalf("fmt leaked: %s", got)
		}
	}
	b, err := json.Marshal(patient{ID: 7, Name: name, Meta: map[string]obs.Sensitive[int]{"mrn": obs.NewSensitive(1234)}})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"id":7,"name":"[redacted]","card":"[redacted]","meta":{"mrn":"[redacted]"}}` {
		t.Fatalf("json = %s", b)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("admit", "patient", name)
	if strings.Contains(buf.String(), "Jane") || !strings.Contains(buf.String(), `"patient":"[redacted]"`) {
		t.Fatalf("slog = %s", buf.String())
	}
}

func TestRedactingHandler(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(obs.NewRedactingHandler(slog.NewJSONHandler(&buf, nil), "request_id", "user.id", "status"))
	log.With("request_id", "r1", "email", "jane@example.com").
		WithGroup("user").
		Info("signed in", "id", 42, "name", "Jane", slog.Group("addr", "city", "Provo"))
	log.Info("charged", "status", 200, "card", "4242424242424242", "err", errors.New("card 4242 declined"))
	out := buf.String()
	for _, leak := range []string{"jane@example.com", "Jane", "Provo", "4242"} {
		if strings.Contains(out, leak) {
			t.Errorf("log leaked %q:\n%s", leak, out)
		}
	}
	for _, keep := range []string{`"request_id":"r1"`, `"user":{"id":42`, `"status":200`, `"msg":"signed in"`, `"email":"[redacted]"`, `"addr":{"city":"[redacted]"}`} {
		if !strings.Contains(out, keep) {
			t.Errorf("log lacks %s:\n%s", keep, out)
		}
	}
}

func TestMiddlewareContinuesIncomingTrace(t *testing.T) {
	const tid, parent = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	cases := []struct {
		name      string
		xray      bool
		hdr       http.Header
		wantTrace string
		wantPar   string
	}{
		{"w3c", false, http.Header{"Traceparent": {"00-" + tid + "-" + parent + "-01"}}, tid, parent},
		{"xray", true, http.Header{"X-Amzn-Trace-Id": {"Root=1-5759e988-bd862e3fe1be46a994272793;Parent=53995c3f42cd8ad8;Sampled=1"}},
			"5759e988bd862e3fe1be46a994272793", "53995c3f42cd8ad8"},
		{"xray off", false, http.Header{"X-Amzn-Trace-Id": {"Root=1-5759e988-bd862e3fe1be46a994272793;Parent=53995c3f42cd8ad8;Sampled=1"}}, "", ""},
		{"bad traceparent", true, http.Header{"Traceparent": {"00-zz-" + parent + "-01"}}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var opts []obs.Option
			if c.xray {
				opts = append(opts, obs.WithXRay())
			}
			p, rec := recorded(t, opts...)
			r := router.New(router.WithObserver(p.RouterObserver()))
			r.Handle(http.MethodGet, "/orders", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			req := httptest.NewRequest(http.MethodGet, "/orders", nil)
			req.Header = c.hdr
			p.Middleware()(r).ServeHTTP(httptest.NewRecorder(), req)
			s := rec.Ended()[0]
			if c.wantTrace == "" {
				if s.Parent().IsValid() {
					t.Fatalf("span has parent %v, want a new root", s.Parent())
				}
				return
			}
			if s.SpanContext().TraceID().String() != c.wantTrace || s.Parent().SpanID().String() != c.wantPar || !s.Parent().IsRemote() {
				t.Fatalf("span trace %s parent %s (remote %v)", s.SpanContext().TraceID(), s.Parent().SpanID(), s.Parent().IsRemote())
			}
		})
	}
}
