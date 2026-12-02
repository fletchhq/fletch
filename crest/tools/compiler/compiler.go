// Package compiler turns .crest templates into Go: a plain Render method
// for server-side HTML and a RenderSlots method for Live, with statics
// tables, fingerprints, handler refs, a source map, and plugin dispatch.
package compiler

import (
	"context"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// Compiler compiles templates with a fixed set of plugins.
type Compiler struct {
	plugins []plugin.ElementPlugin
	specs   []plugin.ElementSpec
	sink    plugin.AssetSink
	cache   plugin.BuildCache

	skipHeader bool
}

// Option configures a Compiler.
type Option func(*Compiler)

// WithPlugins registers element plugins.
func WithPlugins(ps ...plugin.ElementPlugin) Option {
	return func(c *Compiler) { c.plugins = append(c.plugins, ps...) }
}

// WithSink sets where plugins emit artifacts. Default: DirSink(".crest/assets", "/assets").
func WithSink(s plugin.AssetSink) Option { return func(c *Compiler) { c.sink = s } }

// WithCache sets the plugin build cache. Default: FileCache(".crest/cache").
func WithCache(bc plugin.BuildCache) Option { return func(c *Compiler) { c.cache = bc } }

// WithSkipCodeGeneratedComment leaves out the "// Code generated ... DO NOT
// EDIT." header. It is for in-memory copies handed to gopls, which refuses
// edits and some features on generated files; leave it unset for code
// written to disk.
func WithSkipCodeGeneratedComment(skip bool) Option {
	return func(c *Compiler) { c.skipHeader = skip }
}

func New(opts ...Option) *Compiler {
	c := &Compiler{}
	for _, o := range opts {
		o(c)
	}
	if c.sink == nil {
		c.sink = plugin.DirSink(filepath.Join(".crest", "assets"), "/assets")
	}
	if c.cache == nil {
		c.cache = plugin.FileCache(filepath.Join(".crest", "cache"))
	}
	for _, p := range c.plugins {
		c.specs = append(c.specs, p.Spec())
	}
	return c
}

// Specs lists the ElementSpec of every registered plugin.
func (c *Compiler) Specs() []plugin.ElementSpec { return append([]plugin.ElementSpec(nil), c.specs...) }

func (c *Compiler) pluginFor(tag string) plugin.ElementPlugin {
	for i, s := range c.specs {
		if !s.Prefix && s.Tag == tag {
			return c.plugins[i]
		}
	}
	for i, s := range c.specs {
		if s.Prefix && s.Matches(tag) {
			return c.plugins[i]
		}
	}
	return nil
}

func (c *Compiler) isRaw(tag string) bool {
	p := c.pluginFor(tag)
	return p != nil && p.Spec().RawBody
}

// Output is the result of compiling one template.
type Output struct {
	Source string
	GoFile string
	Code   []byte
	Map    *SourceMap
	Assets []plugin.AssetRef
	// AssetPos is the position of the plugin element that emitted each of
	// Assets.
	AssetPos    []ast.Pos
	Diagnostics []plugin.Diagnostic
}

// unit is the state of one template compile.
type unit struct {
	c        *Compiler
	ctx      context.Context
	file     string
	src      []byte
	pkg      *pkgInfo
	typ      *typeInfo
	diags    []plugin.Diagnostic
	imports  map[string]bool
	assets   []plugin.AssetRef
	assetPos []ast.Pos
	fallback ast.Pos
}

func (u *unit) report(code string, sev plugin.Severity, at ast.Pos, msg string) {
	if at.File == "" {
		at.File = u.file
	}
	u.diags = append(u.diags, plugin.DiagnosticAt(code, sev, at, msg))
}

func baseName(path string) string { return filepath.Base(path) }

// HasErrors reports whether any diagnostic is an error.
func HasErrors(diags []plugin.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == plugin.SeverityError {
			return true
		}
	}
	return false
}

// CompileDir compiles every .crest file in dir without writing anything.
func (c *Compiler) CompileDir(ctx context.Context, dir string) ([]*Output, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".crest") && e.Name() != ".crest" {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, nil
	}
	pkg, err := loadPackage(dir)
	if err != nil {
		return nil, err
	}
	var outs []*Output
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		outs = append(outs, c.compile(ctx, f, src, pkg))
	}
	return outs, nil
}

func (c *Compiler) compile(ctx context.Context, path string, src []byte, pkg *pkgInfo) *Output {
	out := &Output{Source: path, GoFile: strings.TrimSuffix(path, ".crest") + "_crest.go"}
	u := &unit{c: c, ctx: ctx, file: path, src: src, pkg: pkg, imports: map[string]bool{}}
	name := typeNameFor(path)
	u.typ = pkg.types[name]
	if u.typ == nil || pkg.name == "" {
		d := plugin.DiagnosticAt("W0307", plugin.SeverityError, ast.Pos{File: path, Line: 1, Col: 1},
			fmt.Sprintf("%s needs a Go type %s in the same package", baseName(path), name))
		d.Fix = &plugin.Fix{Kind: "edit", File: strings.TrimSuffix(path, ".crest") + ".go", Line: 1, Insert: "type " + name + " struct{}\n"}
		out.Diagnostics = []plugin.Diagnostic{d}
		return out
	}
	tree := ast.Parse(path, src, ast.WithRawTags(c.isRaw))
	for _, e := range tree.Errors {
		u.report("W0300", plugin.SeverityError, e.Pos, e.Msg)
	}
	ir := u.lower(tree.Nodes, 0)
	out.Assets, out.AssetPos = u.assets, u.assetPos
	out.Diagnostics = u.diags
	if HasErrors(u.diags) {
		return out
	}
	g := &gen{u: u}
	code := g.file(ir)
	tokenAt := markTokenIndex(code)
	raw := hoistMarks(code)
	formatted, err := format.Source([]byte(raw))
	if err != nil {
		out.Diagnostics = append(out.Diagnostics, plugin.DiagnosticAt("W0399", plugin.SeverityError, ast.Pos{File: path, Line: 1, Col: 1},
			"internal: generated code does not parse: "+err.Error()))
		return out
	}
	out.Code, out.Map = stripMarks(formatted, g.marks, path, filepath.Base(out.GoFile))
	out.Map.addSegments(src, out.Code, g.marks, g.markExprs, tokenAt)
	return out
}

// CompileSource compiles one template from src, reading the Go files next
// to path from disk. Nothing is written.
func (c *Compiler) CompileSource(ctx context.Context, path string, src []byte) (*Output, error) {
	pkg, err := loadPackage(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	return c.compile(ctx, path, src, pkg), nil
}

// Generate compiles every template in dirs and writes the _crest.go files
// when there are no errors. It returns all diagnostics.
func (c *Compiler) Generate(ctx context.Context, dirs ...string) ([]plugin.Diagnostic, error) {
	var all []*Output
	var diags []plugin.Diagnostic
	for _, d := range dirs {
		outs, err := c.CompileDir(ctx, d)
		if err != nil {
			return diags, err
		}
		for _, o := range outs {
			diags = append(diags, o.Diagnostics...)
		}
		all = append(all, outs...)
	}
	if HasErrors(diags) {
		return diags, nil
	}
	for _, o := range all {
		if err := os.WriteFile(o.GoFile, o.Code, 0o644); err != nil {
			return diags, err
		}
	}
	return diags, nil
}
