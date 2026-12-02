package markdown

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// render converts Markdown to HTML. Every byte of input reaches the output
// HTML-escaped or as markup this file writes.
func render(src string) string {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
	src = strings.ReplaceAll(src, "\x00", "�")
	var b strings.Builder
	renderBlocks(&b, strings.Split(src, "\n"), false)
	return strings.TrimSuffix(b.String(), "\n")
}

var (
	atxHeading   = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)
	thematic     = regexp.MustCompile(`^ {0,3}(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	fenceOpen    = regexp.MustCompile("^( {0,3})(`{3,}|~{3,})[ \\t]*([^`]*?)[ \\t]*$")
	setextH1     = regexp.MustCompile(`^ {0,3}=+[ \t]*$`)
	setextH2     = regexp.MustCompile(`^ {0,3}-+[ \t]*$`)
	listItem     = regexp.MustCompile(`^( {0,3})([-*+]|(\d{1,9})([.)]))([ \t]+|$)`)
	blockquoteRe = regexp.MustCompile(`^ {0,3}> ?`)
)

func isBlank(line string) bool { return strings.TrimSpace(line) == "" }

// expandTabs replaces leading tabs with spaces to the next multiple of 4,
// so indentation can be measured in columns.
func expandTabs(line string) string {
	if !strings.Contains(line, "\t") {
		return line
	}
	var b strings.Builder
	col := 0
	for i, r := range line {
		switch r {
		case '\t':
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
		case ' ':
			b.WriteByte(' ')
			col++
		default:
			b.WriteString(line[i:])
			return b.String()
		}
	}
	return b.String()
}

func indent(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// interrupts reports whether line starts a block that ends a paragraph.
func interrupts(line string) bool {
	return atxHeading.MatchString(line) || thematic.MatchString(line) || fenceOpen.MatchString(line) ||
		blockquoteRe.MatchString(line) || listItem.MatchString(line)
}

// renderBlocks renders lines as blocks. In a tight list item, paragraphs
// are written without <p>.
func renderBlocks(b *strings.Builder, lines []string, tight bool) {
	for i := range lines {
		lines[i] = expandTabs(lines[i])
	}
	for i := 0; i < len(lines); {
		line := lines[i]
		switch {
		case isBlank(line):
			i++

		case fenceOpen.MatchString(line):
			m := fenceOpen.FindStringSubmatch(line)
			ind, fence, info := len(m[1]), m[2], m[3]
			i++
			var body []string
			for ; i < len(lines); i++ {
				l := lines[i]
				t := strings.TrimLeft(l, " ")
				if indent(l) <= 3 && strings.HasPrefix(t, fence[:1]) && len(strings.TrimRight(t, " \t")) >= len(fence) && strings.Trim(strings.TrimRight(t, " \t"), fence[:1]) == "" {
					i++
					break
				}
				body = append(body, l[min(ind, indent(l)):])
			}
			b.WriteString("<pre><code")
			if lang, _, _ := strings.Cut(info, " "); lang != "" {
				b.WriteString(` class="language-` + html.EscapeString(unescapeBackslash(lang)) + `"`)
			}
			b.WriteString(">")
			for _, l := range body {
				b.WriteString(html.EscapeString(l) + "\n")
			}
			b.WriteString("</code></pre>\n")

		case atxHeading.MatchString(line):
			m := atxHeading.FindStringSubmatch(line)
			n := strconv.Itoa(len(m[1]))
			b.WriteString("<h" + n + ">" + inline(strings.TrimSpace(m[2])) + "</h" + n + ">\n")
			i++

		case thematic.MatchString(line):
			b.WriteString("<hr>\n")
			i++

		case blockquoteRe.MatchString(line):
			var inner []string
			for i < len(lines) && blockquoteRe.MatchString(lines[i]) {
				inner = append(inner, blockquoteRe.ReplaceAllString(lines[i], ""))
				i++
			}
			b.WriteString("<blockquote>\n")
			renderBlocks(b, inner, false)
			b.WriteString("</blockquote>\n")

		case listItem.MatchString(line):
			i = renderList(b, lines, i)

		case indent(line) >= 4:
			var body []string
			for i < len(lines) && (indent(lines[i]) >= 4 || isBlank(lines[i])) {
				body = append(body, lines[i])
				i++
			}
			for len(body) > 0 && isBlank(body[len(body)-1]) {
				body = body[:len(body)-1]
			}
			b.WriteString("<pre><code>")
			for _, l := range body {
				if len(l) >= 4 {
					l = l[4:]
				} else {
					l = ""
				}
				b.WriteString(html.EscapeString(l) + "\n")
			}
			b.WriteString("</code></pre>\n")

		default:
			para := []string{strings.TrimLeft(line, " ")}
			i++
			heading := ""
			for i < len(lines) && !isBlank(lines[i]) {
				switch {
				case setextH1.MatchString(lines[i]):
					heading = "1"
				case setextH2.MatchString(lines[i]):
					heading = "2"
				}
				if heading != "" {
					i++
					break
				}
				if interrupts(lines[i]) {
					break
				}
				para = append(para, strings.TrimLeft(lines[i], " "))
				i++
			}
			text := inline(strings.TrimRight(strings.Join(para, "\n"), " \t"))
			switch {
			case heading != "":
				b.WriteString("<h" + heading + ">" + text + "</h" + heading + ">\n")
			case tight:
				b.WriteString(text + "\n")
			default:
				b.WriteString("<p>" + text + "</p>\n")
			}
		}
	}
}

// renderList renders the list that starts at lines[start] and returns the
// index after it. Items of a different marker end the list.
func renderList(b *strings.Builder, lines []string, start int) int {
	first := listItem.FindStringSubmatch(lines[start])
	ordered := first[3] != ""
	marker := first[2]
	if ordered {
		marker = first[4]
	}
	sameList := func(m []string) bool {
		if ordered {
			return m[3] != "" && m[4] == marker
		}
		return m[3] == "" && m[2] == marker
	}

	var items [][]string
	loose := false
	i := start
	for i < len(lines) {
		m := listItem.FindStringSubmatch(lines[i])
		if m == nil || !sameList(m) {
			break
		}
		content := len(m[0])
		if m[5] == "" || len(m[5]) > 4 {
			content = len(m[1]) + len(m[2]) + 1
		}
		item := []string{strings.TrimLeft(lines[i][min(len(lines[i]), len(m[1])+len(m[2])):], " ")}
		i++
		for i < len(lines) {
			l := lines[i]
			if isBlank(l) {
				j := i
				for j < len(lines) && isBlank(lines[j]) {
					j++
				}
				if j < len(lines) && indent(lines[j]) >= content {
					item = append(item, "")
					loose = true
					i = j
					continue
				}
				if j < len(lines) {
					if m := listItem.FindStringSubmatch(lines[j]); m != nil && sameList(m) && indent(lines[j]) < content {
						loose = true
					}
				}
				i = j
				break
			}
			if indent(l) >= content {
				item = append(item, l[content:])
				i++
				continue
			}
			if interrupts(l) {
				break
			}
			item = append(item, strings.TrimLeft(l, " "))
			i++
		}
		items = append(items, item)
	}

	tag := "ul"
	open := "<ul>"
	if ordered {
		tag = "ol"
		open = "<ol>"
		if n, _ := strconv.Atoi(first[3]); n != 1 {
			open = `<ol start="` + strconv.Itoa(n) + `">`
		}
	}
	b.WriteString(open + "\n")
	for _, item := range items {
		var inner strings.Builder
		renderBlocks(&inner, item, !loose)
		body := inner.String()
		if !loose {
			body = strings.TrimSuffix(body, "\n")
		} else {
			body = "\n" + body
		}
		b.WriteString("<li>" + body + "</li>\n")
	}
	b.WriteString("</" + tag + ">\n")
	return i
}

func isPunct(c byte) bool {
	return c < utf8.RuneSelf && unicode.IsPunct(rune(c)) || strings.IndexByte("$+<=>^`|~", c) >= 0
}

