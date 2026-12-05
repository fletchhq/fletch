package ast

import (
	"sort"
	"strconv"
	"strings"
)

// TokenKind is the kind of a lexer token.
type TokenKind uint8

// The token kinds. EOF ends the stream.
const (
	EOF       TokenKind = iota
	TextTok             // literal markup, including comments and doctypes
	ExprTok             // {expr}
	IfTok               // {if cond}
	ElseIfTok           // {else if cond}
	ElseTok             // {else}
	EndIfTok            // {/if}
	ForTok              // {for clause key expr}
	EndForTok           // {/for}
	OpenTok             // <tag attrs...> or <tag ... />
	CloseTok            // </tag>
	RawTok              // verbatim body of a raw tag
)

// Token is one lexer token. Value holds text, the expression, the if
// condition, or the for clause; ValuePos is its first byte. Key and KeyPos
// are set on ForTok. Tag, Attrs, and SelfClosing are set on OpenTok and
// CloseTok.
type Token struct {
	Kind        TokenKind
	Pos         Pos
	Value       string
	ValuePos    Pos
	Key         string
	KeyPos      Pos
	Tag         string
	Attrs       []*Attribute
	SelfClosing bool
}

// Lexer splits .crest source into tokens. It never fails: problems are
// recorded in Errors and lexing resumes at the next `{`, `<`, or `{/`.
type Lexer struct {
	name   string
	src    string
	off    int
	lines  []int
	isRaw  func(tag string) bool
	queue  []Token
	Errors []*Error
}

// NewLexer returns a lexer over src. isRaw reports which tags have their
// bodies captured verbatim; it may be nil.
func NewLexer(name string, src []byte, isRaw func(tag string) bool) *Lexer {
	s := string(src)
	lines := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, i+1)
		}
	}
	return &Lexer{name: name, src: s, lines: lines, isRaw: isRaw}
}

func (l *Lexer) pos(off int) Pos {
	line := sort.Search(len(l.lines), func(i int) bool { return l.lines[i] > off }) - 1
	return Pos{File: l.name, Offset: off, Line: line + 1, Col: off - l.lines[line] + 1}
}

func (l *Lexer) errorf(off int, msg string) {
	l.Errors = append(l.Errors, &Error{Pos: l.pos(off), Msg: msg})
}

// Next returns the next token, or a token of kind EOF at the end.
func (l *Lexer) Next() Token {
	if len(l.queue) > 0 {
		t := l.queue[0]
		l.queue = l.queue[1:]
		return t
	}
	if l.off >= len(l.src) {
		return Token{Kind: EOF, Pos: l.pos(len(l.src))}
	}
	switch c := l.src[l.off]; {
	case c == '{':
		return l.lexBrace()
	case c == '<' && strings.HasPrefix(l.src[l.off:], "<!--"):
		return l.lexComment()
	case c == '<' && l.off+1 < len(l.src) && (isNameStart(l.src[l.off+1]) || l.src[l.off+1] == '/' || l.src[l.off+1] == '!'):
		return l.lexTag()
	}
	return l.lexText()
}

func (l *Lexer) lexText() Token {
	start := l.off
	l.off++
	for l.off < len(l.src) {
		c := l.src[l.off]
		if c == '{' || (c == '<' && l.off+1 < len(l.src) && (isNameStart(l.src[l.off+1]) || l.src[l.off+1] == '/' || l.src[l.off+1] == '!')) {
			break
		}
		l.off++
	}
	return Token{Kind: TextTok, Pos: l.pos(start), Value: l.src[start:l.off], ValuePos: l.pos(start)}
}

func (l *Lexer) lexComment() Token {
	start := l.off
	end := strings.Index(l.src[l.off+4:], "-->")
	if end < 0 {
		l.errorf(start, "unterminated comment")
		l.off = len(l.src)
	} else {
		l.off += 4 + end + 3
	}
	return Token{Kind: TextTok, Pos: l.pos(start), Value: l.src[start:l.off], ValuePos: l.pos(start)}
}

// scanBraces returns the offset just past the `}` that closes the `{` at
// l.off, skipping Go string, rune, and raw string literals. It returns -1
// when the source ends first.
func (l *Lexer) scanBraces(open int) int {
	depth := 0
	for i := open; i < len(l.src); i++ {
		switch l.src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		case '"', '\'':
			q := l.src[i]
			for i++; i < len(l.src) && l.src[i] != q && l.src[i] != '\n'; i++ {
				if l.src[i] == '\\' {
					i++
				}
			}
		case '`':
			if j := strings.IndexByte(l.src[i+1:], '`'); j >= 0 {
				i += j + 1
			} else {
				return -1
			}
		}
	}
	return -1
}

