package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

type shell struct {
	User  string
	Nav   string
	Flash string
}

var shellKey = NewRenderKey[shell]("shell")

type userKey struct{}

type noIn struct{ Public }

func (in *noIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func layout(body string) Renderer {
	return RenderFunc(func(ctx context.Context, w io.Writer) error {
		s := shellKey.Get(ctx)
		_, err := fmt.Fprintf(w, "[%s|%s|%s]%s", s.User, s.Nav, s.Flash, body)
		return err
	})
}

func TestProvideRenderContext(t *testing.T) {
	var calls atomic.Int32
	r := New()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), userKey{}, "ann")))
		})
	})
	r.Use(Provide(shellKey, func(w http.ResponseWriter, req *http.Request) shell {
		calls.Add(1)
		user, _ := req.Context().Value(userKey{}).(string)
		flash := ""
		if ck, err := req.Cookie("flash"); err == nil {
			flash = ck.Value
			http.SetCookie(w, &http.Cookie{Name: "flash", MaxAge: -1})
		}
		return shell{User: user, Nav: req.URL.Path, Flash: flash}
	}))
	GetPage(r, "", "/tasks", func(c *Ctx, in *noIn) (*PageResult, error) {
		if shellKey.Get(c.Context()).User != "ann" {
			t.Error("handler cannot read the shell")
		}
		return Page(layout("tasks")), nil
	})
	PostForm(r, "", "/tasks", func(c *Ctx, in *settingsIn) (*PageResult, error) {
		if !in.Valid() {
			return Page(layout("form")), nil
		}
		return SeeOther("/tasks"), nil
	})
	GetJSON(r, "", "/api", func(c *Ctx, in *noIn) (*struct{}, error) { return &struct{}{}, nil })

	req := httptest.NewRequest("GET", "/tasks", nil)
	req.AddCookie(&http.Cookie{Name: "flash", Value: "saved"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Body.String() != "[ann|/tasks|saved]tasks" || rec.Header().Get("Set-Cookie") == "" {
		t.Fatalf("page: %q %v", rec.Body.String(), rec.Header())
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fn ran %d times for one request, want 1", n)
	}
	if rec := postForm(r, "/tasks", url.Values{}); rec.Code != 422 || rec.Body.String() != "[ann|/tasks|]form" {
		t.Fatalf("form re-render: %d %q", rec.Code, rec.Body.String())
	}
	calls.Store(0)
	do(r, "GET", "/api")
	postForm(r, "/tasks", url.Values{"email": {"a@b.c"}})
	if n := calls.Load(); n != 0 {
		t.Fatalf("fn ran %d times for requests that never read the shell", n)
	}
}

func TestRenderKeyValues(t *testing.T) {
	ctx := context.Background()
	if v, ok := shellKey.Lookup(ctx); ok || v != (shell{}) {
		t.Fatalf("empty context: %v %v", v, ok)
	}
	other := NewRenderKey[shell]("shell")
	ctx = shellKey.WithValue(ctx, shell{User: "bo"})
	if v, ok := shellKey.Lookup(ctx); !ok || v.User != "bo" {
		t.Fatalf("Lookup: %v %v", v, ok)
	}
	if _, ok := other.Lookup(ctx); ok {
		t.Fatal("keys with the same name must not collide")
	}
	if shellKey.String() != "shell" {
		t.Fatal(shellKey.String())
	}
}
