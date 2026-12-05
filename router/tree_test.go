package router

import (
	"net/http"
	"testing"
)

func capture(got *string, names ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		*got = ""
		for _, n := range names {
			*got += n + "=" + req.PathValue(n) + ";"
		}
		_, _ = w.Write([]byte(req.Pattern))
	})
}

func TestCatchAllSuffixAndConstraints(t *testing.T) {
	r := New()
	var got string
	r.Handle("GET", "/storage/{key...}", capture(&got, "key"), WithName("file"))
	r.Handle("GET", "/storage/public/logo.png", capture(&got))
	r.Handle("GET", "/storage/{area}", capture(&got, "area"))
	r.Handle("GET", "/rt/o/{token}.gif", capture(&got, "token"), WithName("pixel"))
	r.Handle("GET", "/exports/{id:[0-9]+}.csv", capture(&got, "id"))
	r.Handle("GET", "/exports/{id:[0-9]+}", capture(&got, "id"), WithName("export"))
	r.Handle("GET", "/exports/{slug}", capture(&got, "slug"))
	r.Handle("GET", "/{token}.ics", capture(&got, "token"))
	r.Handle("GET", "/codes/{code:[A-Z]{3}}", capture(&got, "code"))

	tests := []struct {
		path string
		code int
		want string
	}{
		{"/storage/agents/photos/x.jpg", 200, "key=agents/photos/x.jpg;"},
		{"/storage/public/logo.png", 200, ""},
		{"/storage/public/other.png", 200, "key=public/other.png;"},
		{"/storage/one", 200, "area=one;"},
		{"/storage/", 404, ""},
		{"/rt/o/abc.gif", 200, "token=abc;"},
		{"/rt/o/.gif", 404, ""},
		{"/rt/o/abc.png", 404, ""},
		{"/exports/42.csv", 200, "id=42;"},
		{"/exports/42", 200, "id=42;"},
		{"/exports/latest", 200, "slug=latest;"},
		{"/exports/ab.csv", 200, "slug=ab.csv;"},
		{"/feed.ics", 200, "token=feed;"},
		{"/codes/ABC", 200, "code=ABC;"},
		{"/codes/ABCD", 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got = ""
			rec := do(r, "GET", tt.path)
			if rec.Code != tt.code {
				t.Fatalf("status = %d, want %d", rec.Code, tt.code)
			}
			if got != tt.want {
				t.Fatalf("params = %q, want %q", got, tt.want)
			}
		})
	}

	for _, tt := range []struct {
		name  string
		pairs []string
		want  string
	}{
		{"file", []string{"key", "agents/my photos/x.jpg"}, "/storage/agents/my%20photos/x.jpg"},
		{"pixel", []string{"token", "t 1"}, "/rt/o/t%201.gif"},
		{"export", []string{"id", "7"}, "/exports/7"},
	} {
		if got, err := r.URL(tt.name, tt.pairs...); err != nil || got != tt.want {
			t.Errorf("URL(%q) = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	if _, err := r.URL("export", "id", "x"); err == nil {
		t.Error("URL should reject a value that fails the constraint")
	}
}

func TestTypedCatchAllBinding(t *testing.T) {
	r := New()
	GetText(r, "", "/files/{key...}", func(c *Ctx, in *keyIn) (string, error) { return in.Key, nil })
	if got := do(r, "GET", "/files/a/b/c.txt").Body.String(); got != "a/b/c.txt" {
		t.Fatalf("got %q", got)
	}
}

type keyIn struct {
	Public
	Key string `path:"key"`
}

func (in *keyIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestPatternErrors(t *testing.T) {
	for _, p := range []string{
		"/a/{rest...}/b",
		"/a/{rest...}.txt",
		"/a/{rest...:x}",
		"/a/{id:}",
		"/a/{id:[}",
		"/a/{x}.{y}",
		"/a/x{id}",
		"/a/{...}",
	} {
		if _, err := parsePattern(p); err == nil {
			t.Errorf("parsePattern(%q) should fail", p)
		}
	}
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic", name)
			}
		}()
		fn()
	}
	mustPanic("same constraint, other name", func() {
		r := New()
		r.Handle("GET", "/a/{id:[0-9]+}", echo(""))
		r.Handle("GET", "/a/{n:[0-9]+}/x", echo(""))
	})
	mustPanic("two catch-alls", func() {
		r := New()
		r.Handle("GET", "/a/{p...}", echo(""))
		r.Handle("GET", "/a/{q...}", echo(""))
	})
}

func TestMatchWithSuffixDoesNotAllocate(t *testing.T) {
	root := &node{}
	rt := &route{info: RouteInfo{Method: "GET", Pattern: "/o/{token}.gif"}}
	if err := root.insert("/o/{token}.gif", rt); err != nil {
		t.Fatal(err)
	}
	c := new(Ctx)
	allocs := testing.AllocsPerRun(100, func() {
		c.nparams = 0
		if root.find("/o/abc.gif", c) != rt {
			t.Fatal("no match")
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}
