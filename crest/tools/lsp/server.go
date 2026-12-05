// Package lsp is the Crest language server: a proxy in front of gopls that
// maps .crest files to their generated _crest.go code and back, plus
// completion, hover, and diagnostics for plugin elements from their
// ElementSpecs. Without gopls it still serves template diagnostics and
// plugin element features.
package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
)

// TriggerCharacters are the completion triggers the server adds to gopls's.
var TriggerCharacters = []string{"{", "<", "$", ":", " "}

type config struct {
	goplsPath   string
	goplsArgs   []string
	noGopls     bool
	specs       []plugin.ElementSpec
	compilerBin string
	logOut      io.Writer
	transport   func(ctx context.Context) (*goplsConn, error)
}

// Option configures the server.
type Option func(*config)

// WithGopls runs gopls from path with args. Default: "gopls" from PATH.
func WithGopls(path string, args ...string) Option {
	return func(c *config) { c.goplsPath, c.goplsArgs = path, args }
}

// WithoutGopls serves template diagnostics and plugin element features only.
func WithoutGopls() Option { return func(c *config) { c.noGopls = true } }

// WithElements registers element specs in process, such as built-ins.
// Specs from the compiler binary replace those with the same tag.
func WithElements(specs ...plugin.ElementSpec) Option {
	return func(c *config) { c.specs = append(c.specs, specs...) }
}

// WithCompilerBinary reads specs from `<path> describe --json` instead of
// looking for .fletch/bin/compiler or .crest/bin/compiler under the root.
func WithCompilerBinary(path string) Option { return func(c *config) { c.compilerBin = path } }

// WithLog writes the server log to w. Default: discarded.
func WithLog(w io.Writer) Option { return func(c *config) { c.logOut = w } }

type goplsConn struct {
	s     *stream
	close func() error
}

type server struct {
	cfg    config
	log    *log.Logger
	client *stream
	cache  *SourceMapCache

	gopls *goplsConn
	dead  atomic.Bool
	ids   atomic.Int64

	mu      sync.Mutex
	pending map[string]func(*message)
	specs   []plugin.ElementSpec
	comp    *compiler.Compiler
}

// Serve runs the server on in and out until the client sends exit or
// closes in.
func Serve(ctx context.Context, in io.Reader, out io.Writer, opts ...Option) error {
	s := &server{cache: newCache(), pending: map[string]func(*message){}}
	for _, o := range opts {
		o(&s.cfg)
	}
	if s.cfg.logOut == nil {
		s.cfg.logOut = io.Discard
	}
	s.log = log.New(s.cfg.logOut, "crest lsp: ", log.LstdFlags)
	s.client = newStream(in, out)
	s.setSpecs(s.cfg.specs)
	defer s.stopGopls()
	for {
		m, err := s.client.read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if s.handle(ctx, m) {
			return nil
		}
	}
}

// Run is the `crest lsp` and `fletch lsp` command: flags, then Serve on
// stdin and stdout.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, opts ...Option) int {
	fl := flag.NewFlagSet("lsp", flag.ContinueOnError)
	fl.SetOutput(stderr)
	gopls := fl.String("gopls", "", "gopls binary (default: gopls on PATH)")
	noGopls := fl.Bool("no-gopls", false, "serve without gopls")
	bin := fl.String("compiler", "", "plugin compiler whose describe --json lists element specs")
	logFile := fl.String("log", "", "write the server log to this file")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *gopls != "" {
		opts = append(opts, WithGopls(*gopls))
	}
	if *noGopls {
		opts = append(opts, WithoutGopls())
	}
	if *bin != "" {
		opts = append(opts, WithCompilerBinary(*bin))
	}
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintln(stderr, "lsp:", err)
			return 1
		}
		defer f.Close()
		opts = append(opts, WithLog(f))
	}
	if err := Serve(ctx, stdin, stdout, opts...); err != nil {
		fmt.Fprintln(stderr, "lsp:", err)
		return 1
	}
	return 0
}

