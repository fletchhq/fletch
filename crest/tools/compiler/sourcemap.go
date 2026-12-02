package compiler

import (
	"bytes"
	"go/scanner"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
)

// Mapping ties a line of the generated Go file to a template position.
// GoCol is the first non-blank column of that line.
type Mapping struct {
	GoLine int
	GoCol  int
	Crest  ast.Pos
}

// Segment ties one token of a generated Go expression to the template text
// it came from. Offsets and lengths are in bytes. The lengths differ where
// the compiler rewrote the token, such as $count becoming v.Count.Get().
type Segment struct {
	GoOffset    int
	GoLen       int
	CrestOffset int
	CrestLen    int
}

// SourceMap maps between a .crest file and its _crest.go file, both ways.
// Mappings give line granularity on the Go side and are sorted by Go line;
// Segments give token granularity inside template expressions and are
// sorted by GoOffset.
type SourceMap struct {
	File     string
	GoFile   string
	Mappings []Mapping
	Segments []Segment

	goLines    []int
	crestLines []int
}

// CrestPos returns the template position for a Go line: the mapping on
// that line, else the nearest one before it.
func (m *SourceMap) CrestPos(goLine int) (ast.Pos, bool) {
	var best *Mapping
	for i := range m.Mappings {
		if m.Mappings[i].GoLine <= goLine {
			best = &m.Mappings[i]
		}
	}
	if best == nil {
		return ast.Pos{}, false
	}
	return best.Crest, true
}

// GoPos returns the first Go position generated for a template position.
func (m *SourceMap) GoPos(crestLine, crestCol int) (line, col int, ok bool) {
	for _, mp := range m.Mappings {
		if mp.Crest.Line == crestLine && mp.Crest.Col == crestCol {
			return mp.GoLine, mp.GoCol, true
		}
	}
	return 0, 0, false
}

var (
	inlineMarkRE = regexp.MustCompile(`/\*crest:(\d+)\*/`)
	lineMarkRE   = regexp.MustCompile(`[ \t]*//crest:(\d+)$`)
)

