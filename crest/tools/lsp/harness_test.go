package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/crest/plugin"
)

// codeShotSpec is the spec GoShot's <CodeShot> plugin registers; the fake
// compiler below prints it the way compilerhost's describe --json does.
var codeShotSpec = plugin.ElementSpec{
	Tag: "CodeShot", Description: "Renders a code snippet to a syntax-highlighted PNG at build time with GoShot.",
	RawBody: true, Mode: plugin.StaticOnly, Version: "1",
	Attrs: []plugin.AttrSpec{
		{Name: "lang", Type: plugin.String, Required: true, Doc: "Chroma lexer name, such as go or html"},
		{Name: "theme", Type: plugin.String, Default: "dracula", Doc: "Chroma theme name"},
		{Name: "format", Type: plugin.Enum, Enum: []string{"png"}, Default: "png"},
		{Name: "alt", Type: plugin.String, Doc: "defaults to the first line of the snippet"},
	},
}

const fakeDescribeEnv = "CREST_LSP_FAKE_DESCRIBE"

func init() {
	if os.Getenv(fakeDescribeEnv) == "1" && len(os.Args) > 1 && os.Args[len(os.Args)-2] == "describe" {
		_ = json.NewEncoder(os.Stdout).Encode([]plugin.ElementSpec{codeShotSpec})
		os.Exit(0)
	}
}

// fakeCompiler returns a plugin compiler path whose describe --json lists
// <CodeShot>: this test binary, switched by an environment variable.
func fakeCompiler(t *testing.T) string {
	t.Helper()
	t.Setenv(fakeDescribeEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// testClient drives a server over in-process pipes like an editor.
type testClient struct {
	t    *testing.T
	s    *stream
	done chan struct{}
	err  error

	mu      sync.Mutex
	cond    *sync.Cond
	nextID  int
	replies map[string]*message
	notes   []*message
}

func startServer(t *testing.T, opts ...Option) *testClient {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	c := &testClient{t: t, s: newStream(cr, cw), done: make(chan struct{}), replies: map[string]*message{}}
	c.cond = sync.NewCond(&c.mu)
	go func() {
		c.err = Serve(context.Background(), sr, sw, opts...)
		sw.Close()
		close(c.done)
	}()
	go c.readLoop()
	t.Cleanup(func() {
		cw.Close()
		select {
		case <-c.done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})
	return c
}

func (c *testClient) readLoop() {
	for {
		m, err := c.s.read()
		if err != nil {
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
			return
		}
		switch {
		case m.isResponse():
			c.mu.Lock()
			c.replies[string(m.ID)] = m
			c.cond.Broadcast()
			c.mu.Unlock()
		case m.ID != nil:
			go func() { _ = c.s.write(&message{ID: m.ID, Result: answerServerRequest(m)}) }()
		default:
			c.mu.Lock()
			c.notes = append(c.notes, m)
			c.cond.Broadcast()
			c.mu.Unlock()
		}
	}
}

// answerServerRequest answers what gopls asks an editor.
func answerServerRequest(m *message) json.RawMessage {
	if m.Method == "workspace/configuration" {
		var p struct {
			Items []any `json:"items"`
		}
		_ = json.Unmarshal(m.Params, &p)
		out := make([]any, len(p.Items))
		for i := range out {
			out[i] = map[string]any{}
		}
		return mustJSON(out)
	}
	return nil
}

func (c *testClient) notify(method string, params any) {
	c.t.Helper()
	if err := c.s.write(&message{Method: method, Params: mustJSON(params)}); err != nil {
		c.t.Fatal(err)
	}
}

func (c *testClient) request(method string, params any, into any) {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := fmt.Sprint(c.nextID)
	c.mu.Unlock()
	if err := c.s.write(&message{ID: json.RawMessage(id), Method: method, Params: mustJSON(params)}); err != nil {
		c.t.Fatal(err)
	}
	m := c.waitFor(func() *message { return c.replies[id] }, 60*time.Second)
	if m == nil {
		c.t.Fatalf("no reply to %s", method)
	}
	if m.Error != nil {
		c.t.Fatalf("%s: %s", method, m.Error.Message)
	}
	if into != nil {
		if err := json.Unmarshal(m.Result, into); err != nil {
			c.t.Fatalf("%s result %s: %v", method, m.Result, err)
		}
	}
}

func (c *testClient) waitFor(find func() *message, timeout time.Duration) *message {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer timer.Stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if m := find(); m != nil {
			return m
		}
		if time.Now().After(deadline) {
			return nil
		}
		c.cond.Wait()
	}
}

// diagnostics waits for the newest diagnostics of uri that satisfy ok.
func (c *testClient) diagnostics(uri string, ok func([]Diagnostic) bool) []Diagnostic {
	c.t.Helper()
	var last []Diagnostic
	m := c.waitFor(func() *message {
		for i := len(c.notes) - 1; i >= 0; i-- {
			n := c.notes[i]
			if n.Method != "textDocument/publishDiagnostics" {
				continue
			}
			var p publishDiagnostics
			_ = json.Unmarshal(n.Params, &p)
			if p.URI != uri {
				continue
			}
			last = p.Diagnostics
			if ok(p.Diagnostics) {
				return n
			}
			return nil
		}
		return nil
	}, 60*time.Second)
	if m == nil {
		c.t.Fatalf("no matching diagnostics for %s; last: %+v", uri, last)
	}
	return last
}

func (c *testClient) initialize(root string) map[string]any {
	c.t.Helper()
	var res map[string]any
	c.request("initialize", map[string]any{
		"processId": nil,
		"rootUri":   pathToURI(root),
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"semanticTokens": map[string]any{"requests": map[string]any{"full": true}},
				"hover":          map[string]any{"contentFormat": []string{"markdown", "plaintext"}},
			},
			"workspace": map[string]any{"configuration": true},
		},
		"workspaceFolders": []any{map[string]any{"uri": pathToURI(root), "name": "app"}},
	}, &res)
	c.notify("initialized", map[string]any{})
	return res
}

func (c *testClient) open(uri, text string) {
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "crest", "version": 1, "text": text}})
}

func (c *testClient) change(uri string, version int, text string) {
	c.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": version},
		"contentChanges": []any{map[string]any{"text": text}},
	})
}

func (c *testClient) shutdown() {
	c.request("shutdown", nil, nil)
	c.notify("exit", nil)
	select {
	case <-c.done:
		if c.err != nil {
			c.t.Fatal(c.err)
		}
	case <-time.After(15 * time.Second):
		c.t.Fatal("server did not exit")
	}
}

func at(uri string, p Position) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": uri}, "position": p}
}

// posOf is the position of the n-th byte of the first occurrence of sub.
func posOf(t *testing.T, text, sub string, n int) Position {
	t.Helper()
	i := strings.Index(text, sub)
	if i < 0 {
		t.Fatalf("%q not in text", sub)
	}
	return positionAt(text, i+n)
}

func rangeOf(t *testing.T, text, sub string) Range {
	t.Helper()
	i := strings.Index(text, sub)
	if i < 0 {
		t.Fatalf("%q not in text", sub)
	}
	return Range{Start: positionAt(text, i), End: positionAt(text, i+len(sub))}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