func (s *server) setSpecs(specs []plugin.ElementSpec) {
	norm := make([]plugin.ElementSpec, len(specs))
	stubs := make([]plugin.ElementPlugin, len(specs))
	for i, sp := range specs {
		norm[i] = normalizeSpec(sp)
		stubs[i] = specPlugin{spec: norm[i]}
	}
	c := compiler.New(
		compiler.WithPlugins(stubs...),
		compiler.WithSink(discardSink{}),
		compiler.WithCache(noCache{}),
		compiler.WithSkipCodeGeneratedComment(true),
	)
	s.mu.Lock()
	s.specs, s.comp = norm, c
	s.mu.Unlock()
}

func (s *server) elements() ([]plugin.ElementSpec, *compiler.Compiler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.specs, s.comp
}

type discardSink struct{}

func (discardSink) Emit(context.Context, string, string, []byte) (plugin.AssetRef, error) {
	return plugin.AssetRef{}, nil
}

type noCache struct{}

func (noCache) Do(ctx context.Context, _ plugin.Key, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	return fn(ctx)
}

func (s *server) reply(id json.RawMessage, result any) {
	var raw json.RawMessage
	if result != nil {
		raw = mustJSON(result)
	}
	s.writeClient(&message{ID: id, Result: raw})
}

func (s *server) notify(method string, params any) {
	s.writeClient(&message{Method: method, Params: mustJSON(params)})
}

func (s *server) writeClient(m *message) {
	if err := s.client.write(m); err != nil {
		s.log.Printf("write to client: %v", err)
	}
}

func (s *server) hasGopls() bool { return s.gopls != nil && !s.dead.Load() }

func (s *server) sendGopls(m *message) {
	if !s.hasGopls() {
		return
	}
	if err := s.gopls.s.write(m); err != nil {
		s.log.Printf("write to gopls: %v", err)
	}
}

// callGopls sends a request to gopls and runs cb with its response.
func (s *server) callGopls(method string, params any, cb func(*message)) {
	if !s.hasGopls() {
		cb(&message{})
		return
	}
	id := strconv.FormatInt(s.ids.Add(1), 10)
	s.mu.Lock()
	s.pending[id] = cb
	s.mu.Unlock()
	s.sendGopls(&message{ID: json.RawMessage(id), Method: method, Params: mustJSON(params)})
}

// forward passes a request to gopls unchanged and its answer back.
func (s *server) forward(m *message) {
	if m.ID == nil {
		s.sendGopls(m)
		return
	}
	if !s.hasGopls() {
		s.reply(m.ID, nil)
		return
	}
	s.callGopls(m.Method, m.Params, func(r *message) {
		s.writeClient(&message{ID: m.ID, Result: r.Result, Error: r.Error})
	})
}

func (s *server) handle(ctx context.Context, m *message) (exit bool) {
	if m.isResponse() {
		s.sendGopls(m)
		return false
	}
	switch m.Method {
	case "initialize":
		s.initialize(ctx, m)
	case "shutdown":
		if s.hasGopls() {
			s.callGopls("shutdown", nil, func(*message) { s.reply(m.ID, nil) })
		} else {
			s.reply(m.ID, nil)
		}
	case "exit":
		s.sendGopls(m)
		return true
	case "textDocument/didOpen":
		s.didOpen(ctx, m)
	case "textDocument/didChange":
		s.didChange(ctx, m)
	case "textDocument/didSave":
		s.didSave(ctx, m)
	case "textDocument/didClose":
		s.didClose(m)
	case "textDocument/hover":
		s.hover(m)
	case "textDocument/completion":
		s.completion(m)
	case "textDocument/definition":
		s.definition(m)
	case "$/cancelRequest":
	default:
		if isCrestURI(paramsURI(m.Params)) {
			if m.ID != nil {
				s.reply(m.ID, nil)
			}
			return false
		}
		s.forward(m)
	}
	return false
}

func paramsURI(params json.RawMessage) string {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(params, &p)
	return p.TextDocument.URI
}