func unescapeBackslash(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isPunct(s[i+1]) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// safeURL reports whether a link or image URL may be written. Browsers
// drop tabs and newlines inside a scheme, so they are removed first.
func safeURL(u string) bool {
	u = strings.Map(func(r rune) rune {
		if r < 0x21 || r == 0x7f {
			return -1
		}
		return r
	}, u)
	colon := strings.IndexByte(u, ':')
	if colon < 0 {
		return true
	}
	if i := strings.IndexAny(u, "/?#"); i >= 0 && i < colon {
		return true
	}
	switch strings.ToLower(u[:colon]) {
	case "http", "https", "mailto", "tel":
		return true
	}
	return false
}

// inline renders the inline content of one block.
func inline(s string) string {
	var b strings.Builder
	inlineTo(&b, s, false)
	return b.String()
}

func inlineTo(b *strings.Builder, s string, inLink bool) {
	text := 0
	flush := func(end int) {
		b.WriteString(html.EscapeString(s[text:end]))
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && s[i+1] == '\n':
			flush(i)
			b.WriteString("<br>\n")
			i += 2
			text = i
			continue

		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			flush(i)
			b.WriteString(html.EscapeString(s[i+1 : i+2]))
			i += 2
			text = i
			continue

		case c == '\n':
			end := i
			hard := strings.HasSuffix(s[text:i], "  ")
			for end > text && s[end-1] == ' ' {
				end--
			}
			flush(end)
			if hard {
				b.WriteString("<br>")
			}
			b.WriteByte('\n')
			i++
			for i < len(s) && s[i] == ' ' {
				i++
			}
			text = i
			continue

		case c == '`':
			n := run(s, i, '`')
			if j := closingRun(s, i+n, '`', n); j >= 0 {
				flush(i)
				code := strings.ReplaceAll(s[i+n:j], "\n", " ")
				if len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
					code = code[1 : len(code)-1]
				}
				b.WriteString("<code>" + html.EscapeString(code) + "</code>")
				i = j + n
				text = i
				continue
			}
			i += n
			continue

		case c == '<':
			if end := strings.IndexByte(s[i:], '>'); end > 0 && !inLink {
				u := s[i+1 : i+end]
				if autolink(u) && safeURL(u) {
					flush(i)
					href := u
					if !strings.Contains(u, ":") {
						href = "mailto:" + u
					}
					b.WriteString(`<a href="` + html.EscapeString(href) + `">` + html.EscapeString(u) + "</a>")
					i += end + 1
					text = i
					continue
				}
			}

		case c == '!' && i+1 < len(s) && s[i+1] == '[':
			if label, dest, title, end, ok := link(s, i+1); ok {
				flush(i)
				if safeURL(dest) {
					b.WriteString(`<img src="` + html.EscapeString(dest) + `" alt="` + html.EscapeString(plainText(label)) + `"`)
					if title != "" {
						b.WriteString(` title="` + html.EscapeString(title) + `"`)
					}
					b.WriteString(">")
				} else {
					b.WriteString(html.EscapeString(plainText(label)))
				}
				i = end
				text = i
				continue
			}

		case c == '[' && !inLink:
			if label, dest, title, end, ok := link(s, i); ok {
				flush(i)
				if safeURL(dest) {
					b.WriteString(`<a href="` + html.EscapeString(dest) + `"`)
					if title != "" {
						b.WriteString(` title="` + html.EscapeString(title) + `"`)
					}
					b.WriteString(">")
					inlineTo(b, label, true)
					b.WriteString("</a>")
				} else {
					inlineTo(b, label, true)
				}
				i = end
				text = i
				continue
			}

		case c == '*' || c == '_':
			n := run(s, i, c)
			if canOpen(s, i, n, c) {
				if size, j := emphasis(s, i, n, c); j >= 0 {
					flush(i)
					tag := "em"
					if size == 2 {
						tag = "strong"
					}
					b.WriteString("<" + tag + ">")
					inlineTo(b, s[i+size:j], inLink)
					b.WriteString("</" + tag + ">")
					i = j + size
					text = i
					continue
				}
			}
			i += n
			continue
		}
		i++
	}
	flush(len(s))
}

