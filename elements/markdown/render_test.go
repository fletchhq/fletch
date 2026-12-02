package markdown

import (
	"regexp"
	"strings"
	"testing"
)

func TestRender(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"atx headings", "# One\n### Three ###\n####### seven", "<h1>One</h1>\n<h3>Three</h3>\n<p>####### seven</p>"},
		{"setext headings", "Title\n=====\nSub\n---", "<h1>Title</h1>\n<h2>Sub</h2>"},
		{"paragraphs", "one\ntwo\n\nthree", "<p>one\ntwo</p>\n<p>three</p>"},
		{"hard breaks", "a  \nb\\\nc", "<p>a<br>\nb<br>\nc</p>"},
		{"emphasis", "*em* _em_ **strong** __strong__ ***both***", "<p><em>em</em> <em>em</em> <strong>strong</strong> <strong>strong</strong> <strong><em>both</em></strong></p>"},
		{"nested emphasis", "*a **b** c*", "<p><em>a <strong>b</strong> c</em></p>"},
		{"intraword underscore", "snake_case_name and 2*3*4", "<p>snake_case_name and 2<em>3</em>4</p>"},
		{"unmatched", "a * b ** c _d", "<p>a * b ** c _d</p>"},
		{"code span", "use `a < b` and ``x ` y``", "<p>use <code>a &lt; b</code> and <code>x ` y</code></p>"},
		{"code span hides emphasis", "`*not em*`", "<p><code>*not em*</code></p>"},
		{"backslash escapes", `\*not em\* \# \<b\>`, "<p>*not em* # &lt;b&gt;</p>"},
		{"fenced code", "```go\nfunc main() {\n\t<b>{x}</b>\n}\n```", "<pre><code class=\"language-go\">func main() {\n    &lt;b&gt;{x}&lt;/b&gt;\n}\n</code></pre>"},
		{"tilde fence unclosed", "~~~\ncode", "<pre><code>code\n</code></pre>"},
		{"indented code", "    x := 1\n    y := 2", "<pre><code>x := 1\ny := 2\n</code></pre>"},
		{"link", `[Fletch](https://example.com/a?b=1&c=2 "The \"title\"")`, `<p><a href="https://example.com/a?b=1&amp;c=2" title="The &#34;title&#34;">Fletch</a></p>`},
		{"relative link with emphasis", "[*docs*](/docs#top)", `<p><a href="/docs#top"><em>docs</em></a></p>`},
		{"angle link", "[x](<a b.html>)", `<p><a href="a b.html">x</a></p>`},
		{"image", `![A *cat*](img/cat.png "Cat")`, `<p><img src="img/cat.png" alt="A cat" title="Cat"></p>`},
		{"autolinks", "<https://fletch.dev> and <me@example.com>", `<p><a href="https://fletch.dev">https://fletch.dev</a> and <a href="mailto:me@example.com">me@example.com</a></p>`},
		{"unordered list", "- one\n- two\n  continued\n- three", "<ul>\n<li>one</li>\n<li>two\ncontinued</li>\n<li>three</li>\n</ul>"},
		{"ordered list with start", "3. three\n4. four", "<ol start=\"3\">\n<li>three</li>\n<li>four</li>\n</ol>"},
		{"nested list", "- a\n  - b\n  - c\n- d", "<ul>\n<li>a\n<ul>\n<li>b</li>\n<li>c</li>\n</ul></li>\n<li>d</li>\n</ul>"},
		{"loose list", "- a\n\n- b", "<ul>\n<li>\n<p>a</p>\n</li>\n<li>\n<p>b</p>\n</li>\n</ul>"},
		{"marker change ends list", "- a\n* b", "<ul>\n<li>a</li>\n</ul>\n<ul>\n<li>b</li>\n</ul>"},
		{"list interrupts paragraph", "para\n- item", "<p>para</p>\n<ul>\n<li>item</li>\n</ul>"},
		{"blockquote", "> quoted *text*\n> more\n>\n> - item", "<blockquote>\n<p>quoted <em>text</em>\nmore</p>\n<ul>\n<li>item</li>\n</ul>\n</blockquote>"},
		{"thematic breaks", "a\n\n***\n- - -\n___", "<p>a</p>\n<hr>\n<hr>\n<hr>"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := render(tt.in); got != tt.want {
				t.Errorf("render(%q)\n got  %q\n want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRenderEscapesEverything(t *testing.T) {
	tests := []struct{ in, want string }{
		{`<script>alert(1)</script>`, "<p>&lt;script&gt;alert(1)&lt;/script&gt;</p>"},
		{`<img src=x onerror=alert(1)>`, "<p>&lt;img src=x onerror=alert(1)&gt;</p>"},
		{`[x](javascript:alert(1))`, "<p>x</p>"},
		{"[x](JaVa\tScRiPt:alert(1))", "<p>[x](JaVa\tScRiPt:alert(1))</p>"},
		{`[x](<java	script:alert(1)>)`, "<p>x</p>"},
		{`[x](data:text/html;base64,PHNjcmlwdD4=)`, "<p>x</p>"},
		{`[x](vbscript:msgbox)`, "<p>x</p>"},
		{`![x](javascript:alert(1))`, "<p>x</p>"},
		{`<javascript:alert(1)>`, "<p>&lt;javascript:alert(1)&gt;</p>"},
		{`[x](javascript&#58;alert(1))`, `<p><a href="javascript&amp;#58;alert(1)">x</a></p>`},
		{`[x](" onmouseover="alert(1))`, `<p>[x](&#34; onmouseover=&#34;alert(1))</p>`},
		{`[a](https://x.com/" onclick="y)`, `<p>[a](https://x.com/&#34; onclick=&#34;y)</p>`},
		{"```\"><script>\nx\n```", "<pre><code class=\"language-&#34;&gt;&lt;script&gt;\">x\n</code></pre>"},
		{"# <i>t</i>", "<h1>&lt;i&gt;t&lt;/i&gt;</h1>"},
		{"`</code><script>`", "<p><code>&lt;/code&gt;&lt;script&gt;</code></p>"},
	}
	for _, tt := range tests {
		if got := render(tt.in); got != tt.want {
			t.Errorf("render(%q)\n got  %q\n want %q", tt.in, got, tt.want)
		}
	}
}

// FuzzRender checks that every tag in the output is one the renderer
// writes and that no javascript: URL gets through.
func FuzzRender(f *testing.F) {
	for _, seed := range []string{
		"<script>x</script>", "[a](javascript:x)", "*a **b** c*", "- a\n  - b\n\n- c", "> # h\n> ```\n> <b>",
		"![i](x \"t\")", "`a` <https://x> <m@x.y>", "1. a\n2) b", "a  \nb\\\nc", "    code\n\n  - x",
	} {
		f.Add(seed)
	}
	allowed := regexp.MustCompile(`^</?(p|h[1-6]|em|strong|code|pre|a|img|ul|ol|li|blockquote|hr|br)(\s|>|$)`)
	tag := regexp.MustCompile(`<[^>]*>?`)
	f.Fuzz(func(t *testing.T, in string) {
		out := render(in)
		for _, m := range tag.FindAllString(out, -1) {
			if !allowed.MatchString(m) {
				t.Fatalf("render(%q) wrote tag %q:\n%s", in, m, out)
			}
			if strings.Contains(strings.ToLower(m), "javascript:") {
				t.Fatalf("render(%q) wrote a javascript: URL:\n%s", in, out)
			}
		}
	})
}
