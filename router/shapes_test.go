package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type pageIn struct {
	Public
	Slug string `path:"slug"`
}

func (in *pageIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type page struct{ title string }

func (p page) Render(ctx context.Context, w io.Writer) error {
	if p.title == "" {
		return errors.New("no title")
	}
	_, err := io.WriteString(w, "<h1>"+p.title+"</h1>")
	return err
}

type editIn struct {
	ID    int      `path:"id"`
	Title string   `form:"title" validate:"required,max=5"`
	Tags  []string `form:"tag" validate:"max=2"`
	Rank  int      `form:"rank" validate:"omitempty,oneof=1 2 3"`
}

func (in *editIn) Bind(c *Ctx) error                   { return BindStruct(c, in) }
func (in *editIn) Authorize(ctx context.Context) error { return nil }

func session(next http.Handler) http.Handler { return next }
func bearer(next http.Handler) http.Handler  { return next }

func listTasks(c *Ctx, in *idIn) ([]string, error) { return []string{in.ID}, nil }

func send(h http.Handler, method, target, ct, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHandlerShapes(t *testing.T) {
	r := New()
	GetText(r, "health", "/healthz", func(*Ctx, *publicIn) (string, error) { return "ok", nil })
	PostText(r, "", "/echo/{id}", func(c *Ctx, in *idIn) (string, error) { return in.ID, nil })
	GetHTML(r, "page", "/p/{slug}", func(c *Ctx, in *pageIn) (Renderer, error) { return page{title: in.Slug}, nil })
	GetHTML(r, "", "/broken", func(*Ctx, *publicIn) (Renderer, error) { return page{}, nil })
	PutJSON(r, "", "/edit/{id}", func(c *Ctx, in *editIn) (*editIn, error) { return in, nil })
	PatchJSON(r, "", "/edit/{id}", func(c *Ctx, in *editIn) (int, error) { return in.ID, nil })
	DeleteJSON(r, "", "/edit/{id}", func(c *Ctx, in *idIn) (string, error) { return "deleted " + in.ID, nil })

	form := "application/x-www-form-urlencoded"
	for _, tc := range []struct {
		method, target, ct, body string
		code                     int
		ctype, want              string
	}{
		{"GET", "/healthz", "", "", 200, "text/plain; charset=utf-8", "ok"},
		{"POST", "/echo/9", "", "", 200, "text/plain; charset=utf-8", "9"},
		{"GET", "/p/hello", "", "", 200, "text/html; charset=utf-8", "<h1>hello</h1>"},
		{"GET", "/broken", "", "", 500, "application/json", `{"error":"internal server error"}`},
		{"PUT", "/edit/4", form, "title=abc&tag=x&tag=y&rank=2", 200, "application/json", `{"ID":4,"Title":"abc","Tags":["x","y"],"Rank":2}`},
		{"PUT", "/edit/4", form, "title=", 400, "application/json", `{"error":"is required","field":"title"}`},
		{"PUT", "/edit/4", form, "title=toolong", 400, "application/json", `{"error":"must be at most 5 characters","field":"title"}`},
		{"PUT", "/edit/4", form, "title=a&tag=1&tag=2&tag=3", 400, "application/json", `{"error":"must be at most 2 values","field":"tag"}`},
		{"PUT", "/edit/4", form, "title=a&rank=7", 400, "application/json", `{"error":"must be one of 1, 2, 3","field":"rank"}`},
		{"PATCH", "/edit/5", form, "title=a", 200, "application/json", `5`},
		{"DELETE", "/edit/6", "", "", 200, "application/json", `"deleted 6"`},
	} {
		rec := send(r, tc.method, tc.target, tc.ct, tc.body)
		if rec.Code != tc.code || rec.Header().Get("Content-Type") != tc.ctype || rec.Body.String() != tc.want {
			t.Errorf("%s %s: %d %q %s, want %d %q %s", tc.method, tc.target, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String(), tc.code, tc.ctype, tc.want)
		}
	}
}

func TestGroupMiddlewareAndRouteTable(t *testing.T) {
	r := New()
	r.Use(session)
	v1 := r.Group("/api/v1", bearer)
	GetJSON(v1, "api.tasks.list", "/boards/{id}/tasks", listTasks)
	PutJSON(v1, "", "/edit/{id}", func(c *Ctx, in *editIn) (int, error) { return in.ID, nil })
	r.Handle("GET", "/boards/{id}", http.NotFoundHandler(), WithName("boards.show"), WithKind("live"))
	v1.Mount("/files", http.NotFoundHandler())

	if url, err := r.URL("api.tasks.list", "id", "42"); err != nil || url != "/api/v1/boards/42/tasks" {
		t.Fatalf("URL = %q %v", url, err)
	}
	if rec := send(r, "GET", "/api/v1/boards/7/tasks", "", ""); rec.Code != 200 || rec.Body.String() != `["7"]` {
		t.Fatalf("grouped route: %d %s", rec.Code, rec.Body.String())
	}

	want := []Route{
		{Name: "api.tasks.list", Method: "GET", Path: "/api/v1/boards/{id}/tasks", Kind: "json", Handler: "github.com/fletchhq/fletch/router.listTasks",
			Input: "router.idIn", Output: "[]string", Authorize: &AuthorizeInfo{Method: "router.Public.Authorize", Public: true}, Middleware: []string{"router.session", "router.bearer"}},
		{Method: "PUT", Path: "/api/v1/edit/{id}", Kind: "json", Input: "router.editIn", Output: "int",
			Authorize: &AuthorizeInfo{Method: "router.(*editIn).Authorize"}, Middleware: []string{"router.session", "router.bearer"}},
		{Name: "boards.show", Method: "GET", Path: "/boards/{id}", Kind: "live", Handler: "net/http.NotFound", Middleware: []string{"router.session"}},
		{Method: "ANY", Path: "/api/v1/files/", Kind: "mount", Handler: "net/http.NotFound", Middleware: []string{"router.session", "router.bearer"}},
	}
	got := r.RouteTable()
	got[1].Handler = ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RouteTable =\n%+v\nwant\n%+v", got, want)
	}
	if ri := r.Routes(); len(ri) != 4 || ri[0] != (RouteInfo{Method: "GET", Pattern: "/api/v1/boards/{id}/tasks", Name: "api.tasks.list", InputType: "router.idIn", OutputType: "[]string"}) {
		t.Fatalf("Routes = %+v", ri)
	}
}

func TestQueryIsParsedOncePerRequest(t *testing.T) {
	r := New()
	var vals []string
	r.Handle("GET", "/q", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {}))
	GetJSON(r, "", "/t", func(c *Ctx, _ *publicIn) (int, error) {
		v, ok := c.Query("a")
		_, missing := c.Query("zz")
		vals = append(vals, v, c.QueryAll("a")[1])
		if !ok || missing {
			t.Error("Query presence")
		}
		return 0, nil
	})
	send(r, "GET", "/t?a=1&a=2", "", "")
	send(r, "GET", "/t?a=3&a=4", "", "")
	if strings.Join(vals, ",") != "1,2,3,4" {
		t.Fatalf("values = %v (a pooled Ctx kept a stale query)", vals)
	}
}
