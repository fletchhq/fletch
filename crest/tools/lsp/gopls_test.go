package lsp

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestRealGopls runs the proxy in front of a real gopls. It skips when
// gopls is not on PATH unless FLETCH_REQUIRE_GOPLS=1.
func TestRealGopls(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		if os.Getenv("FLETCH_REQUIRE_GOPLS") == "1" {
			t.Fatal("FLETCH_REQUIRE_GOPLS=1 but gopls is not on PATH")
		}
		t.Skip("gopls not on PATH")
	}
	crestDir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":        "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/crest v0.0.0\n\nreplace github.com/fletchhq/fletch/crest => " + crestDir + "\n",
		"views/view.go": viewGo,
	})
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOTOOLCHAIN", "local")

	logs := &lockedBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server log:\n%s", logs.String())
		}
	})
	c := startServer(t, WithGopls(gopls), WithLog(logs))
	c.initialize(dir)
	uri := pathToURI(filepath.Join(dir, "views", "view.crest"))
	text := "<h1>{v.Title}</h1>\n<ul>{for _, it := range v.Items key it}<li>{it}</li>{/for}</ul>\n<p>{v.Nmae}</p>\n"
	c.open(uri, text)

	diags := c.diagnostics(uri, func(d []Diagnostic) bool {
		return slices.ContainsFunc(d, func(x Diagnostic) bool { return strings.Contains(x.Message, "Nmae") })
	})
	for _, d := range diags {
		if !strings.Contains(d.Message, "Nmae") {
			t.Errorf("unexpected diagnostic %+v", d)
			continue
		}
		if d.Range != rangeOf(t, text, "Nmae") {
			t.Errorf("gopls diagnostic at %+v, want %+v: %s", d.Range, rangeOf(t, text, "Nmae"), d.Message)
		}
	}

	var h hoverResult
	c.request("textDocument/hover", at(uri, posOf(t, text, "Title", 2)), &h)
	if !strings.Contains(h.Contents.Value, "Title string") || h.Range == nil || *h.Range != rangeOf(t, text, "Title") {
		t.Fatalf("hover = %+v", h)
	}
	c.request("textDocument/hover", at(uri, posOf(t, text, "{it}", 1)), &h)
	if !strings.Contains(h.Contents.Value, "it string") {
		t.Fatalf("hover on loop variable = %+v", h)
	}

	var locs []Location
	c.request("textDocument/definition", at(uri, posOf(t, text, "Items", 1)), &locs)
	if len(locs) != 1 || locs[0].URI != pathToURI(filepath.Join(dir, "views", "view.go")) || locs[0].Range.Start.Line != 5 {
		t.Fatalf("definition = %+v", locs)
	}
	c.request("textDocument/definition", at(uri, posOf(t, text, "{it}", 1)), &locs)
	if len(locs) != 1 || locs[0].URI != uri || locs[0].Range != rangeOf(t, text, "it :=").withLen(2) {
		t.Fatalf("definition of loop variable = %+v, want %+v", locs, rangeOf(t, text, "it :=").withLen(2))
	}

	typing := strings.Replace(text, "{v.Title}", "{v.}", 1)
	c.change(uri, 2, typing)
	c.diagnostics(uri, func(d []Diagnostic) bool {
		return slices.ContainsFunc(d, func(x Diagnostic) bool { return x.Source == "crest" })
	})
	var list struct {
		Items []struct {
			Label string `json:"label"`
		} `json:"items"`
	}
	c.request("textDocument/completion", at(uri, posOf(t, typing, "v.}", 2)), &list)
	var labels []string
	for _, it := range list.Items {
		labels = append(labels, it.Label)
	}
	for _, want := range []string{"Title", "Name", "Items"} {
		if !slices.Contains(labels, want) {
			t.Fatalf("completion after v. = %v, missing %s", labels, want)
		}
	}
	c.shutdown()
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
