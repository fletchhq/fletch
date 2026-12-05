package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type denyInput struct {
	Name string `query:"name"`
}

func (in denyInput) Authorize(ctx context.Context) error {
	if in.Name == "root" {
		return nil
	}
	return errors.New("not allowed")
}

type listInput struct {
	Public
	Board int64    `path:"board"`
	Limit int      `query:"limit"`
	Tags  []string `query:"tag"`
	Flag  bool     `query:"flag"`
}

type taskOut struct {
	Board int64    `json:"board"`
	Limit int      `json:"limit"`
	Tags  []string `json:"tags"`
	Flag  bool     `json:"flag"`
}

type createInput struct {
	Public
	Board int64  `path:"board" json:"-"`
	Title string `json:"title"`
	Dry   bool   `query:"dry" json:"-"`
}

func post(h http.Handler, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", target, strings.NewReader(body)))
	return rec
}

func TestGetJSONBinding(t *testing.T) {
	r := New()
	GetJSON(r, "", "/boards/{board}/tasks", func(c *Ctx, in *listInput) (taskOut, error) {
		return taskOut{in.Board, in.Limit, in.Tags, in.Flag}, nil
	})
	rec := do(r, "GET", "/boards/12/tasks?limit=5&tag=a&tag=b&flag=true")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, ct %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	want := `{"board":12,"limit":5,"tags":["a","b"],"flag":true}`
	if rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
}

func TestGetJSONBadBinding(t *testing.T) {
	r := New()
	GetJSON(r, "", "/boards/{board}/tasks", func(*Ctx, *listInput) (taskOut, error) { return taskOut{}, nil })
	for _, target := range []string{"/boards/x/tasks", "/boards/1/tasks?limit=abc", "/boards/1/tasks?flag=maybe"} {
		rec := do(r, "GET", target)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("%s: status %d body %s", target, rec.Code, rec.Body.String())
		}
	}
}

func TestAuthorizePassAndFail(t *testing.T) {
	r := New()
	called := 0
	GetJSON(r, "", "/secret", func(c *Ctx, in *denyInput) (string, error) {
		called++
		return "ok", nil
	})
	if rec := do(r, "GET", "/secret?name=root"); rec.Code != 200 || rec.Body.String() != `"ok"` {
		t.Fatalf("pass: %d %s", rec.Code, rec.Body.String())
	}
	rec := do(r, "GET", "/secret?name=guest")
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"forbidden"}` {
		t.Fatalf("fail: %d %s", rec.Code, rec.Body.String())
	}
	if called != 1 {
		t.Fatalf("handler ran %d times, want 1", called)
	}
}

type unauthorized struct{ Public }

func TestStatusErrors(t *testing.T) {
	r := New()
	GetJSON(r, "", "/missing", func(*Ctx, *unauthorized) (int, error) {
		return 0, &StatusError{Status: 404, Message: "no such thing"}
	})
	GetJSON(r, "", "/boom", func(*Ctx, *unauthorized) (int, error) { return 0, errors.New("secret detail") })
	if rec := do(r, "GET", "/missing"); rec.Code != 404 || rec.Body.String() != `{"error":"no such thing"}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := do(r, "GET", "/boom"); rec.Code != 500 || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

type needsLogin struct{}

func (needsLogin) Authorize(context.Context) error {
	return &StatusError{Status: http.StatusUnauthorized, Message: "login required"}
}

