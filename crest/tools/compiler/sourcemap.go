package compiler

import (
	"bytes"
	"regexp"
	"strconv"

	"github.com/fletchhq/fletch/crest/ast"
)

// Mapping ties a line of the generated Go file to a template position.
// GoCol is the first non-blank column of that line.
type Mapping struct {
	GoLine int
	GoCol  int
	Crest  ast.Pos
}

// SourceMap maps between a .crest file and its _crest.go file, both ways,
// at line granularity on the Go side. Mappings are sorted by Go line.
type SourceMap struct {
	File     string
	GoFile   string
	Mappings []Mapping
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
