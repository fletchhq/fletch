package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"go/scanner"
	"go/token"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// textPatch is one changed run of template text, as the browser sees it.
// Whole means the run is a whole text node: it sits between two tags.
type textPatch struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Whole bool   `json:"whole,omitempty"`
}

// htmlPatch rewrites the same change in HTML the running app still renders
// with the old text. From and to include the bounding > or <.
type htmlPatch struct {
	from, to []byte
}

// textSwapFunc regenerates the templates of changed .crest files. ok is
// true when only static text changed, so the running app can stay up.
type textSwapFunc func(ctx context.Context, crestPaths []string) (text []textPatch, rewrites []htmlPatch, ok bool)

// swapText regenerates the templates in the directories of crestPaths and
// compares every generated file before and after. It changes nothing a
// rebuild would not also write.
func (b *devBuilder) swapText(ctx context.Context, crestPaths []string) ([]textPatch, []htmlPatch, bool) {
	var dirs []string
	for _, p := range crestPaths {
		if _, err := os.Stat(p); err != nil {
			return nil, nil, false
		}
		if d := filepath.Dir(filepath.FromSlash(p)); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	before, err := generatedFiles(dirs)
	if err != nil {
		return nil, nil, false
	}
	for _, p := range crestPaths {
		if _, ok := before[strings.TrimSuffix(filepath.FromSlash(p), ".crest")+"_crest.go"]; !ok {
			return nil, nil, false
		}
	}
	var out, errOut bytes.Buffer
	if _, err := runCompiler(ctx, append([]string{"compile", "--json"}, dirs...), &out, &errOut, b.log); err != nil {
		return nil, nil, false
	}
	var diags []json.RawMessage
	if json.Unmarshal(out.Bytes(), &diags) != nil || len(diags) > 0 {
		return nil, nil, false
	}
	after, err := generatedFiles(dirs)
	if err != nil || len(after) != len(before) {
		return nil, nil, false
	}
	var text []textPatch
	var rewrites []htmlPatch
	for name, old := range before {
		cur, ok := after[name]
		if !ok {
			return nil, nil, false
		}
		t, h, ok := staticTextChanges(old, cur)
		if !ok {
			return nil, nil, false
		}
		for _, p := range t {
			if i := slices.IndexFunc(text, func(q textPatch) bool { return q.From == p.From && q.To == p.To }); i >= 0 {
				text[i].Whole = text[i].Whole || p.Whole
			} else {
				text = append(text, p)
			}
		}
		for _, p := range h {
			if !slices.ContainsFunc(rewrites, func(q htmlPatch) bool { return bytes.Equal(q.from, p.from) && bytes.Equal(q.to, p.to) }) {
				rewrites = append(rewrites, p)
			}
		}
	}
	return text, rewrites, true
}

func generatedFiles(dirs []string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, d := range dirs {
		names, err := filepath.Glob(filepath.Join(d, "*_crest.go"))
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			b, err := os.ReadFile(name)
			if err != nil {
				return nil, err
			}
			files[name] = b
		}
	}
	return files, nil
}

type goToken struct {
	tok token.Token
	lit string
}

func goTokens(src []byte) ([]goToken, bool) {
	fset := token.NewFileSet()
	var s scanner.Scanner
	bad := false
	s.Init(fset.AddFile("", -1, len(src)), src, func(token.Position, string) { bad = true }, 0)
	var out []goToken
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return out, !bad
		}
		out = append(out, goToken{tok, lit})
	}
}

// staticTextChanges compares two versions of a generated _crest.go. ok is
// true when they have the same code, slots, and handlers, and differ only
// in the text between tags inside string literals (and the fingerprints
// that hash it).
func staticTextChanges(old, cur []byte) ([]textPatch, []htmlPatch, bool) {
	a, okA := goTokens(old)
	b, okB := goTokens(cur)
	if !okA || !okB || len(a) != len(b) {
		return nil, nil, false
	}
	var text []textPatch
	var rewrites []htmlPatch
	for i := range a {
		if a[i].tok != b[i].tok {
			return nil, nil, false
		}
		if a[i].lit == b[i].lit {
			continue
		}
		if a[i].tok != token.STRING {
			return nil, nil, false
		}
		if i >= 2 && a[i-1].tok == token.COLON && a[i-2].lit == "Fingerprint" {
			continue
		}
		as, err1 := strconv.Unquote(a[i].lit)
		bs, err2 := strconv.Unquote(b[i].lit)
		if err1 != nil || err2 != nil {
			return nil, nil, false
		}
		t, h, ok := textRun(as, bs)
		if !ok {
			return nil, nil, false
		}
		text = append(text, t)
		rewrites = append(rewrites, h)
	}
	return text, rewrites, true
}

// textRun finds the one changed run of text between two versions of a
// static string. It fails when the change touches markup, sits inside a
// tag or a script, style, or textarea, or when no tag tells whether the
// string is text there.
func textRun(a, b string) (textPatch, htmlPatch, bool) {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	q := 0
	for q < len(a)-p && q < len(b)-p && a[len(a)-1-q] == b[len(b)-1-q] {
		q++
	}
	if strings.ContainsAny(a[p:len(a)-q], "<>") || strings.ContainsAny(b[p:len(b)-q], "<>") {
		return textPatch{}, htmlPatch{}, false
	}
	start, left := 0, false
	if i := strings.LastIndexAny(a[:p], "<>"); i >= 0 {
		if a[i] == '<' {
			return textPatch{}, htmlPatch{}, false
		}
		start, left = i+1, true
		if lt := strings.LastIndexByte(a[:i], '<'); lt >= 0 {
			tag := strings.ToLower(a[lt:i])
			for _, raw := range []string{"<script", "<style", "<textarea"} {
				if strings.HasPrefix(tag, raw) {
					return textPatch{}, htmlPatch{}, false
				}
			}
		}
	}
	tail := len(a) - q
	endA, endB, right := len(a), len(b), false
	if j := strings.IndexAny(a[tail:], "<>"); j >= 0 {
		if a[tail+j] == '>' {
			return textPatch{}, htmlPatch{}, false
		}
		endA, endB, right = tail+j, len(b)-q+j, true
	}
	if !left && !right {
		return textPatch{}, htmlPatch{}, false
	}
	oldRun, newRun := a[start:endA], b[start:endB]
	if strings.TrimSpace(html.UnescapeString(oldRun)) == "" {
		return textPatch{}, htmlPatch{}, false
	}
	hs, ha, hb := start, endA, endB
	if left {
		hs--
	}
	if right {
		ha++
		hb++
	}
	return textPatch{From: html.UnescapeString(oldRun), To: html.UnescapeString(newRun), Whole: left && right},
		htmlPatch{from: []byte(a[hs:ha]), to: []byte(b[hs:hb])}, true
}

// applyHTMLPatches rewrites static text the running app renders from its
// old templates.
func applyHTMLPatches(body []byte, patches []htmlPatch) []byte {
	for _, p := range patches {
		body = bytes.ReplaceAll(body, p.from, p.to)
	}
	return body
}
