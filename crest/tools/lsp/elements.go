package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// specPlugin stands in for a registered element while the LSP compiles:
// the compiler validates attributes against its spec, and Build runs no
// plugin code, so nothing is rendered, fetched, or written while typing.
type specPlugin struct{ spec plugin.ElementSpec }

func (p specPlugin) Spec() plugin.ElementSpec { return p.spec }

func (p specPlugin) Build(_ context.Context, _ *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	var dynamic []string
	for _, a := range el.Attrs {
		if a.Kind == ast.AttrExpr {
			dynamic = append(dynamic, "("+a.Value+")")
		}
	}
	if len(dynamic) == 0 {
		return plugin.Result{Crest: []ast.Node{}}, nil
	}
	src := "crest.ComponentFunc(func(ctx context.Context, crestW io.Writer) error {\n_ = []any{" + strings.Join(dynamic, ", ") + "}\nreturn nil\n})"
	e, err := parser.ParseExpr(src)
	if err != nil {
		e, _ = parser.ParseExpr("crest.ComponentFunc(nil)")
	}
	return plugin.Result{Call: &plugin.RuntimeCall{Expr: e}}, nil
}

// normalizeSpec drops enum constraints with no values, such as <f:img>
// preset before any preset is configured, so they neither complete nor
// reject every value.
func normalizeSpec(s plugin.ElementSpec) plugin.ElementSpec {
	attrs := make([]plugin.AttrSpec, len(s.Attrs))
	for i, a := range s.Attrs {
		if a.Type == plugin.Enum && len(a.Enum) == 0 {
			a.Type = plugin.String
		}
		attrs[i] = a
	}
	s.Attrs = attrs
	return s
}

// mergeSpecs returns base with each spec of over replacing the one with
// the same tag, or added after.
func mergeSpecs(base, over []plugin.ElementSpec) []plugin.ElementSpec {
	out := append([]plugin.ElementSpec(nil), base...)
	for _, s := range over {
		replaced := false
		for i := range out {
			if out[i].Tag == s.Tag {
				out[i], replaced = s, true
			}
		}
		if !replaced {
			out = append(out, s)
		}
	}
	return out
}