// hoistMarks turns the inline markers the generator writes into one
// trailing line comment per line, which gofmt leaves in place.
func hoistMarks(code string) string {
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter([]byte(code), []byte("\n")) {
		m := inlineMarkRE.FindSubmatch(line)
		if m == nil {
			out.Write(line)
			continue
		}
		line = inlineMarkRE.ReplaceAll(line, nil)
		body, nl := bytes.CutSuffix(line, []byte("\n"))
		out.Write(body)
		out.WriteString(" //crest:" + string(m[1]))
		if nl {
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// stripMarks removes the line markers from formatted code and records
// where each one was.
func stripMarks(code []byte, marks []ast.Pos, file, goFile string) ([]byte, *SourceMap) {
	sm := &SourceMap{File: file, GoFile: goFile}
	var out bytes.Buffer
	for n, line := range bytes.SplitAfter(code, []byte("\n")) {
		body, nl := bytes.CutSuffix(line, []byte("\n"))
		if m := lineMarkRE.FindSubmatchIndex(body); m != nil {
			id, _ := strconv.Atoi(string(body[m[2]:m[3]]))
			body = body[:m[0]]
			col := len(body) - len(bytes.TrimLeft(body, " \t")) + 1
			sm.Mappings = append(sm.Mappings, Mapping{GoLine: n + 1, GoCol: col, Crest: marks[id]})
		}
		out.Write(body)
		if nl {
			out.WriteByte('\n')
		}
	}
	return out.Bytes(), sm
}

// GoOffset returns the Go byte offset generated for a template byte offset
// inside an expression. A template expression is generated more than once
// (Render and RenderSlots); the first copy wins.
func (m *SourceMap) GoOffset(crestOff int) (int, bool) {
	seg, ok := m.segment(crestOff, func(s Segment) (int, int) { return s.CrestOffset, s.CrestLen })
	if !ok {
		return 0, false
	}
	return seg.GoOffset + min(crestOff-seg.CrestOffset, seg.GoLen), true
}

// CrestOffset returns the template byte offset for a Go byte offset inside
// a generated template expression.
func (m *SourceMap) CrestOffset(goOff int) (int, bool) {
	seg, ok := m.segment(goOff, func(s Segment) (int, int) { return s.GoOffset, s.GoLen })
	if !ok {
		return 0, false
	}
	return seg.CrestOffset + min(goOff-seg.GoOffset, seg.CrestLen), true
}

// segment finds the segment whose span holds off, preferring one that
// starts at or before off and ends after it over one that ends exactly at
// off, so a position between two tokens maps to the start of the second.
func (m *SourceMap) segment(off int, span func(Segment) (int, int)) (Segment, bool) {
	var end *Segment
	for i := range m.Segments {
		start, n := span(m.Segments[i])
		if off >= start && off < start+n {
			return m.Segments[i], true
		}
		if off == start+n && end == nil {
			end = &m.Segments[i]
		}
	}
	if end != nil {
		return *end, true
	}
	return Segment{}, false
}

// ToGo returns the 1-based Go line and byte column for a template line and
// byte column. It is exact inside expressions and falls back to the first
// line generated for the position.
func (m *SourceMap) ToGo(crestLine, crestCol int) (line, col int, ok bool) {
	if off, ok := lineOffset(m.crestLines, crestLine, crestCol); ok {
		if g, ok := m.GoOffset(off); ok {
			line, col := lineCol(m.goLines, g)
			return line, col, true
		}
	}
	return m.GoPos(crestLine, crestCol)
}

// ToCrest returns the template position for a 1-based Go line and byte
// column. It is exact inside expressions and falls back to CrestPos.
func (m *SourceMap) ToCrest(goLine, goCol int) (ast.Pos, bool) {
	if off, ok := lineOffset(m.goLines, goLine, goCol); ok {
		if c, ok := m.CrestOffset(off); ok {
			line, col := lineCol(m.crestLines, c)
			return ast.Pos{File: m.File, Offset: c, Line: line, Col: col}, true
		}
	}
	return m.CrestPos(goLine)
}

func lineStarts(b []byte) []int {
	starts := []int{0}
	for i, c := range b {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func lineOffset(starts []int, line, col int) (int, bool) {
	if line < 1 || line > len(starts) || col < 1 {
		return 0, false
	}
	return starts[line-1] + col - 1, true
}

func lineCol(starts []int, off int) (int, int) {
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > off }) - 1
	return i + 1, off - starts[i] + 1
}

// goToken is a token of Go source, without comments and semicolons, so
// that the same code before and after gofmt yields the same sequence.
type goToken struct {
	tok token.Token
	lit string
	off int
	len int
}

func scanTokens(src string, comments bool, each func(t goToken)) {
	var sc scanner.Scanner
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	mode := scanner.Mode(0)
	if comments {
		mode = scanner.ScanComments
	}
	sc.Init(file, []byte(src), func(token.Position, string) {}, mode)
	for {
		p, tok, lit := sc.Scan()
		if tok == token.EOF {
			return
		}
		if tok == token.SEMICOLON {
			continue
		}
		text := lit
		if text == "" {
			text = tok.String()
		}
		each(goToken{tok: tok, lit: text, off: file.Offset(p), len: len(text)})
	}
}

// markTokenIndex returns, for each /*crest:N*/ marker in code, how many
// tokens come before it. gofmt changes only whitespace and comments, so
// the index finds the marked expression again in the formatted file.
func markTokenIndex(code string) map[int]int {
	idx := map[int]int{}
	n := 0
	scanTokens(code, true, func(t goToken) {
		if t.tok != token.COMMENT {
			n++
			return
		}
		if m := inlineMarkRE.FindStringSubmatch(t.lit); m != nil && len(m[0]) == len(t.lit) {
			id, _ := strconv.Atoi(m[1])
			idx[id] = n
		}
	})
	return idx
}

// addSegments aligns the tokens of each marked Go expression in code with
// the tokens of the template expression it was compiled from.
func (m *SourceMap) addSegments(src, code []byte, marks []ast.Pos, exprs []string, tokenAt map[int]int) {
	m.crestLines, m.goLines = lineStarts(src), lineStarts(code)
	var final []goToken
	scanTokens(string(code), false, func(t goToken) { final = append(final, t) })
	for id, expr := range exprs {
		at, ok := tokenAt[id]
		off := marks[id].Offset
		if expr == "" || !ok || marks[id].Line == 0 || off >= len(src) || src[off] == '<' {
			continue
		}
		n := 0
		scanTokens(expr, false, func(goToken) { n++ })
		if at+n > len(final) {
			continue
		}
		m.Segments = append(m.Segments, align(crestTokens(src, off), final[at:at+n])...)
	}
	sort.SliceStable(m.Segments, func(i, j int) bool { return m.Segments[i].GoOffset < m.Segments[j].GoOffset })
}

// alignWindow is how far ahead in the Go tokens a template token may
// match: room for rewrites such as asset("x") becoming
// crest.AssetURL(ctx, "x").
const alignWindow = 8

// align pairs template tokens with Go tokens in order. Tokens the compiler
// inserted are skipped; a $signal pairs with the field it reads.
func align(crest, gen []goToken) []Segment {
	var segs []Segment
	j := 0
	for _, c := range crest {
		for k := j; k < len(gen) && k < j+alignWindow; k++ {
			g := gen[k]
			match := g.tok == c.tok && g.lit == c.lit
			if c.tok == token.ILLEGAL && strings.HasPrefix(c.lit, "$") {
				match = g.tok == token.IDENT && strings.EqualFold(g.lit, c.lit[1:]) && k > 0 && gen[k-1].tok == token.PERIOD
			}
			if match {
				segs = append(segs, Segment{GoOffset: g.off, GoLen: g.len, CrestOffset: c.off, CrestLen: c.len})
				j = k + 1
				break
			}
		}
	}
	return segs
}

// crestTokens scans the template expression starting at off, up to the }
// that closes it. $name becomes one ILLEGAL token with the literal "$name".
func crestTokens(src []byte, off int) []goToken {
	end := exprEnd(src, off)
	var toks []goToken
	scanTokens(string(src[off:end]), false, func(t goToken) {
		t.off += off
		if n := len(toks); n > 0 && t.tok == token.IDENT && toks[n-1].lit == "$" && toks[n-1].off+1 == t.off {
			toks[n-1] = goToken{tok: token.ILLEGAL, lit: "$" + t.lit, off: toks[n-1].off, len: 1 + t.len}
			return
		}
		toks = append(toks, t)
	})
	return toks
}

// exprEnd returns the offset of the } that closes the expression starting
// at off, skipping nested braces and Go string literals.
func exprEnd(src []byte, off int) int {
	depth := 0
	for i := off; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				return i
			}
			depth--
		case '"', '\'', '`':
			q := src[i]
			for i++; i < len(src) && src[i] != q; i++ {
				if src[i] == '\\' && q != '`' {
					i++
				}
			}
		}
	}
	return len(src)
}
