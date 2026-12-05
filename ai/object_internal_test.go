package ai

import "testing"

func TestCompleteJSON(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{`, `{}`},
		{`{"na`, `{}`},
		{`{"name"`, `{}`},
		{`{"name":`, `{}`},
		{`{"name": "Par`, `{"name": "Par"}`},
		{`{"name": "Paris",`, `{"name": "Paris"}`},
		{`{"name": "Paris", "tags": ["a", "b`, `{"name": "Paris", "tags": ["a", "b"]}`},
		{`{"n": 12`, `{}`},
		{`{"n": 12,`, `{"n": 12}`},
		{`{"n": tru`, `{}`},
		{`{"a": {"b": [1, 2`, `{"a": {"b": [1]}}`},
		{`{"s": "x\`, `{"s": "x"}`},
		{`{"s": "\u00e`, `{"s": ""}`},
		{`[1, 2]`, `[1, 2]`},
		{`{"a":1}`, `{"a":1}`},
	} {
		got, ok := completeJSON(c.in)
		if !ok || got != c.want {
			t.Errorf("completeJSON(%q) = %q, %v; want %q", c.in, got, ok, c.want)
		}
	}
	if _, ok := completeJSON(""); ok {
		t.Error("empty input completed")
	}
}
