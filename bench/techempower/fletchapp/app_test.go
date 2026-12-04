package fletchapp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/bench/techempower/fletchapp"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
)

func newHandler(t *testing.T) http.Handler {
	t.Helper()
	store := fletchapp.NewMemStore()
	app := fletchapp.New(store)
	if err := fletchapp.WarmCache(context.Background(), app, store); err != nil {
		t.Fatal(err)
	}
	return app.Handler()
}

func get(t *testing.T, h http.Handler, target, contentType string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", target, rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, contentType) {
		t.Errorf("%s: Content-Type %q, want %q", target, ct, contentType)
	}
	if rec.Header().Get("Server") == "" {
		t.Errorf("%s: no Server header", target)
	}
	return rec.Body.String()
}

func TestPlaintextAndJSON(t *testing.T) {
	h := newHandler(t)
	if b := get(t, h, "/plaintext", "text/plain"); b != tfb.HelloWorld {
		t.Errorf("/plaintext = %q", b)
	}
	if b := get(t, h, "/json", "application/json"); b != `{"message":"Hello, World!"}` {
		t.Errorf("/json = %q", b)
	}
}

func TestWorldListsClampTheCount(t *testing.T) {
	h := newHandler(t)
	for _, path := range []string{"/queries?queries=", "/updates?queries=", "/cached-worlds?count="} {
		for param, want := range map[string]int{"": 1, "foo": 1, "0": 1, "20": 20, "501": 500} {
			var ws []tfb.World
			if err := json.Unmarshal([]byte(get(t, h, path+param, "application/json")), &ws); err != nil {
				t.Fatalf("%s%s: %v", path, param, err)
			}
			if len(ws) != want {
				t.Errorf("%s%s: %d worlds, want %d", path, param, len(ws), want)
			}
			for _, w := range ws {
				if w.ID < 1 || w.ID > tfb.WorldRows || w.RandomNumber < 1 {
					t.Errorf("%s%s: bad world %+v", path, param, w)
				}
			}
		}
	}
}

func TestFortunesAreSortedAndEscaped(t *testing.T) {
	body := get(t, newHandler(t), "/fortunes", "text/html; charset=utf-8")
	if strings.Contains(body, "<script>") {
		t.Error("the <script> fortune is not escaped")
	}
	first := "<tr><td>11</td><td>&lt;script&gt;alert(&#34;This should not be displayed in a browser alert box.&#34;);&lt;/script&gt;</td></tr>"
	extra := "<tr><td>0</td><td>Additional fortune added at request time.</td></tr>"
	last := "<tr><td>12</td><td>フレームワークのベンチマーク</td></tr>"
	i, j, k := strings.Index(body, first), strings.Index(body, extra), strings.Index(body, last)
	if i < 0 || j < 0 || k < 0 || i >= j || j >= k {
		t.Errorf("fortunes missing or out of order:\n%s", body)
	}
}

func TestCachedWorldsMatchTheStore(t *testing.T) {
	store := fletchapp.NewMemStore()
	app := fletchapp.New(store)
	if err := fletchapp.WarmCache(context.Background(), app, store); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.CachedWorlds(context.Background())
	var ws []tfb.World
	if err := json.Unmarshal([]byte(get(t, app.Handler(), "/cached-worlds?count=500", "application/json")), &ws); err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w != rows[w.ID-1] {
			t.Fatalf("cached %+v, store has %+v", w, rows[w.ID-1])
		}
	}
}
