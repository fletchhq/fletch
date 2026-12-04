package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func echo(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	})
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestRadixMatching(t *testing.T) {
	r := New()
	r.Handle("GET", "/", echo("root"))
	r.Handle("GET", "/users", echo("users"))
	r.Handle("GET", "/users/me", echo("me"))
	r.Handle("GET", "/users/{id}", echo("user"))
	r.Handle("GET", "/users/{id}/posts", echo("posts"))
	r.Handle("GET", "/users/{id}/posts/{post}", echo("post"))
	r.Handle("GET", "/usage", echo("usage"))
	r.Handle("GET", "/static/app.css", echo("css"))
	r.Handle("GET", "/static/app.js", echo("js"))
	r.Handle("POST", "/users", echo("create"))

	tests := []struct {
		method, path string
		code         int
		body         string
	}{
		{"GET", "/", 200, "root"},
		{"GET", "/users", 200, "users"},
		{"GET", "/users/me", 200, "me"},
		{"GET", "/users/42", 200, "user"},
		{"GET", "/users/42/posts", 200, "posts"},
		{"GET", "/users/42/posts/7", 200, "post"},
		{"GET", "/users/me/posts", 200, "posts"},
		{"GET", "/usage", 200, "usage"},
		{"GET", "/static/app.css", 200, "css"},
		{"GET", "/static/app.js", 200, "js"},
		{"POST", "/users", 200, "create"},
		{"GET", "/users/", 404, ""},
		{"GET", "/users/42/", 404, ""},
		{"GET", "/static/app", 404, ""},
		{"GET", "/nope", 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rec := do(r, tt.method, tt.path)
			if rec.Code != tt.code {
				t.Fatalf("status = %d, want %d", rec.Code, tt.code)
			}
			if tt.code == 200 && rec.Body.String() != tt.body {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tt.body)
			}
		})
	}
}

func TestMethodNotAllowed(t *testing.T) {
	r := New()
	r.Handle("GET", "/x/{id}", echo("get"))
	r.Handle("PUT", "/x/{id}", echo("put"))
	rec := do(r, "DELETE", "/x/1")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, PUT" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestParamCapture(t *testing.T) {
	r := New()
	var got [3]string
	var gotBytes []byte
	r.Handle("GET", "/a/{x}/b/{y}", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got[0], got[1] = req.PathValue("x"), req.PathValue("y")
	}))
	GetJSON(r, "", "/c/{k}/d/{v}", func(c *Ctx, _ *publicIn) (string, error) {
		got[2] = c.Param("k") + "|" + c.Param("v") + "|" + c.Param("zzz")
		gotBytes = append([]byte(nil), c.ParamBytes("v")...)
		return "ok", nil
	})
	if rec := do(r, "GET", "/a/1/b/two"); rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if got[0] != "1" || got[1] != "two" {
		t.Fatalf("PathValue = %v", got)
	}
	do(r, "GET", "/c/key/d/val%20ue")
	if got[2] != "key|val ue|" || string(gotBytes) != "val ue" {
		t.Fatalf("Ctx params = %q %q", got[2], gotBytes)
	}
}

func TestParamBacktracking(t *testing.T) {
	r := New()
	r.Handle("GET", "/p/{a}/x", echo("param-x"))
	r.Handle("GET", "/p/static/y", echo("static-y"))
	if got := do(r, "GET", "/p/static/x").Body.String(); got != "param-x" {
		t.Fatalf("got %q", got)
	}
	if got := do(r, "GET", "/p/static/y").Body.String(); got != "static-y" {
		t.Fatalf("got %q", got)
	}
}

func TestMiddlewareOrdering(t *testing.T) {
	var trace []string
	mw := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				trace = append(trace, name+">")
				next.ServeHTTP(w, r)
				trace = append(trace, "<"+name)
			})
		}
	}
	r := New()
	r.Use(mw("a"), mw("b"))
	r.Handle("GET", "/top", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trace = append(trace, "h")
	}))
	g := r.Group("/g")
	g.Use(mw("c"))
	g.Handle("GET", "/in", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trace = append(trace, "h")
	}))
	r.Use(mw("late"))

	do(r, "GET", "/top")
	if want := "a> b> late> h <late <b <a"; strings.Join(trace, " ") != want {
		t.Fatalf("top trace = %v, want %s", trace, want)
	}
	trace = nil
	do(r, "GET", "/g/in")
	if want := "a> b> late> c> h <c <late <b <a"; strings.Join(trace, " ") != want {
		t.Fatalf("group trace = %v, want %s", trace, want)
	}
}

