package router

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type fakeExchange struct {
	method, path, query string
	status              int
	ctype               string
	headers             map[string]string
	body                bytes.Buffer
	rec                 *httptest.ResponseRecorder
	built               bool
}

func newFake(method, target string) *fakeExchange {
	u, _ := url.Parse(target)
	return &fakeExchange{method: method, path: u.Path, query: u.RawQuery, headers: map[string]string{}}
}

func (f *fakeExchange) Method() string              { return f.method }
func (f *fakeExchange) Path() string                { return f.path }
func (f *fakeExchange) RawQuery() string            { return f.query }
func (f *fakeExchange) SetStatus(code int)          { f.status = code }
func (f *fakeExchange) SetContentType(ct string)    { f.ctype = ct }
func (f *fakeExchange) SetHeader(k, v string)       { f.headers[k] = v }
func (f *fakeExchange) Write(b []byte) (int, error) { return f.body.Write(b) }
func (f *fakeExchange) Request() *http.Request {
	f.built = true
	return httptest.NewRequest(f.method, f.path+"?"+f.query, nil)
}
func (f *fakeExchange) ResponseWriter() http.ResponseWriter {
	if f.rec == nil {
		f.rec = httptest.NewRecorder()
	}
	return f.rec
}

type recordScope struct {
	entered, exited int
	wrapped         int
	recovered       any
}

type scopeKey struct{}

func (s *recordScope) Enter(FastExchange) context.Context {
	s.entered++
	return context.WithValue(context.Background(), scopeKey{}, "scoped")
}

func (s *recordScope) Exit(_ context.Context, _ FastExchange, v any) {
	s.exited++
	s.recovered = v
}

func (s *recordScope) ResponseWriter(_ context.Context, w http.ResponseWriter) http.ResponseWriter {
	s.wrapped++
	return w
}

type fastIn struct {
	Public
	N string
}

func (in *fastIn) Bind(c *Ctx) error {
	if v, ok := c.Query("n"); ok {
		in.N = v
	}
	if in.N == "bad" {
		return &BindError{Field: "n", Msg: "bad n"}
	}
	return nil
}

type fastPage string

func (p fastPage) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, "<p>"+string(p)+"</p>")
	return err
}

func fastRouter(t *testing.T) (*Router, *[]string) {
	t.Helper()
	var ran []string
	r := New()
	r.UseFastBypass(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ran = append(ran, "bypassed")
			next.ServeHTTP(w, req)
		})
	})
	GetText(r, "", "/text", func(c *Ctx, in *fastIn) (string, error) { return "n=" + in.N, nil })
	GetJSON(r, "", "/json/{id}", func(c *Ctx, in *fastIn) (map[string]string, error) {
		return map[string]string{"id": c.Param("id"), "ctx": c.Context().Value(scopeKey{}).(string)}, nil
	})
	GetHTML(r, "", "/html", func(c *Ctx, in *fastIn) (Renderer, error) { return fastPage(in.N), nil })
	GetText(r, "", "/req", func(c *Ctx, in *fastIn) (string, error) {
		return c.Request().URL.Query().Get("n") + "/" + c.Request().Context().Value(scopeKey{}).(string), nil
	})
	GetText(r, "", "/panic", func(*Ctx, *fastIn) (string, error) { panic("boom") })
	r.Handle(http.MethodGet, "/std", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	r.Mount("/mounted", http.NotFoundHandler())
	g := r.Group("/mw", func(next http.Handler) http.Handler { return next })
	GetText(g, "", "/text", func(*Ctx, *fastIn) (string, error) { return "grouped", nil })
	return r, &ran
}