func TestAuthorizeStatusError(t *testing.T) {
	r := New()
	GetJSON(r, "", "/me", func(*Ctx, *needsLogin) (int, error) { return 1, nil })
	if rec := do(r, "GET", "/me"); rec.Code != 401 {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestPostJSONBodyPathQuery(t *testing.T) {
	r := New()
	PostJSON(r, "", "/boards/{board}/tasks", func(c *Ctx, in *createInput) (map[string]any, error) {
		return map[string]any{"board": in.Board, "title": in.Title, "dry": in.Dry}, nil
	})
	rec := post(r, "/boards/3/tasks?dry=true", `{"title":"write tests","Board":99}`)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if want := `{"board":3,"dry":true,"title":"write tests"}`; rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	if rec := post(r, "/boards/3/tasks", `{bad json`); rec.Code != 400 {
		t.Fatalf("bad json status = %d", rec.Code)
	}
	if rec := post(r, "/boards/3/tasks", ``); rec.Code != 200 {
		t.Fatalf("empty body status = %d", rec.Code)
	}
}

func TestPostJSONAuthorizeFail(t *testing.T) {
	r := New()
	PostJSON(r, "", "/x", func(*Ctx, *denyInput) (int, error) { t.Fatal("handler must not run"); return 0, nil })
	if rec := post(r, "/x", `{}`); rec.Code != 403 {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestPublicAuthorize(t *testing.T) {
	if err := (Public{}).Authorize(context.Background()); err != nil {
		t.Fatal(err)
	}
	var _ Input = (*listInput)(nil)
}

func TestCtxAccessorsAndErrors(t *testing.T) {
	r := New()
	GetJSON(r, "", "/ctx", func(c *Ctx, _ *unauthorized) (string, error) {
		if c.Request().URL.Path != "/ctx" || c.Context() == nil || c.ResponseWriter() == nil {
			t.Error("accessors returned wrong values")
		}
		return "x", nil
	})
	do(r, "GET", "/ctx")

	rec := httptest.NewRecorder()
	c := New().st.acquire(rec, httptest.NewRequest("GET", "/", nil))
	c.Error(418, "teapot")
	if rec.Code != 418 || rec.Body.String() != `{"error":"teapot"}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if err := c.JSON(200, make(chan int)); err == nil {
		t.Fatal("expected marshal error")
	}
}

func TestBadInputTypesPanic(t *testing.T) {
	check := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic", name)
			}
		}()
		fn()
	}
	check("tag without param", func() {
		GetJSON(New(), "", "/a", func(*Ctx, *unknownPath) (int, error) { return 0, nil })
	})
	check("unsupported kind", func() {
		GetJSON(New(), "", "/a", func(*Ctx, *badKind) (int, error) { return 0, nil })
	})
}

func TestPostJSONTrailingJSONRejected(t *testing.T) {
	r := New()
	called := false
	PostJSON(r, "", "/x", func(*Ctx, *trailingInput) (int, error) { called = true; return 1, nil })
	if rec := post(r, "/x", `{"a":1}{"a":2}`); rec.Code != 400 {
		t.Fatalf("status = %d", rec.Code)
	}
	if called {
		t.Fatal("handler must not run")
	}
}

type trailingInput struct {
	Public
	A int `json:"a"`
}

type QueryFields struct {
	Page int    `query:"page" validate:"max=50"`
	Sort string `query:"sort"`
}

type embeddedPtrInput struct {
	*QueryFields
	Name string `query:"name"`
}

func (embeddedPtrInput) Authorize(context.Context) error { return nil }

func (in *embeddedPtrInput) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestBindThroughNilEmbeddedPointer(t *testing.T) {
	r := New()
	GetJSON(r, "", "/items", func(c *Ctx, in *embeddedPtrInput) (string, error) {
		return in.Sort + ":" + strconv.Itoa(in.Page), nil
	})
	if rec := do(r, "GET", "/items?page=2&sort=new"); rec.Code != 200 || rec.Body.String() != `"new:2"` {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(r, "GET", "/items?page=99"); rec.Code != http.StatusBadRequest {
		t.Fatalf("validate through embedded pointer: status %d: %s", rec.Code, rec.Body.String())
	}
}

type hiddenQuery struct {
	Page int `query:"page"`
}

type unexportedPtrInput struct {
	Public
	*hiddenQuery
}

func (in *unexportedPtrInput) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestBindRejectsUnexportedEmbeddedPointer(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic at registration")
		}
	}()
	GetJSON(New(), "", "/a", func(*Ctx, *unexportedPtrInput) (int, error) { return 0, nil })
}