func (s *server) initialize(ctx context.Context, m *message) {
	var p map[string]any
	if err := json.Unmarshal(m.Params, &p); err != nil || p == nil {
		p = map[string]any{}
	}
	if caps, ok := p["capabilities"].(map[string]any); ok {
		if td, ok := caps["textDocument"].(map[string]any); ok {
			delete(td, "semanticTokens")
		}
	}
	s.loadSpecs(ctx, rootDir(p))
	if !s.cfg.noGopls {
		if err := s.startGopls(ctx); err != nil {
			s.log.Printf("gopls: %v", err)
			s.notify("window/logMessage", map[string]any{"type": 2, "message": "crest lsp: gopls is not available (" + err.Error() + "); Go hover, completion, definition, and type errors in templates are off"})
		}
	}
	if !s.hasGopls() {
		s.reply(m.ID, map[string]any{"capabilities": patchCapabilities(nil), "serverInfo": map[string]any{"name": "crest-lsp"}})
		return
	}
	s.callGopls("initialize", p, func(r *message) {
		if r.Error != nil {
			s.writeClient(&message{ID: m.ID, Error: r.Error})
			return
		}
		var res map[string]any
		_ = json.Unmarshal(r.Result, &res)
		if res == nil {
			res = map[string]any{}
		}
		caps, _ := res["capabilities"].(map[string]any)
		res["capabilities"] = patchCapabilities(caps)
		res["serverInfo"] = map[string]any{"name": "crest-lsp"}
		s.reply(m.ID, res)
	})
}

func rootDir(p map[string]any) string {
	if folders, ok := p["workspaceFolders"].([]any); ok && len(folders) > 0 {
		if f, ok := folders[0].(map[string]any); ok {
			if u, ok := f["uri"].(string); ok && uriToPath(u) != "" {
				return uriToPath(u)
			}
		}
	}
	if u, ok := p["rootUri"].(string); ok && uriToPath(u) != "" {
		return uriToPath(u)
	}
	if r, ok := p["rootPath"].(string); ok && r != "" {
		return r
	}
	wd, _ := os.Getwd()
	return wd
}

// patchCapabilities adds what the proxy serves for templates and removes
// what it cannot translate: gopls commands, code lenses that run them, and
// semantic tokens.
func patchCapabilities(caps map[string]any) map[string]any {
	if caps == nil {
		caps = map[string]any{}
	}
	delete(caps, "semanticTokensProvider")
	delete(caps, "executeCommandProvider")
	delete(caps, "codeLensProvider")
	caps["textDocumentSync"] = map[string]any{"openClose": true, "change": 1, "save": map[string]any{"includeText": true}}
	caps["hoverProvider"] = true
	caps["definitionProvider"] = true
	cp, _ := caps["completionProvider"].(map[string]any)
	if cp == nil {
		cp = map[string]any{}
	}
	var triggers []any
	seen := map[string]bool{}
	existing, _ := cp["triggerCharacters"].([]any)
	for _, t := range existing {
		if str, ok := t.(string); ok && !seen[str] {
			seen[str] = true
			triggers = append(triggers, str)
		}
	}
	for _, t := range TriggerCharacters {
		if !seen[t] {
			seen[t] = true
			triggers = append(triggers, t)
		}
	}
	cp["triggerCharacters"] = triggers
	caps["completionProvider"] = cp
	return caps
}

func (s *server) loadSpecs(ctx context.Context, root string) {
	bin := s.cfg.compilerBin
	if bin == "" {
		bin = findCompiler(root)
	}
	if bin == "" {
		return
	}
	described, err := describe(ctx, bin)
	if err != nil {
		s.log.Print(err)
		s.notify("window/logMessage", map[string]any{"type": 2, "message": "crest lsp: " + err.Error()})
		return
	}
	s.setSpecs(mergeSpecs(s.cfg.specs, described))
}

func (s *server) startGopls(ctx context.Context) error {
	start := s.cfg.transport
	if start == nil {
		start = s.execGopls
	}
	g, err := start(ctx)
	if err != nil {
		return err
	}
	s.gopls = g
	go s.readGopls()
	return nil
}

func (s *server) execGopls(ctx context.Context) (*goplsConn, error) {
	path := s.cfg.goplsPath
	if path == "" {
		p, err := exec.LookPath("gopls")
		if err != nil {
			return nil, err
		}
		path = p
	}
	cmd := exec.CommandContext(ctx, path, s.cfg.goplsArgs...)
	cmd.Stderr = s.cfg.logOut
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return &goplsConn{s: newStream(stdout, stdin), close: func() error {
		stdin.Close()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			return <-done
		}
	}}, nil
}

func (s *server) stopGopls() {
	if s.gopls != nil {
		s.dead.Store(true)
		_ = s.gopls.close()
	}
}

