package router

import (
	"fmt"
	"testing"
)

type notFoundErr struct{ found bool }

func (e notFoundErr) Error() string  { return "row missing: secret detail" }
func (e notFoundErr) NotFound() bool { return !e.found }

func TestNotFoundErrorsAre404(t *testing.T) {
	r := New()
	GetJSON(r, "", "/json", func(*Ctx, *unauthorized) (int, error) {
		return 0, fmt.Errorf("load listing: %w", notFoundErr{})
	})
	GetJSON(r, "", "/json-false", func(*Ctx, *unauthorized) (int, error) { return 0, notFoundErr{found: true} })
	GetPage(r, "", "/page", func(*Ctx, *unauthorized) (*PageResult, error) {
		return nil, fmt.Errorf("load listing: %w", notFoundErr{})
	})
	GetPage(r, "", "/page-status", func(*Ctx, *unauthorized) (*PageResult, error) {
		return nil, &StatusError{Status: 410, Message: "gone", Err: notFoundErr{}}
	})
	for path, want := range map[string]struct {
		code int
		body string
	}{
		"/json":        {404, `{"error":"not found"}`},
		"/json-false":  {500, `{"error":"internal server error"}`},
		"/page":        {404, "Not Found\n"},
		"/page-status": {410, "gone\n"},
	} {
		rec := do(r, "GET", path)
		if rec.Code != want.code || rec.Body.String() != want.body {
			t.Errorf("%s = %d %q, want %d %q", path, rec.Code, rec.Body.String(), want.code, want.body)
		}
	}
}
