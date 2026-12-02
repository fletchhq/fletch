package compiler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

const fuzzMaxInput = 64 << 10

func FuzzParse(f *testing.F) {
	seeds := []string{
		"",
		"<div>hello</div>",
		segCrest,
		"<p>{s.Name}</p>{if s.Open}<b>x</b>{else}<i>y</i>{/if}",
		"{for _, it := range s.Items key it}<li>{it}</li>{/for}",
		"<CodeShot lang=\"go\">\nfunc main() { if a < b && c > d { } }\n</div> {if}\n</CodeShot>",
		"<CodeShot lang=\"go\">never closed",
		"<CodeShot lang=\"go\"></CodeShot><CodeShot lang=go>x</CodeShot>",
		"<script>if (a < b) { x = '</div>' }</script><style>a>b{}</style>",
		"<div",
		"<div class=\"unclosed>text</div>",
		"<div class='a\"b'>",
		"<div title={s.Cls",
		"<div title={\"}\"}>x</div>",
		"{",
		"{{{{{{{{",
		"{if",
		"{if s.A}",
		"{/if}{/for}{else}",
		"{for x := range",
		"<!-- never closed",
		"<!-- a --><!-- b -->",
		"</div></p></span>",
		"<br><img src=a><input/>",
		"<div></span></div>",
		"<a on:click={s.Save} class:on={s.Open} show={s.Open}>x</a>",
		"<>{}</>",
		"<\x00div>\xff\xfe{\x00}",
		strings.Repeat("{if s.A}", 200) + "x" + strings.Repeat("{/if}", 200),
		strings.Repeat("{for _, a := range s.Items key a}", 150) + strings.Repeat("{/for}", 150),
		strings.Repeat("<div>", 500) + strings.Repeat("</div>", 500),
		strings.Repeat("<div>", 500),
		strings.Repeat("{", 5000),
		strings.Repeat("<a ", 2000),
		"<Unknown attr={1}>x</Unknown>",
		"<Avatar src={s.Name}/>",
		"<x</div>",
		"<x / y>",
		"<x a=1 /b>",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	mod := f.TempDir()
	dir := filepath.Join(mod, "views")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg.go"), []byte(segView), 0o644); err != nil {
		f.Fatal(err)
	}
	pkg, err := loadPackage(dir)
	if err != nil {
		f.Fatal(err)
	}
	c := New(
		WithPlugins(codeShot{builds: new(atomic.Int32)}),
		WithSink(plugin.DirSink(filepath.Join(mod, "assets"), "/assets")),
		WithCache(plugin.FileCache(filepath.Join(mod, "cache"))),
	)

	f.Fuzz(func(t *testing.T, src []byte) {
		if len(src) > fuzzMaxInput {
			t.Skip()
		}
		start := time.Now()

		plain := ast.Parse("fuzz.crest", src)
		if plain == nil {
			t.Fatal("Parse returned nil")
		}
		raw := ast.Parse("fuzz.crest", src, ast.WithRawTags(c.isRaw))
		if raw == nil {
			t.Fatal("Parse with raw tags returned nil")
		}
		for _, e := range raw.Errors {
			if e == nil {
				t.Fatal("nil entry in File.Errors")
			}
		}

		out := c.compile(context.Background(), filepath.Join(dir, "seg.crest"), src, pkg)
		if out == nil {
			t.Fatal("compile returned nil Output")
		}
		if !HasErrors(out.Diagnostics) && len(out.Code) == 0 {
			t.Fatal("no errors but no generated code")
		}

		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("pathological input took %v for %d bytes", d, len(src))
		}
	})
}