// emphasis finds the closer of the strongest emphasis the opening run of n
// c's at s[i] can start: strong (2) before em (1).
func emphasis(s string, i, n int, c byte) (size, closer int) {
	for _, size := range []int{2, 1} {
		if n >= size {
			if j := closingEmphasis(s, i+size, c, size); j >= 0 {
				return size, j
			}
		}
	}
	return 0, -1
}

var autolinkScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\s<>]*$`)
var autolinkEmail = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

func autolink(u string) bool { return autolinkScheme.MatchString(u) || autolinkEmail.MatchString(u) }

func run(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// closingRun finds a run of exactly n c's at or after i.
func closingRun(s string, i int, c byte, n int) int {
	for i < len(s) {
		j := strings.IndexByte(s[i:], c)
		if j < 0 {
			return -1
		}
		j += i
		if m := run(s, j, c); m == n {
			return j
		} else {
			i = j + m
		}
	}
	return -1
}

func spaceAt(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return unicode.IsSpace(r)
}

func alnumBefore(s string, i int) bool {
	if i <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func canOpen(s string, i, n int, c byte) bool {
	if spaceAt(s, i+n) {
		return false
	}
	return c == '*' || !alnumBefore(s, i)
}

// closingEmphasis finds a closing run of size c's after i that is not
// preceded by whitespace, skipping code spans.
func closingEmphasis(s string, i int, c byte, size int) int {
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '`':
			n := run(s, j, '`')
			if k := closingRun(s, j+n, '`', n); k >= 0 {
				j = k + n - 1
			}
			continue
		case '\\':
			j++
			continue
		case c:
		default:
			continue
		}
		n := run(s, j, c)
		if j == i || spaceAt(s, j-1) {
			j += n - 1
			continue
		}
		if c == '_' && j+n < len(s) && !spaceAt(s, j+n) && alnumBefore(s, j+n+1) {
			j += n - 1
			continue
		}
		if n >= size {
			if size == 1 && n == 2 {
				j += n - 1
				continue
			}
			return j + n - size
		}
		j += n - 1
	}
	return -1
}

