package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCLILSPReadsPluginSpecs: crest lsp builds the plugin compiler from
// crest.plugins.go and serves its elements, without gopls.
func TestCLILSPReadsPluginSpecs(t *testing.T) {
	tools, _ := filepath.Abs("../..")
	crestDir, _ := filepath.Abs("../../..")
	bin := filepath.Join(t.TempDir(), "crest")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch/crest v0.4.0\n\tgithub.com/fletchhq/fletch/crest/tools v0.4.0\n)\n\n" +
			"replace github.com/fletchhq/fletch/crest => " + crestDir + "\n\nreplace github.com/fletchhq/fletch/crest/tools => " + tools + "\n",
		"crest.plugins.go": "//go:build crestbuild\n\npackage main\n\nimport (\n\t\"example.com/app/shots\"\n\t\"github.com/fletchhq/fletch/crest/tools/compilerhost\"\n)\n\nfunc main() { compilerhost.Main(compilerhost.Elements(shots.New())) }\n",
		"shots/shots.go":   strings.Replace(shot, "VERSION", "1", 1),
		"views/page.go":    "package views\n\ntype Page struct{}\n",
	})

	cmd := exec.Command(bin, "lsp", "--no-gopls")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(stdout)
	send := func(m map[string]any) {
		m["jsonrpc"] = "2.0"
		b, _ := json.Marshal(m)
		fmt.Fprintf(stdin, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	read := func() map[string]any {
		hdr, err := textproto.NewReader(r).ReadMIMEHeader()
		if err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		n, _ := strconv.Atoi(hdr.Get("Content-Length"))
		body := make([]byte, n)
		_, _ = io.ReadFull(r, body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		return m
	}
	reply := func(id int) map[string]any {
		for {
			if m := read(); m["method"] == nil && m["id"] == float64(id) {
				return m
			}
		}
	}

	uri := "file://" + filepath.ToSlash(filepath.Join(dir, "views", "page.crest"))
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"rootUri": "file://" + filepath.ToSlash(dir), "capabilities": map[string]any{}}})
	reply(1)
	send(map[string]any{"method": "textDocument/didOpen", "params": map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "crest", "version": 1, "text": "<Shot>{not parsed\n</Shot>\n<"}}})
	for {
		m := read()
		if m["method"] == "textDocument/publishDiagnostics" {
			if d := m["params"].(map[string]any)["diagnostics"].([]any); len(d) != 0 {
				t.Fatalf("raw <Shot> body or trailing < reported: %v", d)
			}
			break
		}
	}
	send(map[string]any{"id": 2, "method": "textDocument/completion", "params": map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]any{"line": 2, "character": 1}}})
	items := reply(2)["result"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["label"] != "Shot" {
		t.Fatalf("completion = %v", items)
	}
	send(map[string]any{"id": 3, "method": "shutdown"})
	reply(3)
	send(map[string]any{"method": "exit"})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("crest lsp did not exit")
	}
	if _, err := os.Stat(filepath.Join(dir, ".crest", "bin", "compiler")); err != nil {
		t.Fatalf("plugin compiler not built: %v", err)
	}
}
