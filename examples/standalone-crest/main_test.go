package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, target string) (*http.Response, string) {
	t.Helper()
	srv := httptest.NewServer(newMux())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + target)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestRendersComponent(t *testing.T) {
	res, body := get(t, "/")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("status %d, type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	for _, want := range []string{`<section class="counter">`, "<h1>Counter</h1>", "Count: 0", "<li>crest</li>", "<li>net/http</li>", `<p class="zero">at zero</p>`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "data-f") || strings.Contains(body, "<!--f") {
		t.Errorf("plain render leaked live markup:\n%s", body)
	}
}

func TestComponentSlots(t *testing.T) {
	_, body := get(t, "/")
	for _, want := range []string{
		`<div class="panel" data-tone="muted"><h2>Tags</h2>`,
		`<div class="panel" data-tone="plain"><h2>Untitled</h2><p>no title</p></div>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
}

func TestDynamicValues(t *testing.T) {
	_, body := get(t, "/?n=7&label=Clicks")
	for _, want := range []string{"<h1>Clicks</h1>", "Count: 7", `<p class="positive">positive</p>`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "at zero") {
		t.Errorf("else branch rendered:\n%s", body)
	}
}

func TestEscapesHTML(t *testing.T) {
	_, body := get(t, "/?label=%3Cscript%3Ealert(1)%3C/script%3E")
	if strings.Contains(body, "<script>") {
		t.Fatalf("label not escaped:\n%s", body)
	}
	if !strings.Contains(body, "<h1>&lt;script&gt;alert(1)&lt;/script&gt;</h1>") {
		t.Fatalf("escaped label missing:\n%s", body)
	}
}
