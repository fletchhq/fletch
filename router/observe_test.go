package router

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

type obsKey struct{}

type obsCall struct {
	method, pattern string
	status          int
	err             error
}

type testObserver struct {
	mu    sync.Mutex
	calls []obsCall
}

func (o *testObserver) StartRequest(ctx context.Context, method, pattern string) (context.Context, func(int, error)) {
	return context.WithValue(ctx, obsKey{}, pattern), func(status int, err error) {
		o.mu.Lock()
		o.calls = append(o.calls, obsCall{method, pattern, status, err})
		o.mu.Unlock()
	}
}

func (o *testObserver) snapshot() []obsCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.calls)
}

type idInput struct {
	Public
	ID string `path:"id"`
}

func (in *idInput) Bind(c *Ctx) error { return BindStruct(c, in) }

func seen(ctx context.Context) string {
	s, _ := ctx.Value(obsKey{}).(string)
	return s
}

func TestObserverSeesEveryRequest(t *testing.T) {
	o := &testObserver{}
	r := New(WithObserver(o))
	var mwSeen string
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mwSeen = seen(req.Context())
			next.ServeHTTP(w, req)
		})
	})
	GetText(r, "", "/t/{id}", func(c *Ctx, in *idInput) (string, error) { return seen(c.Context()) + ":" + in.ID, nil })
	api := r.Group("/api")
	api.Handle("POST", "/items", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	r.Mount("/files", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(seen(req.Context())))
	}))
	r.Handle("GET", "/panic", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))

	if got := do(r, "GET", "/t/7").Body.String(); got != "/t/{id}:7" || mwSeen != "/t/{id}" {
		t.Fatalf("typed body %q, middleware saw %q", got, mwSeen)
	}
	if got := do(r, "POST", "/api/items").Code; got != 201 {
		t.Fatalf("POST status %d", got)
	}
	if got := do(r, "GET", "/files/a.txt").Body.String(); got != "/files/" {
		t.Fatalf("mount body %q", got)
	}
	if got := do(r, "GET", "/nope").Code; got != 404 {
		t.Fatalf("404 status %d", got)
	}
	if got := do(r, "DELETE", "/api/items").Code; got != 405 {
		t.Fatalf("405 status %d", got)
	}
	func() {
		defer func() {
			if recover() != "boom" {
				t.Fatal("the panic did not continue past the observer")
			}
		}()
		do(r, "GET", "/panic")
	}()

	calls := o.snapshot()
	want := []obsCall{
		{"GET", "/t/{id}", 200, nil},
		{"POST", "/api/items", 201, nil},
		{"GET", "/files/", 200, nil},
		{"GET", "", 404, nil},
		{"DELETE", "", 405, nil},
	}
	if len(calls) != len(want)+1 || !slices.Equal(calls[:len(want)], want) {
		t.Fatalf("calls = %+v\nwant %+v then the panic", calls, want)
	}
	if p := calls[len(want)]; p.pattern != "/panic" || p.status != 500 || p.err == nil {
		t.Fatalf("panic call = %+v", p)
	}
}

type hijackWriter struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (w *hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return nil, nil, errors.New("test conn")
}

func TestObserverKeepsHijackAndFlush(t *testing.T) {
	o := &testObserver{}
	r := New(WithObserver(o))
	r.Handle("GET", "/ws", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("observed writer lost http.Flusher")
		}
		_, _, _ = http.NewResponseController(w).Hijack()
	}))
	w := &hijackWriter{ResponseRecorder: httptest.NewRecorder()}
	r.ServeHTTP(w, httptest.NewRequest("GET", "/ws", nil))
	if !w.hijacked {
		t.Fatal("hijack did not reach the underlying writer")
	}
	if calls := o.snapshot(); len(calls) != 1 || calls[0].status != http.StatusSwitchingProtocols {
		t.Fatalf("calls = %+v", calls)
	}
}

type timedPage struct{}

func (timedPage) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, "<p>hi</p>")
	return err
}

func TestRenderObserverTimesPages(t *testing.T) {
	type seen struct {
		page string
		reqv any
		err  error
	}
	var got []seen
	r := New(WithRenderObserver(func(ctx context.Context, page string, d time.Duration, err error) {
		got = append(got, seen{page, ctx.Value(scopeKey{}), err})
	}))
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), scopeKey{}, "req")))
		})
	})
	GetHTML(r, "", "/html", func(*Ctx, *fastIn) (Renderer, error) { return timedPage{}, nil })
	GetPage(r, "", "/page", func(*Ctx, *fastIn) (*PageResult, error) { return &PageResult{Body: timedPage{}}, nil })
	for _, p := range []string{"/html", "/page"} {
		if rec := do(r, "GET", p); rec.Code != 200 || rec.Body.String() != "<p>hi</p>" {
			t.Fatalf("%s: %d %q", p, rec.Code, rec.Body.String())
		}
	}
	if len(got) != 2 || got[0].page != "router.timedPage" || got[0].reqv != "req" || got[1].page != "router.timedPage" || got[0].err != nil {
		t.Fatalf("observed %+v", got)
	}
}