// findCompiler returns the plugin compiler built for root:
// .fletch/bin/compiler, else .crest/bin/compiler, or "" when neither exists.
func findCompiler(root string) string {
	name := "compiler"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, dir := range []string{".fletch", ".crest"} {
		p := filepath.Join(root, dir, "bin", name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// describe runs `<bin> describe --json` and returns the element specs.
func describe(ctx context.Context, bin string) ([]plugin.ElementSpec, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "describe", "--json")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s describe --json: %v\n%s", bin, err, stderr.Bytes())
	}
	var raw []struct {
		plugin.ElementSpec
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return nil, fmt.Errorf("%s describe --json: %v", bin, err)
	}
	specs := make([]plugin.ElementSpec, len(raw))
	for i, r := range raw {
		specs[i] = r.ElementSpec
		if r.Mode == "static_or_runtime" {
			specs[i].Mode = plugin.StaticOrRuntime
		}
	}
	return specs, nil
}

func rawTags(specs []plugin.ElementSpec) func(string) bool {
	return func(tag string) bool {
		s, ok := specFor(specs, tag)
		return ok && s.RawBody
	}
}

func specFor(specs []plugin.ElementSpec, tag string) (plugin.ElementSpec, bool) {
	for _, s := range specs {
		if !s.Prefix && s.Tag == tag {
			return s, true
		}
	}
	for _, s := range specs {
		if s.Prefix && s.Matches(tag) {
			return s, true
		}
	}
	return plugin.ElementSpec{}, false
}

func modeName(m plugin.Mode) string {
	b, _ := m.MarshalText()
	return string(b)
}

func specDoc(s plugin.ElementSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**<%s>**", s.Tag)
	if s.Description != "" {
		b.WriteString(" — " + s.Description)
	}
	fmt.Fprintf(&b, "\n\nmode: `%s`", modeName(s.Mode))
	if s.Version != "" {
		fmt.Fprintf(&b, " · version %s", s.Version)
	}
	if s.RawBody {
		b.WriteString(" · raw body")
	}
	if len(s.Attrs) > 0 {
		b.WriteString("\n\n")
		for _, a := range s.Attrs {
			b.WriteString("- " + attrSummary(a) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func attrSummary(a plugin.AttrSpec) string {
	s := fmt.Sprintf("`%s` %s", a.Name, attrType(a))
	if a.Required {
		s += ", required"
	}
	if a.Default != "" {
		s += fmt.Sprintf(", default `%s`", a.Default)
	}
	if a.Doc != "" {
		s += " — " + a.Doc
	}
	return s
}

func attrType(a plugin.AttrSpec) string {
	if a.Type == plugin.Enum {
		return "enum (" + strings.Join(a.Enum, " | ") + ")"
	}
	return string(a.Type)
}

type cursorKind uint8

const (
	cursorNone cursorKind = iota
	cursorExpr
	cursorTagName
	cursorAttrName
	cursorAttrValue
)

// cursor is what the text before an offset says it is inside.
type cursor struct {
	kind  cursorKind
	tag   string
	attr  string
	start int // where the word being completed starts
	lt    int // offset of the tag's <
}

var (
	tagNameRE   = regexp.MustCompile(`^[A-Za-z][\w:.-]*`)
	attrValueRE = regexp.MustCompile(`([\w:.@-]+)\s*=\s*(["'])([^"']*)$`)
	attrNameRE  = regexp.MustCompile(`(?:^|\s)([\w:.@-]*)$`)
	quotedRE    = regexp.MustCompile(`"[^"]*"|'[^']*'|\{[^{}]*\}`)
	attrWordRE  = regexp.MustCompile(`[A-Za-z_:@][\w:.@-]*`)
)

// cursorAt classifies off from the tolerant lexer's token around it, so
// it works on text that does not parse.
func cursorAt(text string, off int, isRaw func(string) bool) cursor {
	lx := ast.NewLexer("", []byte(text), isRaw)
	var prev ast.Token
	found := false
	end := len(text)
	for {
		t := lx.Next()
		if t.Kind == ast.EOF || t.Pos.Offset >= off {
			if t.Kind != ast.EOF {
				end = t.Pos.Offset
			}
			break
		}
		prev, found = t, true
	}
	if !found {
		return cursor{}
	}
	start := prev.Pos.Offset
	switch prev.Kind {
	case ast.ExprTok, ast.IfTok, ast.ElseIfTok, ast.ForTok:
		if off < end {
			return cursor{kind: cursorExpr}
		}
	case ast.TextTok:
		if text[start] == '{' {
			return cursor{kind: cursorExpr}
		}
		if text[off-1] == '<' {
			return cursor{kind: cursorTagName, start: off, lt: off - 1}
		}
	case ast.OpenTok:
		if off >= end && text[end-1] == '>' {
			return cursor{}
		}
		for _, a := range prev.Attrs {
			if a.Kind == ast.AttrExpr && off >= a.ValuePos.Offset && off <= a.ValuePos.Offset+len(a.Value) {
				return cursor{kind: cursorExpr}
			}
		}
		return tagCursor(text, start, off)
	}
	return cursor{}
}

func tagCursor(text string, lt, off int) cursor {
	seg := text[lt+1 : off]
	name := tagNameRE.FindString(seg)
	c := cursor{tag: name, lt: lt}
	if len(name) == len(seg) {
		c.kind, c.start = cursorTagName, lt+1
		return c
	}
	rest := seg[len(name):]
	if strings.Count(rest, "{") > strings.Count(rest, "}") {
		return cursor{kind: cursorExpr}
	}
	if m := attrValueRE.FindStringSubmatch(rest); m != nil {
		c.kind, c.attr, c.start = cursorAttrValue, m[1], off-len(m[3])
		return c
	}
	if m := attrNameRE.FindStringSubmatch(rest); m != nil && balancedQuotes(rest) {
		c.kind, c.start = cursorAttrName, off-len(m[1])
		return c
	}
	return cursor{}
}

func balancedQuotes(s string) bool {
	return strings.Count(s, `"`)%2 == 0 && strings.Count(s, "'")%2 == 0
}

// presentAttrs lists the attribute names written in the tag at lt, other
// than the word at skip.
func presentAttrs(text string, lt, skip int) map[string]bool {
	end := len(text)
	if i := strings.IndexAny(text[lt+1:], "<>"); i >= 0 {
		end = lt + 1 + i
	}
	body := text[lt+1 : end]
	name := tagNameRE.FindString(body)
	off := lt + 1 + len(name)
	stripped := quotedRE.ReplaceAllStringFunc(body[len(name):], func(s string) string { return strings.Repeat(" ", len(s)) })
	out := map[string]bool{}
	for _, loc := range attrWordRE.FindAllStringIndex(stripped, -1) {
		if off+loc[0] != skip {
			out[stripped[loc[0]:loc[1]]] = true
		}
	}
	return out
}

type completionItem struct {
	Label            string          `json:"label"`
	Kind             int             `json:"kind,omitempty"`
	Detail           string          `json:"detail,omitempty"`
	Documentation    *markupContent  `json:"documentation,omitempty"`
	InsertTextFormat int             `json:"insertTextFormat,omitempty"`
	TextEdit         *textEdit       `json:"textEdit,omitempty"`
	SortText         string          `json:"sortText,omitempty"`
	Data             json.RawMessage `json:"data,omitempty"`
}

type markupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

type textEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

type completionList struct {
	IsIncomplete bool             `json:"isIncomplete"`
	Items        []completionItem `json:"items"`
}

const (
	kindValue    = 12
	kindProperty = 10
	kindClass    = 7
	snippet      = 2
)

// elementCompletion answers completion for plugin tags, their attributes,
// and attribute values. ok is false when c is not about a plugin element.
func elementCompletion(specs []plugin.ElementSpec, text string, off int, c cursor) (completionList, bool) {
	list := completionList{Items: []completionItem{}}
	rng := Range{Start: positionAt(text, c.start), End: positionAt(text, off)}
	prefix := text[c.start:off]
	switch c.kind {
	case cursorTagName:
		for _, s := range specs {
			if !strings.HasPrefix(s.Tag, prefix) {
				continue
			}
			list.Items = append(list.Items, completionItem{
				Label: s.Tag, Kind: kindClass, Detail: "Crest element · " + modeName(s.Mode),
				Documentation: &markupContent{Kind: "markdown", Value: specDoc(s)},
				TextEdit:      &textEdit{Range: rng, NewText: s.Tag},
			})
		}
		return list, true
	case cursorAttrName:
		s, ok := specFor(specs, c.tag)
		if !ok {
			return list, false
		}
		have := presentAttrs(text, c.lt, c.start)
		for i, a := range s.Attrs {
			if have[a.Name] || !strings.HasPrefix(a.Name, prefix) {
				continue
			}
			insert := a.Name + `="$1"`
			if a.Type == plugin.Enum && len(a.Enum) > 0 {
				insert = a.Name + `="${1|` + strings.Join(a.Enum, ",") + `|}"`
			}
			detail := attrType(a)
			if a.Required {
				detail += ", required"
			}
			list.Items = append(list.Items, completionItem{
				Label: a.Name, Kind: kindProperty, Detail: detail,
				Documentation:    &markupContent{Kind: "markdown", Value: attrSummary(a)},
				InsertTextFormat: snippet, TextEdit: &textEdit{Range: rng, NewText: insert},
				SortText: fmt.Sprintf("%d%02d", boolDigit(!a.Required), i),
			})
		}
		return list, true
	case cursorAttrValue:
		s, ok := specFor(specs, c.tag)
		if !ok {
			return list, false
		}
		for _, a := range s.Attrs {
			if a.Name != c.attr {
				continue
			}
			var values []string
			switch a.Type {
			case plugin.Enum:
				values = a.Enum
			case plugin.Bool:
				values = []string{"true", "false"}
			}
			for _, v := range values {
				if strings.HasPrefix(v, prefix) {
					list.Items = append(list.Items, completionItem{Label: v, Kind: kindValue, Detail: a.Name, TextEdit: &textEdit{Range: rng, NewText: v}})
				}
			}
		}
		return list, true
	}
	return list, false
}

func boolDigit(b bool) int {
	if b {
		return 1
	}
	return 0
}

// elementHover documents the plugin tag or attribute name under off.
func elementHover(specs []plugin.ElementSpec, text string, off int) (string, Range, bool) {
	ws, we := off, off
	for ws > 0 && isWordByte(text[ws-1]) {
		ws--
	}
	for we < len(text) && isWordByte(text[we]) {
		we++
	}
	if ws == we {
		return "", Range{}, false
	}
	word := text[ws:we]
	c := cursorAt(text, ws, rawTags(specs))
	rng := Range{Start: positionAt(text, ws), End: positionAt(text, we)}
	switch c.kind {
	case cursorTagName:
		if s, ok := specFor(specs, word); ok {
			return specDoc(s), rng, true
		}
	case cursorAttrName:
		s, ok := specFor(specs, c.tag)
		if !ok {
			return "", Range{}, false
		}
		for _, a := range s.Attrs {
			if a.Name == word {
				return fmt.Sprintf("**%s** on <%s>\n\n%s", a.Name, s.Tag, attrSummary(a)), rng, true
			}
		}
	}
	return "", Range{}, false
}