func TestMiddlewareWithTypedRoute(t *testing.T) {
	r := New()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Mw", "1")
			next.ServeHTTP(w, req)
		})
	})
	GetJSON(r, "", "/t/{id}", func(c *Ctx, i *idIn) (string, error) { return i.ID, nil })
	rec := do(r, "GET", "/t/9")
	if rec.Code != 200 || rec.Header().Get("X-Mw") != "1" || rec.Body.String() != `"9"` {
		t.Fatalf("got %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestMount(t *testing.T) {
	r := New()
	inner := http.NewServeMux()
	inner.HandleFunc("/debug/pprof/", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, "pprof:"+req.URL.Path)
	})
	r.Mount("/debug/pprof/", inner)
	r.Handle("GET", "/debug/pprof/custom", echo("custom"))

	if got := do(r, "GET", "/debug/pprof/heap").Body.String(); got != "pprof:/debug/pprof/heap" {
		t.Fatalf("mount body = %q", got)
	}
	if got := do(r, "POST", "/debug/pprof/heap").Body.String(); got != "pprof:/debug/pprof/heap" {
		t.Fatalf("mount ignores method, body = %q", got)
	}
	if got := do(r, "GET", "/debug/pprof/custom").Body.String(); got != "custom" {
		t.Fatalf("route should beat mount, body = %q", got)
	}
	if rec := do(r, "GET", "/debug/other"); rec.Code != 404 {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestMountStripAndGroupMiddleware(t *testing.T) {
	r := New()
	g := r.Group("/api")
	g.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Group", "yes")
			next.ServeHTTP(w, req)
		})
	})
	g.Mount("/v1", http.StripPrefix("/api/v1", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, req.URL.Path)
	})))
	rec := do(r, "GET", "/api/v1/things")
	if rec.Body.String() != "/things" || rec.Header().Get("X-Group") != "yes" {
		t.Fatalf("got %q %v", rec.Body.String(), rec.Header())
	}
}

func TestNamedRoutesAndURL(t *testing.T) {
	r := New()
	r.Group("/api").Handle("GET", "/boards/{board}/tasks/{task}", echo("x"), WithName("task"))
	r.Handle("GET", "/", echo("x"), WithName("home"))

	got, err := r.URL("task", "board", "a b", "task", "7")
	if err != nil || got != "/api/boards/a%20b/tasks/7" {
		t.Fatalf("URL = %q, %v", got, err)
	}
	if got, err := r.URL("home"); err != nil || got != "/" {
		t.Fatalf("home = %q, %v", got, err)
	}
	for _, tt := range []struct {
		name  string
		pairs []string
	}{
		{"nope", nil},
		{"task", []string{"board", "1"}},
		{"task", []string{"board", "1", "task"}},
		{"task", []string{"board", "1", "task", "2", "extra", "3"}},
		{"task", []string{"board", "", "task", "2"}},
	} {
		if _, err := r.URL(tt.name, tt.pairs...); err == nil {
			t.Errorf("URL(%q, %v) should fail", tt.name, tt.pairs)
		}
	}
}

func TestRoutesIntrospection(t *testing.T) {
	r := New()
	r.Handle("GET", "/plain", echo(""), WithName("plain"))
	GetJSON(r, "item", "/items/{id}", func(*Ctx, *in) (out, error) { return out{}, nil })
	PostJSON(r.Group("/v2"), "", "/items/{id}", func(*Ctx, *in) ([]out, error) { return nil, nil })
	r.Mount("/m", echo(""))

	want := []RouteInfo{
		{Method: "GET", Pattern: "/plain", Name: "plain"},
		{Method: "GET", Pattern: "/items/{id}", Name: "item", InputType: "router.in", OutputType: "router.out"},
		{Method: "POST", Pattern: "/v2/items/{id}", InputType: "router.in", OutputType: "[]router.out"},
		{Method: "ANY", Pattern: "/m/"},
	}
	if got := r.Routes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Routes() = %+v\nwant %+v", got, want)
	}
}