// link parses [label](dest "title") at s[i] == '['.
func link(s string, i int) (label, dest, title string, end int, ok bool) {
	depth := 0
	j := i
	for ; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '`':
			n := run(s, j, '`')
			if k := closingRun(s, j+n, '`', n); k >= 0 {
				j = k + n - 1
			} else {
				j += n - 1
			}
		case '[':
			depth++
		case ']':
			depth--
		}
		if depth == 0 {
			break
		}
	}
	if j >= len(s) || j+1 >= len(s) || s[j+1] != '(' {
		return "", "", "", 0, false
	}
	label = s[i+1 : j]
	k := j + 2
	for k < len(s) && (s[k] == ' ' || s[k] == '\n') {
		k++
	}
	if k < len(s) && s[k] == '<' {
		e := strings.IndexAny(s[k+1:], ">\n")
		if e < 0 || s[k+1+e] != '>' {
			return "", "", "", 0, false
		}
		dest = s[k+1 : k+1+e]
		k += e + 2
	} else {
		parens := 0
		start := k
		for ; k < len(s); k++ {
			c := s[k]
			if c == '\\' && k+1 < len(s) {
				k++
				continue
			}
			if c == '(' {
				parens++
			}
			if c == ')' {
				if parens == 0 {
					break
				}
				parens--
			}
			if c == ' ' || c == '\n' || c < 0x20 {
				break
			}
		}
		dest = s[start:k]
	}
	for k < len(s) && (s[k] == ' ' || s[k] == '\n') {
		k++
	}
	if k < len(s) && (s[k] == '"' || s[k] == '\'') {
		q := s[k]
		e := k + 1
		for e < len(s) && s[e] != q {
			if s[e] == '\\' {
				e++
			}
			e++
		}
		if e >= len(s) {
			return "", "", "", 0, false
		}
		title = unescapeBackslash(s[k+1 : e])
		k = e + 1
		for k < len(s) && (s[k] == ' ' || s[k] == '\n') {
			k++
		}
	}
	if k >= len(s) || s[k] != ')' {
		return "", "", "", 0, false
	}
	return label, unescapeBackslash(dest), title, k + 1, true
}

// plainText strips Markdown markup from an image label for its alt text.
func plainText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			i++
			b.WriteByte(s[i])
		case strings.IndexByte("*_`[]", c) >= 0:
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
