package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/crest/plugin"
)

const fakeDescribeEnv = "FLETCH_LSP_FAKE_DESCRIBE"

// The test binary doubles as an app's plugin compiler that registers
// GoShot's <CodeShot>.
func init() {
	if os.Getenv(fakeDescribeEnv) == "1" && len(os.Args) > 2 && os.Args[1] == "describe" {
		_ = json.NewEncoder(os.Stdout).Encode([]plugin.ElementSpec{{
			Tag: "CodeShot", Description: "Renders a code snippet to a syntax-highlighted PNG at build time with GoShot.",
			RawBody: true, Mode: plugin.StaticOnly, Version: "1",
			Attrs: []plugin.AttrSpec{
				{Name: "lang", Type: plugin.String, Required: true},
				{Name: "theme", Type: plugin.String, Default: "dracula"},
			},
		}})
		os.Exit(0)
	}
}

type lspClient struct {
	t    *testing.T
	w    io.Writer
	msgs chan map[string]any
	id   int
	// notes are the server notifications read while waiting for replies.
	notes []map[string]any
}

// readAll reads server messages in the background, as an editor does, so
// the server never blocks writing while the test writes.
func (c *lspClient) readAll(r *bufio.Reader) {
	defer close(c.msgs)
	for {
		hdr, err := textproto.NewReader(r).ReadMIMEHeader()
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(hdr.Get("Content-Length"))
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		c.msgs <- m
	}
}

func (c *lspClient) send(m map[string]any) {
	c.t.Helper()
	m["jsonrpc"] = "2.0"
	b, _ := json.Marshal(m)
	if _, err := fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n%s", len(b), b); err != nil {
		c.t.Fatal(err)
	}
}

func (c *lspClient) read() map[string]any {
	c.t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			c.t.Fatal("server closed its output")
		}
		return m
	case <-time.After(30 * time.Second):
		c.t.Fatal("no message from the server")
	}
	return nil
}

func (c *lspClient) call(method string, params any) any {
	c.t.Helper()
	c.id++
	c.send(map[string]any{"id": c.id, "method": method, "params": params})
	for {
		m := c.read()
		if id, ok := m["id"].(float64); ok && int(id) == c.id && m["method"] == nil {
			return m["result"]
		}
		c.notes = append(c.notes, m)
	}
}

func (c *lspClient) diagnostics() []map[string]any {
	c.t.Helper()
	for {
		for _, n := range c.notes {
			if n["method"] == "textDocument/publishDiagnostics" {
				var out []map[string]any
				for _, d := range n["params"].(map[string]any)["diagnostics"].([]any) {
					out = append(out, d.(map[string]any))
				}
				return out
			}
		}
		c.notes = append(c.notes, c.read())
	}
}

func labelsOf(res any) []string {
	var out []string
	for _, it := range res.(map[string]any)["items"].([]any) {
		out = append(out, it.(map[string]any)["label"].(string))
	}
	return out
}

// TestFletchLSPElements runs fletch lsp without gopls against the
// built-in element specs plus a third-party <CodeShot> from the app's
// compiler.
func TestFletchLSPElements(t *testing.T) {
	t.Setenv(fakeDescribeEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "views", "page.go"), []byte("package views\n\ntype Page struct{}\n"))
	page := "<f:img src=\"img/a.png\" preset=\"hero\" alt=\"A\" priority=\"maybe\" />\n<f:icon nme=\"x\" />\n<f:markdown>\n# {not crest\n</f:markdown>\n<CodeShot>x := 1</CodeShot>\n"
	uri := "file://" + filepath.ToSlash(filepath.Join(dir, "views", "page.crest"))

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- lspCmd(context.Background(), []string{"--no-gopls", "--compiler", exe}, inR, outW, io.Discard)
		outW.Close()
	}()
	c := &lspClient{t: t, w: inW, msgs: make(chan map[string]any, 64)}
	go c.readAll(bufio.NewReader(outR))
	c.call("initialize", map[string]any{"rootUri": "file://" + filepath.ToSlash(dir), "capabilities": map[string]any{}})
	c.send(map[string]any{"method": "initialized", "params": map[string]any{}})
	c.send(map[string]any{"method": "textDocument/didOpen", "params": map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "crest", "version": 1, "text": page}}})

	var msgs []string
	for _, d := range c.diagnostics() {
		if d["source"] != "crest" {
			t.Errorf("source %v", d["source"])
		}
		msgs = append(msgs, d["message"].(string))
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"attribute priority of <f:img> must be true or false",
		`unknown attribute "nme" on <f:icon>`,
		`<f:icon> is missing required attribute "name"`,
		`<CodeShot> is missing required attribute "lang"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "preset") || strings.Contains(joined, "unterminated") {
		t.Errorf("unexpected diagnostics:\n%s", joined)
	}

	at := func(text, sub string, n int) map[string]any {
		i := strings.Index(text, sub) + n
		line := strings.Count(text[:i], "\n")
		return map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]any{"line": line, "character": i - strings.LastIndex(text[:i], "\n") - 1}}
	}
	edit := func(text string) {
		c.send(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{map[string]any{"text": text}},
		}})
	}
	edit("<")
	if got := labelsOf(c.call("textDocument/completion", at("<", "<", 1))); !slices.Equal(got, []string{"f:img", "f:icon", "f:markdown", "CodeShot"}) {
		t.Fatalf("tags = %v", got)
	}
	text := `<f:img priority="`
	edit(text)
	if got := labelsOf(c.call("textDocument/completion", at(text, `"`, 1))); !slices.Equal(got, []string{"true", "false"}) {
		t.Fatalf("priority values = %v", got)
	}
	text = "<CodeShot "
	edit(text)
	if got := labelsOf(c.call("textDocument/completion", at(text, " ", 1))); !slices.Equal(got, []string{"lang", "theme"}) {
		t.Fatalf("CodeShot attributes = %v", got)
	}
	edit(page)
	hover := c.call("textDocument/hover", at(page, "f:markdown", 2)).(map[string]any)
	if v := hover["contents"].(map[string]any)["value"].(string); !strings.Contains(v, "Renders its Markdown body") {
		t.Fatalf("hover = %v", v)
	}

	c.call("shutdown", nil)
	c.send(map[string]any{"method": "exit"})
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fletch lsp did not exit")
	}
}