// recover skips to the next `{` or `<` after a broken construct.
func (l *Lexer) recoverAfter(from int) int {
	for i := from; i < len(l.src); i++ {
		if l.src[i] == '{' || l.src[i] == '<' {
			return i
		}
	}
	return len(l.src)
}

func (l *Lexer) lexBrace() Token {
	start := l.off
	end := l.scanBraces(start)
	if end < 0 {
		l.errorf(start, "unterminated {")
		l.off = l.recoverAfter(start + 1)
		return Token{Kind: TextTok, Pos: l.pos(start), Value: l.src[start:l.off], ValuePos: l.pos(start)}
	}
	l.off = end
	inner := l.src[start+1 : end-1]
	innerOff := start + 1
	trimmed := strings.TrimSpace(inner)
	lead := innerOff + strings.Index(inner, trimmed)
	tok := Token{Pos: l.pos(start)}
	word := func(prefix string, kind TokenKind) bool {
		if !strings.HasPrefix(trimmed, prefix) {
			return false
		}
		rest := trimmed[len(prefix):]
		v := strings.TrimSpace(rest)
		tok.Kind = kind
		tok.Value = v
		tok.ValuePos = l.pos(lead + len(prefix) + strings.Index(rest, v))
		return true
	}
	switch {
	case trimmed == "else":
		tok.Kind = ElseTok
	case trimmed == "/if":
		tok.Kind = EndIfTok
	case trimmed == "/for":
		tok.Kind = EndForTok
	case word("else if ", ElseIfTok), word("if ", IfTok):
	case word("for ", ForTok):
		if k := lastKeyword(tok.Value, " key "); k >= 0 {
			base := tok.ValuePos.Offset
			key := strings.TrimSpace(tok.Value[k+5:])
			tok.Key = key
			tok.KeyPos = l.pos(base + k + 5 + strings.Index(tok.Value[k+5:], key))
			tok.Value = strings.TrimSpace(tok.Value[:k])
		}
	case strings.HasPrefix(trimmed, "/"):
		l.errorf(start, "unknown closing block {"+trimmed+"}")
		return Token{Kind: TextTok, Pos: l.pos(start), Value: "", ValuePos: l.pos(start)}
	default:
		tok.Kind = ExprTok
		tok.Value = inner
		tok.ValuePos = l.pos(innerOff)
		if trimmed == "" {
			l.errorf(start, "empty expression {}")
		}
	}
	return tok
}

// lastKeyword finds sep in s outside string literals and brackets.
func lastKeyword(s, sep string) int {
	found := -1
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '"', '\'', '`':
			q := s[i]
			for i++; i < len(s) && s[i] != q; i++ {
				if s[i] == '\\' && q != '`' {
					i++
				}
			}
		default:
			if depth == 0 && strings.HasPrefix(s[i:], sep) {
				found = i
			}
		}
	}
	return found
}

func isNameStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

func (l *Lexer) readName(stop string) string {
	start := l.off
	for l.off < len(l.src) && !isSpace(l.src[l.off]) && !strings.ContainsRune(stop, rune(l.src[l.off])) {
		l.off++
	}
	return l.src[start:l.off]
}

func (l *Lexer) skipSpace() {
	for l.off < len(l.src) && isSpace(l.src[l.off]) {
		l.off++
	}
}

func (l *Lexer) lexTag() Token {
	start := l.off
	if l.src[l.off+1] == '!' {
		end := strings.IndexByte(l.src[l.off:], '>')
		if end < 0 {
			l.errorf(start, "unterminated <!")
			l.off = len(l.src)
		} else {
			l.off += end + 1
		}
		return Token{Kind: TextTok, Pos: l.pos(start), Value: l.src[start:l.off], ValuePos: l.pos(start)}
	}
	if l.src[l.off+1] == '/' {
		l.off += 2
		name := l.readName(">")
		l.skipSpace()
		if l.off < len(l.src) && l.src[l.off] == '>' {
			l.off++
		} else {
			l.errorf(start, "malformed closing tag </"+name+">")
			l.off = l.recoverAfter(l.off)
		}
		return Token{Kind: CloseTok, Pos: l.pos(start), Tag: name}
	}
	l.off++
	tok := Token{Kind: OpenTok, Pos: l.pos(start), Tag: l.readName("/>{<")}
	for {
		l.skipSpace()
		if l.off >= len(l.src) {
			l.errorf(start, "unterminated tag <"+tok.Tag+">")
			return tok
		}
		if strings.HasPrefix(l.src[l.off:], "/>") {
			l.off += 2
			tok.SelfClosing = true
			return tok
		}
		if l.src[l.off] == '>' {
			l.off++
			break
		}
		if !l.lexAttr(&tok) {
			l.off = l.recoverAfter(l.off)
			return tok
		}
	}
	if l.isRaw != nil && l.isRaw(tok.Tag) {
		l.lexRawBody(tok.Tag, true)
	} else if tok.Tag == "script" || tok.Tag == "style" {
		l.lexRawBody(tok.Tag, false)
	}
	return tok
}

