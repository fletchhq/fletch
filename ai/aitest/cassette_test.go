package aitest_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai/aitest"
)

func TestCassetteRecordThenReplay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-secret" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Set-Cookie", "x=y")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "c.json")

	t.Run("record", func(t *testing.T) {
		t.Setenv("AI_RECORD", "1")
		c := aitest.NewCassette(t, path)
		req, _ := http.NewRequest("POST", srv.URL+"/v1/x?key=sk-secret&alt=sse", strings.NewReader(`{"a":1}`))
		req.Header.Set("Authorization", "Bearer sk-secret")
		res, err := c.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if string(b) != `{"ok":true}` {
			t.Fatalf("body = %s", b)
		}
	})
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "sk-secret") || strings.Contains(string(saved), "Set-Cookie") {
		t.Fatalf("cassette leaks a secret or an unkept header:\n%s", saved)
	}
	if !strings.Contains(string(saved), `"path": "/v1/x?alt=sse"`) {
		t.Fatalf("cassette path:\n%s", saved)
	}

	t.Run("replay", func(t *testing.T) {
		c := aitest.NewCassette(t, path)
		res, err := c.Client().Post("http://unused.invalid/v1/x?alt=sse&key=other", "application/json", strings.NewReader(`{"a":2}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if string(b) != `{"ok":true}` || res.Header.Get("Retry-After") != "3" {
			t.Fatalf("replayed %s %v", b, res.Header)
		}
		if got := string(c.Requests()[0]); got != `{"a":2}` {
			t.Errorf("captured request = %s", got)
		}
		if _, err := c.Client().Get("http://unused.invalid/v1/x"); err == nil {
			t.Error("replay past the end succeeded")
		}
	})
}
