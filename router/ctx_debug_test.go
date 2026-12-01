//go:build fletchdebug

package router

import (
	"net/http/httptest"
	"testing"
)

func TestReleasedCtxPanics(t *testing.T) {
	type in struct{ Public }
	var kept *Ctx
	r := New()
	GetJSON(r, "/x/{id}", func(c *Ctx, _ *in) (string, error) {
		kept = c
		return c.Param("id"), nil
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/x/1", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on released Ctx")
		}
	}()
	kept.Param("id")
}
