package lsp

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
)

// fakeGopls answers like gopls from the Go text it was sent: hover and
// definition name the identifier at the position, completion offers
// "Name" over the word before the position, and every "Nmae" is an error.
type fakeGopls struct {
	mu       sync.Mutex
	texts    map[string]string
	opens    map[string]int
	changes  map[string]int
	initCaps map[string]any
	s        *stream
	realGo   string
}

func withFakeGopls(t *testing.T, realGo string) (*fakeGopls, Option) {
	t.Helper()

	f := &fakeGopls{texts: map[string]string{}, opens: map[string]int{}, changes: map[string]int{}, realGo: realGo}
	opt := func(c *config) {
		c.transport = func(context.Context) (*goplsConn, error) {
			sr, cw := io.Pipe()
			cr, sw := io.Pipe()
			f.s = newStream(sr, sw)
			go f.serve()
			return &goplsConn{s: newStream(cr, cw), close: func() error { cw.Close(); return nil }}, nil
		}
	}
	return f, opt
}

func (f *fakeGopls) text(uri string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.texts[uri]
}

func identAt(text string, off int) (int, int) {
	s, e := off, off
	isID := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for s > 0 && isID(text[s-1]) {
		s--
	}
	for e < len(text) && isID(text[e]) {
		e++
	}
	return s, e
}

func (f *fakeGopls) serve() {
	for {
		m, err := f.s.read()
		if err != nil {
			return
		}
		switch m.Method {
		case "initialize":
			var p map[string]any
			_ = json.Unmarshal(m.Params, &p)
			f.mu.Lock()
			f.initCaps, _ = p["capabilities"].(map[string]any)
			f.mu.Unlock()
			_ = f.s.write(&message{ID: m.ID, Result: mustJSON(map[string]any{"capabilities": map[string]any{
				"hoverProvider": true, "definitionProvider": true,
				"completionProvider":     map[string]any{"triggerCharacters": []string{"."}},
				"semanticTokensProvider": map[string]any{"full": true},
				"executeCommandProvider": map[string]any{"commands": []string{"gopls.tidy"}},
				"codeLensProvider":       map[string]any{},
			}})})
		case "textDocument/didOpen", "textDocument/didChange":
			var p struct {
				TextDocument struct {
					URI  string `json:"uri"`
					Text string `json:"text"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			_ = json.Unmarshal(m.Params, &p)
			text := p.TextDocument.Text
			f.mu.Lock()
			if m.Method == "textDocument/didChange" {
				text = p.ContentChanges[0].Text
				f.changes[p.TextDocument.URI]++
			} else {
				f.opens[p.TextDocument.URI]++
			}
			f.texts[p.TextDocument.URI] = text
			f.mu.Unlock()
			diags := []Diagnostic{{Range: Range{End: Position{Character: 7}}, Severity: 2, Source: "compiler", Message: "noise in generated code"}}
			for i := 0; ; {
				j := strings.Index(text[i:], "Nmae")
				if j < 0 {
					break
				}
				i += j
				diags = append(diags, Diagnostic{Range: Range{Start: positionAt(text, i), End: positionAt(text, i+4)}, Severity: 1, Source: "compiler", Message: "s.Nmae undefined"})
				i += 4
			}
			_ = f.s.write(&message{Method: "textDocument/publishDiagnostics", Params: mustJSON(publishDiagnostics{URI: p.TextDocument.URI, Diagnostics: diags})})
		case "textDocument/hover", "textDocument/completion", "textDocument/definition":
			var p textDocumentPosition
			_ = json.Unmarshal(m.Params, &p)
			text := f.text(p.TextDocument.URI)
			off := offsetAt(text, p.Position)
			s, e := identAt(text, off)
			word := Range{Start: positionAt(text, s), End: positionAt(text, e)}
			var res any
			switch m.Method {
			case "textDocument/hover":
				res = map[string]any{"contents": map[string]any{"kind": "markdown", "value": "go:" + text[s:e]}, "range": word}
			case "textDocument/completion":
				res = map[string]any{"isIncomplete": false, "items": []any{map[string]any{
					"label":               "Name",
					"textEdit":            map[string]any{"range": Range{Start: positionAt(text, s), End: p.Position}, "newText": "Name"},
					"additionalTextEdits": []any{map[string]any{"range": Range{}, "newText": "import \"x\"\n"}},
					"command":             map[string]any{"title": "x", "command": "gopls.x"},
				}}}
			case "textDocument/definition":
				res = []any{
					map[string]any{"uri": f.realGo, "range": Range{Start: Position{Line: 5, Character: 1}, End: Position{Line: 5, Character: 5}}},
					map[string]any{"uri": p.TextDocument.URI, "range": word},
				}
			}
			_ = f.s.write(&message{ID: m.ID, Result: mustJSON(res)})
		case "shutdown":
			_ = f.s.write(&message{ID: m.ID})
		case "exit":
			return
		default:
			if m.ID != nil {
				_ = f.s.write(&message{ID: m.ID})
			}
		}
	}
}
