package config

import (
	"fmt"
	"strings"
)

// parseDotEnv parses dotenv text: KEY=VALUE lines, optional "export ",
// # comments and blank lines, single-quoted literals, double-quoted values
// with \n \r \t \" \\ escapes (both may span lines), and unquoted values
// whose inline comment starts at whitespace followed by #.
func parseDotEnv(src string) (map[string]string, error) {
	out := map[string]string{}
	p := dotenvParser{src: strings.ReplaceAll(src, "\r\n", "\n"), line: 1}
	for {
		p.skipBlankAndComments()
		if p.eof() {
			return out, nil
		}
		key, err := p.key()
		if err != nil {
			return nil, err
		}
		val, err := p.value()
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
}

type dotenvParser struct {
	src  string
	pos  int
	line int
}

func (p *dotenvParser) eof() bool { return p.pos >= len(p.src) }

func (p *dotenvParser) errf(format string, args ...any) error {
	return fmt.Errorf("line %d: "+format, append([]any{p.line}, args...)...)
}

func (p *dotenvParser) skipSpaces() {
	for !p.eof() && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *dotenvParser) skipToEOL() {
	for !p.eof() && p.src[p.pos] != '\n' {
		p.pos++
	}
}

func (p *dotenvParser) newline() {
	if !p.eof() && p.src[p.pos] == '\n' {
		p.pos++
		p.line++
	}
}

func (p *dotenvParser) skipBlankAndComments() {
	for !p.eof() {
		p.skipSpaces()
		if p.eof() {
			return
		}
		switch p.src[p.pos] {
		case '\n':
			p.newline()
		case '#':
			p.skipToEOL()
			p.newline()
		default:
			return
		}
	}
}

func isKeyByte(c byte, first bool) bool {
	switch {
	case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		return true
	case c >= '0' && c <= '9' || c == '.':
		return !first
	}
	return false
}

func (p *dotenvParser) key() (string, error) {
	if strings.HasPrefix(p.src[p.pos:], "export ") || strings.HasPrefix(p.src[p.pos:], "export\t") {
		p.pos += len("export")
		p.skipSpaces()
	}
	start := p.pos
	for !p.eof() && isKeyByte(p.src[p.pos], p.pos == start) {
		p.pos++
	}
	key := p.src[start:p.pos]
	if key == "" {
		return "", p.errf("expected a variable name")
	}
	p.skipSpaces()
	if p.eof() || p.src[p.pos] != '=' {
		return "", p.errf("expected = after %s", key)
	}
	p.pos++
	p.skipSpaces()
	return key, nil
}

func (p *dotenvParser) value() (string, error) {
	if p.eof() {
		return "", nil
	}
	var val string
	switch q := p.src[p.pos]; q {
	case '\'', '"':
		startLine := p.line
		p.pos++
		var b strings.Builder
		for {
			if p.eof() {
				p.line = startLine
				return "", p.errf("unterminated %c quote", q)
			}
			c := p.src[p.pos]
			p.pos++
			if c == q {
				break
			}
			if c == '\n' {
				p.line++
			}
			if c == '\\' && q == '"' && !p.eof() {
				e := p.src[p.pos]
				p.pos++
				switch e {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\':
					b.WriteByte(e)
				default:
					b.WriteByte('\\')
					b.WriteByte(e)
				}
				continue
			}
			b.WriteByte(c)
		}
		val = b.String()
		p.skipSpaces()
		if !p.eof() && p.src[p.pos] != '\n' && p.src[p.pos] != '#' {
			return "", p.errf("unexpected text after quoted value")
		}
		p.skipToEOL()
	default:
		start := p.pos
		p.skipToEOL()
		val = p.src[start:p.pos]
		for i := range len(val) {
			prev := p.src[start+i-1]
			if val[i] == '#' && (prev == ' ' || prev == '\t') {
				val = val[:i]
				break
			}
		}
		val = strings.TrimRight(val, " \t")
	}
	p.newline()
	return val, nil
}
