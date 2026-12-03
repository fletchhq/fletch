package router

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

var (
	errForbidden = errors.New("forbidden here")
	errConflict  = errors.New("already taken")
)

type statusErr struct{ code int }

func (e statusErr) Error() string   { return "status" }
func (e statusErr) HTTPStatus() int { return e.code }

type notFoundErr struct{ nf bool }

func (e notFoundErr) Error() string  { return "lookup" }
func (e notFoundErr) NotFound() bool { return e.nf }

type errIn struct {
	Public
	Case string `path:"case"`
}

func (in *errIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func errFor(name string) error {
	switch name {
	case "status":
		return &StatusError{Status: http.StatusTeapot, Message: "short and stout"}
	case "status-wraps-mapped":
		return &StatusError{Status: http.StatusPaymentRequired, Err: errForbidden}
	case "httpstatus":
		return fmt.Errorf("wrapped: %w", statusErr{http.StatusGone})
	case "notfound":
		return fmt.Errorf("wrapped: %w", notFoundErr{true})
	case "notfound-false":
		return notFoundErr{false}
	case "norows":
		return fmt.Errorf("load task: %w", sql.ErrNoRows)
	case "forbidden":
		return fmt.Errorf("policy: %w", errForbidden)
	case "conflict":
		return errConflict
	case "mapper-beats-builtin":
		return fmt.Errorf("%w %w", errConflict, sql.ErrNoRows)
	}
	return errors.New("secret detail")
}

func TestErrorStatusMapping(t *testing.T) {
	var reported []error
	r := New(
		MapError(errForbidden, http.StatusForbidden),
		WithErrorMapper(func(err error) int {
			if errors.Is(err, errConflict) {
				return http.StatusConflict
			}
			return 0
		}),
		WithErrorReporter(func(_ context.Context, err error) { reported = append(reported, err) }),
	)
	GetPage(r, "", "/page/{case}", func(c *Ctx, in *errIn) (*PageResult, error) { return nil, errFor(in.Case) })
	GetJSON(r, "", "/json/{case}", func(c *Ctx, in *errIn) (*struct{}, error) { return nil, errFor(in.Case) })

	for _, tc := range []struct {
		name     string
		code     int
		pageBody string
		jsonBody string
	}{
		{"status", 418, "short and stout", `{"error":"short and stout"}`},
		{"status-wraps-mapped", 402, "Payment Required", `{"error":""}`},
		{"httpstatus", 410, "Gone", `{"error":"gone"}`},
		{"notfound", 404, "Not Found", `{"error":"not found"}`},
		{"notfound-false", 500, "Internal Server Error", `{"error":"internal server error"}`},
		{"norows", 404, "Not Found", `{"error":"not found"}`},
		{"forbidden", 403, "Forbidden", `{"error":"forbidden"}`},
		{"conflict", 409, "Conflict", `{"error":"conflict"}`},
		{"mapper-beats-builtin", 409, "Conflict", `{"error":"conflict"}`},
		{"other", 500, "Internal Server Error", `{"error":"internal server error"}`},
	} {
		rec := do(r, "GET", "/page/"+tc.name)
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.pageBody {
			t.Errorf("page %s: %d %q, want %d %q", tc.name, rec.Code, rec.Body.String(), tc.code, tc.pageBody)
		}
		rec = do(r, "GET", "/json/"+tc.name)
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.jsonBody {
			t.Errorf("json %s: %d %q, want %d %q", tc.name, rec.Code, rec.Body.String(), tc.code, tc.jsonBody)
		}
	}
	if len(reported) != 4 {
		t.Fatalf("only 5xx errors are reported, got %d: %v", len(reported), reported)
	}
}

type mappedAuthIn struct {
	Case string `path:"case"`
}

func (in *mappedAuthIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func (in *mappedAuthIn) Authorize(context.Context) error {
	if in.Case == "ok" {
		return nil
	}
	return errFor(in.Case)
}

func TestAuthorizeErrorsAreMapped(t *testing.T) {
	r := New()
	GetPage(r, "", "/a/{case}", func(c *Ctx, in *mappedAuthIn) (*PageResult, error) { return Page(html("ok")), nil })
	for path, code := range map[string]int{"/a/ok": 200, "/a/norows": 404, "/a/other": 403} {
		if rec := do(r, "GET", path); rec.Code != code {
			t.Errorf("%s: %d, want %d", path, rec.Code, code)
		}
	}
}

func TestErrorPage(t *testing.T) {
	var gotErr error
	r := New(WithErrorPage(func(req *http.Request, status int, err error) Renderer {
		gotErr = err
		switch req.URL.Query().Get("page") {
		case "nil":
			return nil
		case "broken":
			return RenderFunc(func(context.Context, io.Writer) error { return errors.New("broken") })
		}
		return html(fmt.Sprintf("<h1>%d</h1>", status))
	}))
	GetPage(r, "", "/page/{case}", func(c *Ctx, in *errIn) (*PageResult, error) { return nil, errFor(in.Case) })
	GetHTML(r, "", "/html/{case}", func(c *Ctx, in *errIn) (Renderer, error) { return nil, errFor(in.Case) })
	PostForm(r, "", "/form", func(c *Ctx, in *plainFormIn) (*PageResult, error) { return SeeOther("/"), nil })

	for _, path := range []string{"/page/norows", "/html/norows"} {
		rec := do(r, "GET", path)
		if rec.Code != 404 || rec.Body.String() != "<h1>404</h1>" || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("%s: %d %q %v", path, rec.Code, rec.Body.String(), rec.Header())
		}
	}
	if !errors.Is(gotErr, sql.ErrNoRows) {
		t.Fatalf("error page got %v, want the original error", gotErr)
	}
	if rec := postForm(r, "/form", nil); rec.Code != 400 || rec.Body.String() != "<h1>400</h1>" {
		t.Errorf("bind error: %d %q", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"nil", "broken"} {
		rec := do(r, "GET", "/page/status?page="+q)
		if rec.Code != 418 || strings.TrimSpace(rec.Body.String()) != "short and stout" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("fallback %s: %d %q %v", q, rec.Code, rec.Body.String(), rec.Header())
		}
	}
}
