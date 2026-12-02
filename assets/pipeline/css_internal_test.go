package pipeline

import (
	"context"
	"testing"
	"testing/fstest"
)

func TestUsesTailwind(t *testing.T) {
	src := fstest.MapFS{
		"tw.css":     {Data: []byte(`@import "tailwindcss";`)},
		"tw2.css":    {Data: []byte(`@import url("tailwindcss/theme.css");`)},
		"legacy.css": {Data: []byte("@tailwind base;")},
		"apply.css":  {Data: []byte(".a{@apply p-4}")},
		"plain.css":  {Data: []byte(`/* @import "tailwindcss" */ @import "./sub/x.css"; a{b:c}`)},
		"sub/x.css":  {Data: []byte(`@import "../plain.css"; .x{}`)},
		"viaimp.css": {Data: []byte(`@import "./tw.css";`)},
		"remote.css": {Data: []byte(`@import url("https://x.example/tailwindcss.css");`)},
	}
	want := map[string]bool{"tw.css": true, "tw2.css": true, "legacy.css": true, "apply.css": true, "plain.css": false, "viaimp.css": true, "remote.css": false}
	for name, w := range want {
		if got := usesTailwind(src, name); got != w {
			t.Errorf("usesTailwind(%s) = %v, want %v", name, got, w)
		}
	}
}

type spy struct{ called *string }

func (spy) Name() string      { return "spy" }
func (spy) Match(string) bool { return true }
func (s spy) Transform(_ context.Context, in Input) (Output, error) {
	*s.called = in.Logical
	return Output{Files: []File{{Path: in.Logical}}}, nil
}

func TestCSSAutoRoutesWithoutNetwork(t *testing.T) {
	src := fstest.MapFS{
		"tw.css":    {Data: []byte(`@import "tailwindcss";`)},
		"plain.css": {Data: []byte("a{b:c}")},
	}
	var tw string
	c := cssAuto{tailwind: spy{&tw}, plain: CSSImports()}
	if _, err := c.Transform(context.Background(), Input{Logical: "plain.css", Src: src}); err != nil || tw != "" {
		t.Fatalf("plain stylesheet reached Tailwind: %q, %v", tw, err)
	}
	if _, err := c.Transform(context.Background(), Input{Logical: "tw.css", Src: src}); err != nil || tw != "tw.css" {
		t.Fatalf("Tailwind stylesheet routed to %q, %v", tw, err)
	}
}

func TestUsesTailwindIgnoresStringsAndFollowsURLImports(t *testing.T) {
	src := fstest.MapFS{
		"quoted.css":      {Data: []byte(`.hint::before{content: "Write @apply here"} .b{content:'@tailwind base; @theme'}`)},
		"escaped.css":     {Data: []byte(`.a{content:"\"@apply"} .b{content:'it\'s @source'}`)},
		"commentq.css":    {Data: []byte(`/* "unclosed */ .a{b:c}`)},
		"url-bare.css":    {Data: []byte(`@import url(child.css);`)},
		"url-single.css":  {Data: []byte(`@import url( 'child.css' ) screen;`)},
		"url-double.css":  {Data: []byte(`@import url("child.css");`)},
		"url-quoted.css":  {Data: []byte(`@import url(quoted.css);`)},
		"url-tw.css":      {Data: []byte(`@import url(tailwindcss);`)},
		"url-upper.css":   {Data: []byte(`@import URL(child.css);`)},
		"url-upperq.css":  {Data: []byte(`@import Url("child.css");`)},
		"url-uppertw.css": {Data: []byte(`@import URL(tailwindcss);`)},
		"crlf.css":        {Data: []byte(".a{content:\"one\\\r\n@apply p-4\"} .b{}")},
		"cr.css":          {Data: []byte(".a{content:'one\\\r@tailwind base'} .b{}")},
		"crlf-code.css":   {Data: []byte(".a{content:\"x\"}\r\n.b{@apply p-4}")},
		"child.css":       {Data: []byte(`.c{@apply p-4}`)},
	}
	want := map[string]bool{
		"quoted.css": false, "escaped.css": false, "commentq.css": false,
		"url-bare.css": true, "url-single.css": true, "url-double.css": true,
		"url-quoted.css": false, "url-tw.css": true,
		"url-upper.css": true, "url-upperq.css": true, "url-uppertw.css": true,
		"crlf.css": false, "cr.css": false, "crlf-code.css": true,
	}
	for name, w := range want {
		if got := usesTailwind(src, name); got != w {
			t.Errorf("usesTailwind(%s) = %v, want %v", name, got, w)
		}
	}
}
