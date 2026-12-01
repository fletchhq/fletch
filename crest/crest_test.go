package crest

import (
	"context"
	"strings"
	"testing"
)

func TestWriter(t *testing.T) {
	var b strings.Builder
	w := NewWriter(&b)
	w.Raw("<p")
	w.Attr("class", ClassList("a", ClassIf(true, "b"), ClassIf(false, "c")))
	w.Attr("checked", true)
	w.Attr("hidden", false)
	w.Attr("title", `x"<y`)
	w.Raw(">")
	w.Text("<script>")
	w.Text(42)
	w.Raw("</p>")
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	want := `<p class="a b" checked title="x&#34;&lt;y">&lt;script&gt;42</p>`
	if b.String() != want {
		t.Fatalf("got %s\nwant %s", b.String(), want)
	}
}

func TestAssetURL(t *testing.T) {
	ctx := context.Background()
	if AssetURL(ctx, "gen/a.png") != "gen/a.png" {
		t.Fatal("no resolver should pass through")
	}
	ctx = WithAssetResolver(ctx, AssetResolverFunc(func(l string) string { return "/cdn/" + l }))
	if AssetURL(ctx, "gen/a.png") != "/cdn/gen/a.png" {
		t.Fatal("resolver not used")
	}
}
