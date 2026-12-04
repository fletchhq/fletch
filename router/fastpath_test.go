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
	if len(v) != 1 {
		t.Fatalf("got %v", v)
	}
	at, err := http.ParseTime(v[0])
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(at); d < -time.Second || d > 2*time.Second {
		t.Fatalf("date %s is %v from now", v[0], d)
	}
	if again := HTTPDate(); &again[0] != &v[0] && again[0] == v[0] {
		t.Fatal("same second formatted twice")
	}
}
