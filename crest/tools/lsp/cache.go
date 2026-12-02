package lsp

import (
	"strings"
	"sync"

	"github.com/fletchhq/fletch/crest/tools/compiler"
)

// generated is Go code that compiled from a template, with its map.
type generated struct {
	crest string
	code  string
	smap  *compiler.SourceMap
}

// document is one open template. While the current text does not compile,
// positions go through the last good generated code: the text before and
// after the one changed region still maps exactly, and when that region
// sits inside one generated expression the new text is spliced into the
// Go copy so gopls sees what is being typed.
type document struct {
	uri, goURI, path string
	text             string
	version          int

	good *generated
	// The changed region: good.crest[start:oldEnd] became text[start:newEnd].
	start, oldEnd, newEnd int
	// spliced is set when goText holds the new region text at
	// goStart, in place of good.code[goStart:goOldEnd].
	spliced           bool
	goStart, goOldEnd int
	goText            string

	goVersion int
	goOpen    bool

	crestDiags []Diagnostic
	goDiags    []Diagnostic
}

// SourceMapCache holds the open templates and maps positions between each
// template and the Go code gopls sees for it.
type SourceMapCache struct {
	mu   sync.Mutex
	docs map[string]*document
	byGo map[string]*document
}

func newCache() *SourceMapCache {
	return &SourceMapCache{docs: map[string]*document{}, byGo: map[string]*document{}}
}

func (c *SourceMapCache) open(uri, text string, version int) *document {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := &document{uri: uri, goURI: goURIFor(uri), path: uriToPath(uri), text: text, version: version}
	c.docs[uri] = d
	c.byGo[d.goURI] = d
	return d
}

func (c *SourceMapCache) get(uri string) *document {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.docs[uri]
}

func (c *SourceMapCache) forGo(uri string) *document {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byGo[uri]
}

func (c *SourceMapCache) close(uri string) *document {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.docs[uri]
	if d != nil {
		delete(c.docs, uri)
		delete(c.byGo, d.goURI)
	}
	return d
}

// with runs fn with the cache locked, so the state fn reads is consistent.
func (c *SourceMapCache) with(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// setText records the current text and, when it compiled, its code. It
// reports whether the Go text gopls should see changed.
func (d *document) setText(text string, out *compiler.Output) bool {
	d.text = text
	before := d.goText
	if out != nil && out.Code != nil && out.Map != nil {
		d.good = &generated{crest: text, code: string(out.Code), smap: out.Map}
		d.start, d.oldEnd, d.newEnd = len(text), len(text), len(text)
		d.spliced = false
		d.goText = d.good.code
		return d.goText != before
	}
	if d.good == nil {
		return false
	}
	old := d.good.crest
	p := commonPrefix(old, text)
	s := commonSuffix(old[p:], text[p:])
	d.start, d.oldEnd, d.newEnd = p, len(old)-s, len(text)-s
	d.spliced = false
	d.goText = d.good.code
	inserted := text[d.start:d.newEnd]
	gs, ok1 := d.good.smap.GoOffset(d.start)
	ge, ok2 := d.good.smap.GoOffset(d.oldEnd)
	if ok1 && ok2 && gs <= ge && d.good.code[gs:ge] == old[d.start:d.oldEnd] && !strings.ContainsAny(inserted, "{}<\n") {
		d.spliced = true
		d.goStart, d.goOldEnd = gs, ge
		d.goText = d.good.code[:gs] + inserted + d.good.code[ge:]
	}
	return d.goText != before
}

func commonPrefix(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func commonSuffix(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

// toGo maps a byte offset in the current template text to a byte offset
// in goText.
func (d *document) toGo(off int) (int, bool) {
	if d.good == nil {
		return 0, false
	}
	var old int
	switch {
	case off <= d.start:
		old = off
	case off >= d.newEnd:
		old = off - d.newEnd + d.oldEnd
	case d.spliced:
		return d.goStart + off - d.start, true
	default:
		return 0, false
	}
	g, ok := d.good.smap.GoOffset(old)
	if !ok {
		return 0, false
	}
	if d.spliced && g >= d.goOldEnd {
		g += (d.newEnd - d.start) - (d.goOldEnd - d.goStart)
	}
	return g, true
}

// toCrest maps a byte offset in goText to a byte offset in the current
// template text.
func (d *document) toCrest(g int) (int, bool) {
	if d.good == nil {
		return 0, false
	}
	if d.spliced {
		newLen := d.newEnd - d.start
		switch {
		case g >= d.goStart && g <= d.goStart+newLen:
			return d.start + g - d.goStart, true
		case g > d.goStart+newLen:
			g -= newLen - (d.goOldEnd - d.goStart)
		}
	}
	old, ok := d.good.smap.CrestOffset(g)
	if !ok {
		return 0, false
	}
	switch {
	case old <= d.start:
		return old, true
	case old >= d.oldEnd:
		return old + d.newEnd - d.oldEnd, true
	}
	return 0, false
}

// goRangeToCrest maps a range in goText to the template.
func (d *document) goRangeToCrest(r Range) (Range, bool) {
	s, ok := d.toCrest(offsetAt(d.goText, r.Start))
	if !ok {
		return Range{}, false
	}
	e, ok := d.toCrest(offsetAt(d.goText, r.End))
	if !ok || e < s {
		e = wordEnd(d.text, s)
	}
	return Range{Start: positionAt(d.text, s), End: positionAt(d.text, e)}, true
}

// wordEnd returns the end of the tag, attribute, or identifier at off.
func wordEnd(text string, off int) int {
	i := off
	if i < len(text) && text[i] == '<' {
		i++
	}
	for i < len(text) && isWordByte(text[i]) {
		i++
	}
	if i == off && i < len(text) && text[i] != '\n' {
		i++
	}
	return i
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == ':' || c == '.' || c == '-' || c == '$' || c >= 0x80
}
