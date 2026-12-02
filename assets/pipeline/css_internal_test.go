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
