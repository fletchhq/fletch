package assets

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

func TestFromContext(t *testing.T) {
	if _, ok := FromContext(context.Background()); ok {
		t.Fatal("empty context has a resolver")
	}
	r := ImportMap(importMapFS())
	got, ok := FromContext(NewContext(context.Background(), r))
	if !ok || got != r {
		t.Fatalf("FromContext = %v %v", got, ok)
	}
	if _, ok := FromContext(NewContext(context.Background(), nil)); ok {
		t.Fatal("a nil resolver counted as set")
	}
}

func TestViteTagsComponent(t *testing.T) {
	r := Vite(ViteManifest(viteFS()))
	want, err := r.Tags(context.Background(), "src/main.ts")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := (ViteTags{Entry: "src/main.ts"}).Render(NewContext(context.Background(), r), &b); err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Fatalf("ViteTags = %q, want %q", b.String(), want)
	}

	dev := Vite(ViteDevServer("http://localhost:5173"))
	b.Reset()
	if err := (ViteTags{Entry: "src/main.ts"}).Render(NewContext(context.Background(), dev), &b); err != nil {
		t.Fatal(err)
	}
	if want := `<script type="module" src="http://localhost:5173/@vite/client"></script>` + "\n" + `<script type="module" src="http://localhost:5173/src/main.ts"></script>`; b.String() != want {
		t.Fatalf("dev ViteTags = %q", b.String())
	}

	for _, ctx := range []context.Context{context.Background(), NewContext(context.Background(), ImportMap(importMapFS()))} {
		b.Reset()
		if err := (ViteTags{Entry: "src/main.ts"}).Render(ctx, &b); err != nil || b.String() != "<!-- assets.ViteTags: the app's assets are not assets.Vite -->" {
			t.Fatalf("ViteTags without a Vite resolver: %q %v", b.String(), err)
		}
	}
	if err := (ViteTags{Entry: "src/nope.ts"}).Render(NewContext(context.Background(), r), &b); err == nil {
		t.Fatal("unknown entry rendered")
	}
}

func TestImportMapTagsComponent(t *testing.T) {
	r := ImportMap(importMapFS())
	tag, err := r.ImportMapTag(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx := NewContext(context.Background(), r)
	var b strings.Builder
	if err := (ImportMapTags{}).Render(ctx, &b); err != nil || b.String() != string(tag) {
		t.Fatalf("ImportMapTags without entry = %q %v", b.String(), err)
	}
	b.Reset()
	if err := (ImportMapTags{Entry: "app"}).Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	if want := string(tag) + "\n" + `<script type="module">import "app";</script>`; b.String() != want {
		t.Fatalf("ImportMapTags = %q", b.String())
	}
	b.Reset()
	if err := (ImportMapTags{Entry: "</script><x>"}).Render(ctx, &b); err != nil || strings.Contains(b.String(), "</script><x>") {
		t.Fatalf("entry not escaped: %q %v", b.String(), err)
	}
	b.Reset()
	if err := (ImportMapTags{}).Render(NewContext(context.Background(), Vite()), &b); err != nil || b.String() != "<!-- assets.ImportMapTags: the app's assets are not assets.ImportMap -->" {
		t.Fatalf("ImportMapTags with a Vite resolver: %q %v", b.String(), err)
	}
	if err := (ImportMapTags{}).Render(NewContext(context.Background(), ImportMap(fstest.MapFS{})), &b); err == nil {
		t.Fatal("missing manifest rendered")
	}
}

func TestViteRuntimeIsDescribed(t *testing.T) {
	d := Vite(ViteRoot("web"), ViteRuntime("bun")).Describe()
	if d.Settings["runtime"] != "bun" || d.Settings["root"] != "web" {
		t.Fatalf("settings = %v", d.Settings)
	}
	if _, ok := Vite(ViteRoot("web")).Describe().Settings["runtime"]; ok {
		t.Fatal("runtime reported when none is set")
	}
}
