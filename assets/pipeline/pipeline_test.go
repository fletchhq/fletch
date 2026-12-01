package pipeline

import (
	"context"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/assets"
)

type copyTransformer struct{}

func (copyTransformer) Name() string { return "copy" }

func (copyTransformer) Match(logical string) bool { return true }

func (copyTransformer) Transform(_ context.Context, in Input) (Output, error) {
	b, err := fs.ReadFile(in.Src, in.Logical)
	if err != nil {
		return Output{}, err
	}
	return Output{Files: []File{{Path: in.Logical, Data: b}}, Deps: []string{in.Logical}}, nil
}

type cssTransformer struct{ copyTransformer }

func (cssTransformer) Name() string { return "tailwind" }

func (cssTransformer) Match(logical string) bool { return path.Ext(logical) == ".css" }

type memPipeline struct {
	transformers []Transformer
	src          fstest.MapFS
	built        map[string][]byte
}

var (
	_ Transformer = copyTransformer{}
	_ Pipeline    = (*memPipeline)(nil)
)

func (p *memPipeline) pick(logical string) Transformer {
	for _, t := range p.transformers {
		if t.Match(logical) {
			return t
		}
	}
	return nil
}

func (p *memPipeline) Changed(ctx context.Context, paths []string) ([]DevEvent, error) {
	var events []DevEvent
	for _, logical := range paths {
		t := p.pick(logical)
		out, err := t.Transform(ctx, Input{Logical: logical, Src: p.src, Mode: Dev})
		if err != nil {
			return nil, err
		}
		for _, f := range out.Files {
			p.built[f.Path] = f.Data
		}
		kind := DevReload
		if strings.HasSuffix(logical, ".css") {
			kind = DevCSS
		}
		events = append(events, DevEvent{Kind: kind, Paths: []string{logical}})
	}
	return events, nil
}

func (p *memPipeline) Build(ctx context.Context, dst string) (*assets.Manifest, error) {
	m := &assets.Manifest{Entries: map[string]assets.Asset{}}
	for logical := range p.src {
		out, err := p.pick(logical).Transform(ctx, Input{Logical: logical, Src: p.src, Mode: Prod})
		if err != nil {
			return nil, err
		}
		m.Entries[logical] = assets.Asset{Logical: logical, URL: "/assets/" + out.Files[0].Path}
	}
	return m, nil
}

func (p *memPipeline) Emit(_ context.Context, kind, ext string, data []byte) (assets.Asset, error) {
	name := kind + "." + ext
	p.built[name] = data
	return assets.Asset{Logical: name, URL: "/assets/" + name}, nil
}

func (p *memPipeline) DevHandler() http.Handler { return http.NotFoundHandler() }

func TestModeString(t *testing.T) {
	if Dev.String() != "dev" || Prod.String() != "prod" || Mode(9).String() != "unknown" {
		t.Fatal("Mode.String mismatch")
	}
	if Dev != 0 {
		t.Fatal("Dev must be the zero Mode")
	}
}

func TestTransformerMatchFirstWins(t *testing.T) {
	p := &memPipeline{transformers: []Transformer{cssTransformer{}, copyTransformer{}}}
	if got := p.pick("app.css").Name(); got != "tailwind" {
		t.Fatalf("css picked %q", got)
	}
	if got := p.pick("logo.svg").Name(); got != "copy" {
		t.Fatalf("svg picked %q", got)
	}
}

func TestPipelineContract(t *testing.T) {
	p := &memPipeline{
		transformers: []Transformer{cssTransformer{}, copyTransformer{}},
		src: fstest.MapFS{
			"app.css":  {Data: []byte("a{}")},
			"logo.svg": {Data: []byte("<svg/>")},
		},
		built: map[string][]byte{},
	}
	ctx := context.Background()

	events, err := p.Changed(ctx, []string{"app.css", "logo.svg"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != DevCSS || events[1].Kind != DevReload {
		t.Fatalf("events = %+v", events)
	}
	if string(p.built["app.css"]) != "a{}" {
		t.Fatalf("built = %v", p.built)
	}

	m, err := p.Build(ctx, t.TempDir())
	if err != nil || len(m.Entries) != 2 {
		t.Fatalf("Build = %+v, %v", m, err)
	}

	a, err := p.Emit(ctx, "island", "wasm", []byte{0})
	if err != nil || a.Logical != "island.wasm" {
		t.Fatalf("Emit = %+v, %v", a, err)
	}
	if p.DevHandler() == nil {
		t.Fatal("DevHandler is nil")
	}
}