func TestServeFastTypedRoutes(t *testing.T) {
	r, ran := fastRouter(t)
	for _, tc := range []struct {
		target, ctype, body string
		status              int
	}{
		{"/text?n=7", "text/plain; charset=utf-8", "n=7", 200},
		{"/json/42", "application/json", `{"ctx":"scoped","id":"42"}`, 200},
		{"/html?n=x", "text/html; charset=utf-8", "<p>x</p>", 200},
		{"/text?n=bad", "application/json", `{"error":"bad n","field":"n"}`, 400},
		{"/text?n=a%20b", "text/plain; charset=utf-8", "n=a b", 200},
	} {
		x := newFake(http.MethodGet, tc.target)
		sc := &recordScope{}
		if !r.ServeFast(x, sc) {
			t.Fatalf("%s not served fast", tc.target)
		}
		if x.ctype != tc.ctype || x.body.String() != tc.body || x.status != tc.status {
			t.Errorf("%s: %d %q %q", tc.target, x.status, x.ctype, x.body.String())
		}
		if sc.entered != 1 || sc.exited != 1 || x.built || x.rec != nil {
			t.Errorf("%s: scope %d/%d, built request %v, response writer %v", tc.target, sc.entered, sc.exited, x.built, x.rec != nil)
		}
	}
	if len(*ran) != 0 {
		t.Fatalf("bypassed middleware ran on ServeFast: %v", *ran)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/text?n=1", nil))
	if rec.Body.String() != "n=1" || len(*ran) != 1 {
		t.Fatalf("ServeHTTP: %q, middleware %v", rec.Body.String(), *ran)
	}
}

func TestServeFastDeclines(t *testing.T) {
	r, _ := fastRouter(t)
	for _, tc := range []struct{ method, target string }{
		{"GET", "/std"},
		{"GET", "/mounted/x"},
		{"GET", "/missing"},
		{"POST", "/text"},
		{"GET", "/mw/text"},
	} {
		x := newFake(tc.method, tc.target)
		sc := &recordScope{}
		if r.ServeFast(x, sc) {
			t.Errorf("%s %s served fast", tc.method, tc.target)
		}
		if sc.entered != 0 || x.body.Len() != 0 || x.status != 0 {
			t.Errorf("%s %s: declined after acting", tc.method, tc.target)
		}
	}
	obs := New(WithObserver(nopObserver{}))
	GetText(obs, "", "/text", func(*Ctx, *fastIn) (string, error) { return "", nil })
	if obs.ServeFast(newFake("GET", "/text"), nil) {
		t.Error("router with an Observer served fast")
	}
}

type nopObserver struct{}

func (nopObserver) StartRequest(ctx context.Context, _, _ string) (context.Context, func(int, error)) {
	return ctx, func(int, error) {}
}

func TestServeFastMaterializesRequest(t *testing.T) {
	r, _ := fastRouter(t)
	x := newFake("GET", "/req?n=9")
	if !r.ServeFast(x, &recordScope{}) {
		t.Fatal("not served")
	}
	if !x.built || x.body.String() != "9/scoped" {
		t.Fatalf("built %v body %q", x.built, x.body.String())
	}
}

func TestServeFastPanicReachesScope(t *testing.T) {
	r, _ := fastRouter(t)
	sc := &recordScope{}
	if !r.ServeFast(newFake("GET", "/panic"), sc) {
		t.Fatal("a route that panicked and was recovered reported unserved")
	}
	if sc.recovered != "boom" {
		t.Fatalf("Exit got %v", sc.recovered)
	}
}

func TestLookupPlainQueryMatchesParseQuery(t *testing.T) {
	for _, raw := range []string{"", "a=1", "a=1&a=2", "a", "a=&b=2", "b=2&a=", "&&a=3&", "x=1&a=b=c", "a=1;b=2", "a=%41", "a=x+y", "=v&a=1", "ab=1&a=2"} {
		v, ok, plain := lookupPlainQuery(raw, "a")
		if !plain {
			if !strings.ContainsAny(raw, "%+;") {
				t.Errorf("%q: not plain", raw)
			}
			continue
		}
		q, _ := url.ParseQuery(raw)
		want, wantOK := "", false
		if vs := q["a"]; len(vs) > 0 {
			want, wantOK = vs[0], true
		}
		if v != want || ok != wantOK {
			t.Errorf("%q: got %q %v, ParseQuery %q %v", raw, v, ok, want, wantOK)
		}
	}
}