func (s *server) readGopls() {
	for {
		m, err := s.gopls.s.read()
		if err != nil {
			if !s.dead.Swap(true) {
				s.log.Printf("gopls stopped: %v", err)
			}
			s.mu.Lock()
			pending := s.pending
			s.pending = map[string]func(*message){}
			s.mu.Unlock()
			for _, cb := range pending {
				cb(&message{Error: &rpcError{Code: -32603, Message: "gopls stopped"}})
			}
			return
		}
		switch {
		case m.isResponse():
			s.mu.Lock()
			cb := s.pending[string(m.ID)]
			delete(s.pending, string(m.ID))
			s.mu.Unlock()
			if cb != nil {
				cb(m)
			}
		case m.Method == "textDocument/publishDiagnostics":
			s.goplsDiagnostics(m)
		default:
			s.writeClient(m)
		}
	}
}

func (s *server) didOpen(ctx context.Context, m *message) {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Text    string `json:"text"`
			Version int    `json:"version"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if !isCrestURI(p.TextDocument.URI) {
		s.sendGopls(m)
		return
	}
	d := s.cache.open(p.TextDocument.URI, p.TextDocument.Text, p.TextDocument.Version)
	s.refresh(ctx, d, p.TextDocument.Text)
}

func (s *server) didChange(ctx context.Context, m *message) {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Range *Range `json:"range"`
			Text  string `json:"text"`
		} `json:"contentChanges"`
	}
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.get(p.TextDocument.URI)
	if d == nil {
		if !isCrestURI(p.TextDocument.URI) {
			s.sendGopls(m)
		}
		return
	}
	var text string
	s.cache.with(func() { text = d.text; d.version = p.TextDocument.Version })
	for _, c := range p.ContentChanges {
		if c.Range == nil {
			text = c.Text
			continue
		}
		text = text[:offsetAt(text, c.Range.Start)] + c.Text + text[offsetAt(text, c.Range.End):]
	}
	s.refresh(ctx, d, text)
}

func (s *server) didSave(ctx context.Context, m *message) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Text *string `json:"text"`
	}
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.get(p.TextDocument.URI)
	if d == nil {
		if !isCrestURI(p.TextDocument.URI) {
			s.sendGopls(m)
		}
		return
	}
	var text string
	s.cache.with(func() { text = d.text })
	if p.Text != nil {
		text = *p.Text
	}
	s.refresh(ctx, d, text)
}

func (s *server) didClose(m *message) {
	uri := paramsURI(m.Params)
	if !isCrestURI(uri) {
		s.sendGopls(m)
		return
	}
	d := s.cache.close(uri)
	if d == nil {
		return
	}
	if d.goOpen {
		s.sendGopls(&message{Method: "textDocument/didClose", Params: mustJSON(map[string]any{"textDocument": map[string]any{"uri": d.goURI}})})
	}
	s.notify("textDocument/publishDiagnostics", publishDiagnostics{URI: uri, Diagnostics: []Diagnostic{}})
}

// refresh compiles text, sends gopls the Go it should see, and publishes
// the template's diagnostics.
func (s *server) refresh(ctx context.Context, d *document, text string) {
	out, diags := s.compile(ctx, d.path, text)
	var send *message
	s.cache.with(func() {
		changed := d.setText(text, out)
		d.crestDiags = diags
		if !changed || !s.hasGopls() {
			return
		}
		if !d.goOpen {
			d.goOpen, d.goVersion = true, 1
			send = &message{Method: "textDocument/didOpen", Params: mustJSON(map[string]any{
				"textDocument": map[string]any{"uri": d.goURI, "languageId": "go", "version": d.goVersion, "text": d.goText},
			})}
			return
		}
		d.goVersion++
		send = &message{Method: "textDocument/didChange", Params: mustJSON(map[string]any{
			"textDocument":   map[string]any{"uri": d.goURI, "version": d.goVersion},
			"contentChanges": []any{map[string]any{"text": d.goText}},
		})}
	})
	if send != nil {
		s.sendGopls(send)
	}
	s.publish(d)
}

// compile returns the generated code for text, or nil when it does not
// compile, and the template's own diagnostics.
func (s *server) compile(ctx context.Context, path, text string) (*compiler.Output, []Diagnostic) {
	specs, comp := s.elements()
	var diags []Diagnostic
	tree := ast.Parse(path, []byte(text), ast.WithRawTags(rawTags(specs)))
	for _, e := range tree.Errors {
		diags = append(diags, crestDiagnostic(text, "W0300", plugin.SeverityError, e.Pos.Line, e.Pos.Col, e.Msg))
	}
	out, err := comp.CompileSource(ctx, path, []byte(text))
	if err != nil {
		diags = append(diags, crestDiagnostic(text, "W0307", plugin.SeverityWarning, 1, 1, "cannot read the Go package of this template: "+err.Error()))
		return nil, diags
	}
	for _, d := range out.Diagnostics {
		if d.Code == "W0300" {
			continue
		}
		diags = append(diags, crestDiagnostic(text, d.Code, d.Severity, d.Line, d.Col, d.Message))
	}
	return out, diags
}

func crestDiagnostic(text, code string, sev plugin.Severity, line, col int, msg string) Diagnostic {
	start := lineColOffset(text, line, col)
	severity := severityError
	switch sev {
	case plugin.SeverityWarning:
		severity = severityWarning
	case plugin.SeverityInfo:
		severity = severityInfo
	}
	return Diagnostic{
		Range:    Range{Start: positionAt(text, start), End: positionAt(text, wordEnd(text, start))},
		Severity: severity, Code: code, Source: "crest", Message: msg,
	}
}

func (s *server) goplsDiagnostics(m *message) {
	var p publishDiagnostics
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.forGo(p.URI)
	if d == nil {
		s.writeClient(m)
		return
	}
	s.cache.with(func() { d.goDiags = p.Diagnostics })
	s.publish(d)
}

// publish sends the template's diagnostics: its own, then gopls's for the
// generated code, mapped back. gopls findings outside template
// expressions are left out; they are about generated code.
func (s *server) publish(d *document) {
	p := publishDiagnostics{URI: d.uri, Diagnostics: []Diagnostic{}}
	s.cache.with(func() {
		p.Diagnostics = append(p.Diagnostics, d.crestDiags...)
		seen := map[string]bool{}
		for _, g := range d.goDiags {
			r, ok := d.goRangeToCrest(g.Range)
			if !ok {
				continue
			}
			key := fmt.Sprintf("%v|%s", r, g.Message)
			if seen[key] {
				continue
			}
			seen[key] = true
			g.Range = r
			if g.Source == "" {
				g.Source = "go"
			}
			p.Diagnostics = append(p.Diagnostics, g)
		}
		v := d.version
		p.Version = &v
	})
	s.notify("textDocument/publishDiagnostics", p)
}

// goRequest translates a template position to the generated Go file. ok
// is false when the position is not inside a mapped expression or gopls
// has no copy of the file.
func (s *server) goRequest(d *document, pos Position) (map[string]any, bool) {
	var params map[string]any
	s.cache.with(func() {
		if !d.goOpen {
			return
		}
		g, ok := d.toGo(offsetAt(d.text, pos))
		if !ok {
			return
		}
		params = map[string]any{
			"textDocument": map[string]any{"uri": d.goURI},
			"position":     positionAt(d.goText, g),
		}
	})
	return params, params != nil
}

func (s *server) hover(m *message) {
	var p textDocumentPosition
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.get(p.TextDocument.URI)
	if d == nil {
		s.forward(m)
		return
	}
	specs, _ := s.elements()
	var text string
	s.cache.with(func() { text = d.text })
	if doc, rng, ok := elementHover(specs, text, offsetAt(text, p.Position)); ok {
		s.reply(m.ID, map[string]any{"contents": markupContent{Kind: "markdown", Value: doc}, "range": rng})
		return
	}
	params, ok := s.goRequest(d, p.Position)
	if !ok || !s.hasGopls() {
		s.reply(m.ID, nil)
		return
	}
	s.callGopls(m.Method, params, func(r *message) {
		var res map[string]any
		if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || res == nil {
			s.reply(m.ID, nil)
			return
		}
		s.cache.with(func() {
			if !mapRangeField(d, res, "range") {
				delete(res, "range")
			}
		})
		s.reply(m.ID, res)
	})
}

func (s *server) completion(m *message) {
	var p textDocumentPosition
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.get(p.TextDocument.URI)
	if d == nil {
		s.forward(m)
		return
	}
	specs, _ := s.elements()
	var text string
	s.cache.with(func() { text = d.text })
	off := offsetAt(text, p.Position)
	c := cursorAt(text, off, rawTags(specs))
	if c.kind != cursorExpr {
		list, _ := elementCompletion(specs, text, off, c)
		s.reply(m.ID, list)
		return
	}
	params, ok := s.goRequest(d, p.Position)
	if !ok || !s.hasGopls() {
		s.reply(m.ID, completionList{Items: []completionItem{}})
		return
	}
	s.callGopls(m.Method, params, func(r *message) {
		var res any
		if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || res == nil {
			s.reply(m.ID, completionList{Items: []completionItem{}})
			return
		}
		items, _ := res.([]any)
		if list, ok := res.(map[string]any); ok {
			items, _ = list["items"].([]any)
		}
		s.cache.with(func() {
			for _, it := range items {
				if item, ok := it.(map[string]any); ok {
					mapCompletionItem(d, item)
				}
			}
		})
		s.reply(m.ID, res)
	})
}

// mapCompletionItem moves an item's edits from Go to the template, dropping
// edits that land outside it, such as added imports.
func mapCompletionItem(d *document, item map[string]any) {
	delete(item, "command")
	if te, ok := item["textEdit"].(map[string]any); ok {
		mapped := true
		for _, field := range []string{"range", "insert", "replace"} {
			if _, has := te[field]; has && !mapRangeField(d, te, field) {
				mapped = false
			}
		}
		if !mapped {
			delete(item, "textEdit")
			if _, has := item["insertText"]; !has {
				item["insertText"] = te["newText"]
			}
		}
	}
	if edits, ok := item["additionalTextEdits"].([]any); ok {
		var kept []any
		for _, e := range edits {
			if em, ok := e.(map[string]any); ok && mapRangeField(d, em, "range") {
				kept = append(kept, em)
			}
		}
		if len(kept) == 0 {
			delete(item, "additionalTextEdits")
		} else {
			item["additionalTextEdits"] = kept
		}
	}
}

func (s *server) definition(m *message) {
	var p textDocumentPosition
	_ = json.Unmarshal(m.Params, &p)
	d := s.cache.get(p.TextDocument.URI)
	if d == nil {
		s.forward(m)
		return
	}
	params, ok := s.goRequest(d, p.Position)
	if !ok || !s.hasGopls() {
		s.reply(m.ID, nil)
		return
	}
	s.callGopls(m.Method, params, func(r *message) {
		var res any
		if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || res == nil {
			s.reply(m.ID, nil)
			return
		}
		list, isList := res.([]any)
		if !isList {
			list = []any{res}
		}
		var out []any
		s.cache.with(func() {
			for _, l := range list {
				loc, ok := l.(map[string]any)
				if ok && s.mapLocation(d, loc) {
					out = append(out, loc)
				}
			}
		})
		if out == nil {
			out = []any{}
		}
		s.reply(m.ID, out)
	})
}

// mapLocation rewrites a Location or LocationLink that points into a
// generated file to its template. The cache lock is held.
func (s *server) mapLocation(from *document, loc map[string]any) bool {
	uriField, rangeFields := "uri", []string{"range"}
	if _, ok := loc["targetUri"]; ok {
		uriField, rangeFields = "targetUri", []string{"targetRange", "targetSelectionRange"}
		if _, has := loc["originSelectionRange"]; has && !mapRangeField(from, loc, "originSelectionRange") {
			delete(loc, "originSelectionRange")
		}
	}
	uri, _ := loc[uriField].(string)
	target := s.cache.byGo[uri]
	if target == nil {
		return true
	}
	for _, f := range rangeFields {
		if !mapRangeField(target, loc, f) {
			return false
		}
	}
	loc[uriField] = target.uri
	return true
}

// mapRangeField maps obj[field], a range in d's Go text, to the template.
func mapRangeField(d *document, obj map[string]any, field string) bool {
	raw, err := json.Marshal(obj[field])
	if err != nil {
		return false
	}
	var r Range
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	cr, ok := d.goRangeToCrest(r)
	if !ok {
		return false
	}
	obj[field] = cr
	return true
}