func (l *Lexer) lexAttr(tok *Token) bool {
	at := l.off
	if strings.HasPrefix(l.src[at:], "{...") {
		end := l.scanBraces(at)
		if end < 0 {
			l.errorf(at, "unterminated {... in <"+tok.Tag+">")
			return false
		}
		tok.Attrs = append(tok.Attrs, &Attribute{Pos: l.pos(at), Name: "...", Kind: AttrExpr, Value: l.src[at+4 : end-1], ValuePos: l.pos(at + 4), Spread: true})
		l.off = end
		return true
	}
	if l.src[at] == '{' || l.src[at] == '<' {
		l.errorf(at, "expected attribute name in <"+tok.Tag+">")
		return false
	}
	name := l.readName("=/>")
	if name == "" {
		l.errorf(at, "unexpected "+strconv.QuoteRune(rune(l.src[at]))+" in <"+tok.Tag+">")
		l.off = at + 1
		return false
	}
	a := &Attribute{Pos: l.pos(at), Name: name, Kind: AttrBare}
	tok.Attrs = append(tok.Attrs, a)
	save := l.off
	l.skipSpace()
	if l.off >= len(l.src) || l.src[l.off] != '=' {
		l.off = save
		if len(a.Name) > 1 && strings.HasSuffix(a.Name, "?") {
			l.errorf(at, a.Name+" needs a {expression} value")
		}
		return true
	}
	l.off++
	l.skipSpace()
	if l.off >= len(l.src) {
		l.errorf(at, "missing value for attribute "+a.Name)
		return false
	}
	switch c := l.src[l.off]; c {
	case '"', '\'':
		end := strings.IndexByte(l.src[l.off+1:], c)
		if end < 0 {
			l.errorf(l.off, "unterminated attribute value")
			return false
		}
		a.Kind = AttrStatic
		a.ValuePos = l.pos(l.off + 1)
		a.Value = l.src[l.off+1 : l.off+1+end]
		l.off += end + 2
	case '{':
		end := l.scanBraces(l.off)
		if end < 0 {
			l.errorf(l.off, "unterminated { in attribute "+a.Name)
			return false
		}
		a.Kind = AttrExpr
		a.ValuePos = l.pos(l.off + 1)
		a.Value = l.src[l.off+1 : end-1]
		l.off = end
	default:
		a.Kind = AttrStatic
		a.ValuePos = l.pos(l.off)
		a.Value = l.readName(">")
	}
	if name, ok := strings.CutSuffix(a.Name, "?"); ok && name != "" {
		if a.Kind != AttrExpr {
			l.errorf(at, a.Name+" needs a {expression} value")
		}
		a.Name, a.Optional = name, true
	}
	return true
}

// lexRawBody queues the body up to the matching close tag. A plugin raw body
// becomes a RawTok; script and style bodies become plain text.
func (l *Lexer) lexRawBody(tag string, plugin bool) {
	start := l.off
	closer := "</" + tag
	end := -1
	for i := start; ; {
		j := strings.Index(l.src[i:], closer)
		if j < 0 {
			break
		}
		k := i + j + len(closer)
		for k < len(l.src) && isSpace(l.src[k]) {
			k++
		}
		if k < len(l.src) && l.src[k] == '>' {
			end = i + j
			break
		}
		i = k
	}
	if end < 0 {
		l.errorf(start, "unclosed raw element <"+tag+">")
		end = len(l.src)
	}
	kind := TextTok
	if plugin {
		kind = RawTok
	}
	l.queue = append(l.queue, Token{Kind: kind, Pos: l.pos(start), Value: l.src[start:end], ValuePos: l.pos(start)})
	l.off = end
}