func TestRegistrationPanics(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic", name)
			}
		}()
		fn()
	}
	mustPanic("duplicate", func() {
		r := New()
		r.Handle("GET", "/a", echo(""))
		r.Handle("GET", "/a", echo(""))
	})
	mustPanic("param conflict", func() {
		r := New()
		r.Handle("GET", "/a/{x}", echo(""))
		r.Handle("GET", "/a/{y}/b", echo(""))
	})
	mustPanic("partial segment", func() { New().Handle("GET", "/a/x{id}", echo("")) })
	mustPanic("unclosed", func() { New().Handle("GET", "/a/{id", echo("")) })
	mustPanic("no slash", func() { New().Handle("GET", "a", echo("")) })
	mustPanic("dup param name", func() { New().Handle("GET", "/{a}/{a}", echo("")) })
	mustPanic("dup route name", func() {
		r := New()
		r.Handle("GET", "/a", echo(""), WithName("n"))
		r.Handle("GET", "/b", echo(""), WithName("n"))
	})
	mustPanic("after serve", func() {
		r := New()
		do(r, "GET", "/")
		r.Handle("GET", "/late", echo(""))
	})
}

func TestConcurrentRequests(t *testing.T) {
	r := New()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { next.ServeHTTP(w, req) })
	})
	GetJSON(r, "", "/u/{id}", func(c *Ctx, i *idIn) (string, error) { return c.Param("id") + i.ID, nil })
	r.Handle("GET", "/s/{id}", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, req.PathValue("id"))
	}))

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				id := fmt.Sprint(g, "-", i)
				if got := do(r, "GET", "/u/"+id).Body.String(); got != `"`+id+id+`"` {
					t.Errorf("typed got %q", got)
					return
				}
				if got := do(r, "GET", "/s/"+id).Body.String(); got != id {
					t.Errorf("std got %q", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestMatchDoesNotAllocate(t *testing.T) {
	root := &node{}
	rt := &route{info: RouteInfo{Method: "GET", Pattern: "/u/{id}/x"}}
	if err := root.insert("/u/{id}/x", rt); err != nil {
		t.Fatal(err)
	}
	c := new(Ctx)
	allocs := testing.AllocsPerRun(100, func() {
		c.nparams = 0
		if root.find("/u/123/x", c) != rt {
			t.Fatal("no match")
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
	if c.params[0].name != "id" || c.params[0].value != "123" {
		t.Fatalf("params = %+v", c.params[0])
	}
}

type groupRootIn struct{ Public }

func (*groupRootIn) Bind(*Ctx) error { return nil }

func TestGroupRootRoute(t *testing.T) {
	r := New()
	admin := r.Group("/admin")
	GetPage(admin, "admin.index", "", func(*Ctx, *groupRootIn) (*PageResult, error) {
		return &PageResult{Body: textRenderer("admin")}, nil
	})
	GetText(admin, "admin.slash", "/slash", func(*Ctx, *groupRootIn) (string, error) { return "slash", nil })
	GetJSON(admin.Group("/v1"), "v1.index", "/", func(*Ctx, *groupRootIn) (string, error) { return "v1", nil })
	r.Handle("GET", "/", echo("root"))

	if rec := do(r, "GET", "/admin"); rec.Code != 200 || rec.Body.String() != "admin" {
		t.Fatalf("/admin = %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(r, "GET", "/admin/slash"); rec.Body.String() != "slash" {
		t.Fatalf("/admin/slash = %q", rec.Body.String())
	}
	if rec := do(r, "GET", "/admin/v1/"); rec.Code != 200 {
		t.Fatalf("/admin/v1/ = %d", rec.Code)
	}
	for _, info := range r.Routes() {
		if info.Name == "admin.index" && info.Pattern != "/admin" {
			t.Fatalf("pattern = %q", info.Pattern)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an empty pattern on the root router must panic")
		}
	}()
	GetPage(New(), "x", "", func(*Ctx, *groupRootIn) (*PageResult, error) { return nil, nil })
}

type textRenderer string

func (s textRenderer) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, string(s))
	return err
}
