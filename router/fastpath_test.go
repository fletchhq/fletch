package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestJSONMatchesMarshal(t *testing.T) {
	type world struct {
		ID           int32  `json:"id"`
		RandomNumber int32  `json:"randomNumber"`
		Note         string `json:"note,omitempty"`
	}
	values := []any{
		nil,
		world{ID: 1, RandomNumber: 2},
		[]world{{ID: 3, Note: "<b>&</b>"}},
		map[string]any{"z": 1, "a": []int(nil)},
		"line\u2028sep",
		json.RawMessage("[\"\u2028\"]"),
		json.RawMessage(`{"id":1,"randomNumber":2}`),
		json.RawMessage(`{ "spaced" : [1, 2] }`),
		json.RawMessage(`{"html":"<script>"}`),
		json.RawMessage(`[" "]`),
		json.RawMessage(nil),
	}
	for _, v := range values {
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		c := &Ctx{w: w, r: httptest.NewRequest(http.MethodGet, "/", nil)}
		if err := c.JSON(http.StatusOK, v); err != nil {
			t.Fatalf("%#v: %v", v, err)
		}
		if got := w.Body.String(); got != string(want) {
			t.Errorf("%#v: got %s, want %s", v, got, want)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("content type %q", ct)
		}
	}
}

func TestJSONInvalidRawWritesNothing(t *testing.T) {
	w := httptest.NewRecorder()
	c := &Ctx{w: w, r: httptest.NewRequest(http.MethodGet, "/", nil)}
	if err := c.JSON(http.StatusOK, json.RawMessage(`{"a":`)); err == nil {
		t.Fatal("invalid raw JSON accepted")
	}
	if w.Body.Len() != 0 {
		t.Fatalf("wrote %q", w.Body.String())
	}
}

func TestHTTPDate(t *testing.T) {
	v := HTTPDate()
	at, err := http.ParseTime(v)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(at); d < -time.Second || d > 2*time.Second {
		t.Fatalf("date %s is %v from now", v, d)
	}
}

func TestContentTypeNotShared(t *testing.T) {
	type out struct {
		OK bool `json:"ok"`
	}
	for _, tc := range []struct {
		name  string
		route func(*Router)
		want  string
	}{
		{"json", func(r *Router) {
			GetJSON(r, "j", "/", func(*Ctx, *publicIn) (out, error) { return out{true}, nil })
		}, "application/json"},
		{"text", func(r *Router) {
			GetText(r, "t", "/", func(*Ctx, *publicIn) (string, error) { return "hi", nil })
		}, "text/plain; charset=utf-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := New(), New()
			tc.route(first)
			tc.route(second)
			w := httptest.NewRecorder()
			first.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
			w.Header()["Content-Type"][0] = "application/vnd.qa+json"
			for _, r := range []*Router{first, second} {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
				if got := w.Header().Get("Content-Type"); got != tc.want {
					t.Fatalf("content type %q leaked from another response, want %q", got, tc.want)
				}
			}
		})
	}
}
