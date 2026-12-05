// Package compiler turns .crest templates into Go: a plain Render method
// for server-side HTML and a RenderSlots method for Live, with statics
// tables, fingerprints, handler refs, a source map, and plugin dispatch.
package compiler

import (
	"context"
	"fmt"
	"go/format"
	"go/token"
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

// New returns a Compiler configured by opts.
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

	typeName string
}

// unit is the state of one template compile.
type unit struct {
	c     *Compiler
	ctx   context.Context
	file  string
	src   []byte
	pkg   *pkgInfo
	typ   *typeInfo
	diags []plugin.Diagnostic
	// imports maps an import path the generated code needs to its name,
	// "" when the path's own name serves.
	imports map[string]string
	// importIdent is the identifier of each component import recorded
	// without an alias.
	importIdent map[string]string
	assets      []plugin.AssetRef
	assetPos    []ast.Pos
	fallback    ast.Pos
	// recvDirective is set when {receiver} chose typ.recv.
	recvDirective bool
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
	bound := map[string]string{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		o := c.compile(ctx, f, src, pkg)
		if prev, ok := bound[o.typeName]; ok {
			o.Diagnostics = append(o.Diagnostics, plugin.DiagnosticAt("W0307", plugin.SeverityError, ast.Pos{File: f, Line: 1, Col: 1},
				fmt.Sprintf("%s and %s both render Go type %s; give one a {type} directive naming another type", baseName(prev), baseName(f), o.typeName)))
		} else if o.typeName != "" {
			bound[o.typeName] = f
		}
		outs = append(outs, o)
	}
	return outs, nil
}

func (c *Compiler) compile(ctx context.Context, path string, src []byte, pkg *pkgInfo) *Output {
	out := &Output{Source: path, GoFile: strings.TrimSuffix(path, ".crest") + "_crest.go"}
	u := &unit{c: c, ctx: ctx, file: path, src: src, pkg: pkg, imports: map[string]string{}}
	tree := ast.Parse(path, src, ast.WithRawTags(c.isRaw))
	ds, nodes := leadingDirectives(tree.Nodes)
	name, typePos := typeNameFor(path), ast.Pos{File: path, Line: 1, Col: 1}
	recv := ""
	seen := map[string]bool{}
	for _, d := range ds {
		if seen[d.kind] {
			u.report("W0307", plugin.SeverityError, d.pos, fmt.Sprintf("more than one {%s} directive", d.kind))
			continue
		}
		seen[d.kind] = true
		switch d.kind {
		case "type":
			name, typePos = d.value, d.pos
		case "receiver":
			if reservedReceivers[d.value] || d.value == "_" || strings.HasPrefix(d.value, "crest") {
				u.report("W0307", plugin.SeverityError, d.pos, fmt.Sprintf("{receiver %s}: %s is used by generated code; pick another name", d.value, d.value))
				continue
			}
			recv = d.value
		}
	}
	ti := pkg.types[name]
	if ti == nil || pkg.name == "" {
		out.Diagnostics = append(u.diags, missingType(path, name, typePos, seen["type"], pkg))
		return out
	}
	if recv != "" {
		t := *ti
		t.recv, t.recvFromMethod = recv, false
		ti = &t
		u.recvDirective = true
	}
	u.typ = ti
	out.typeName = ti.name
	for _, e := range tree.Errors {
		u.report("W0300", plugin.SeverityError, e.Pos, e.Msg)
	}
	ir := u.lower(nodes, 0)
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

// reservedReceivers are names the generated methods use for their own
// parameters and imports.
var reservedReceivers = map[string]bool{"ctx": true, "context": true, "io": true, "slot": true, "strconv": true}

// missingType is W0307 for a template whose Go type is not in the package.
// It lists the exported struct types the template could bind to instead.
func missingType(path, name string, at ast.Pos, directive bool, pkg *pkgInfo) plugin.Diagnostic {
	msg := fmt.Sprintf("%s needs a Go type %s in the same package", baseName(path), name)
	if directive {
		msg = fmt.Sprintf("{type %s} in %s names no Go type of the package", name, baseName(path))
	}
	switch structs := pkg.exportedStructs(); {
	case pkg.name == "":
		msg += "; there are no Go files next to it"
	case len(structs) == 0:
		msg += fmt.Sprintf("; package %s declares no exported struct types", pkg.name)
	default:
		msg += fmt.Sprintf("; exported struct types in package %s: %s. Declare %s, or bind another type with {type %s} at the top of %s",
			pkg.name, strings.Join(structs, ", "), name, structs[0], baseName(path))
	}
	d := plugin.DiagnosticAt("W0307", plugin.SeverityError, at, msg)
	d.Fix = &plugin.Fix{Kind: "edit", File: strings.TrimSuffix(path, ".crest") + ".go", Line: 1, Insert: "type " + name + " struct{}\n"}
	return d
}

// directive is a {type T} or {receiver r} line at the top of a template.
type directive struct {
	kind, value string
	pos         ast.Pos
}

func parseDirective(n *ast.ExprNode) (directive, bool) {
	f := strings.Fields(n.Src)
	if len(f) != 2 || (f[0] != "type" && f[0] != "receiver") || !token.IsIdentifier(f[1]) {
		return directive{}, false
	}
	return directive{kind: f[0], value: f[1], pos: n.Pos}, true
}

// leadingDirectives splits off the directives that open a template, with
// the blank text around them and the line break after the last one.
func leadingDirectives(nodes []ast.Node) ([]directive, []ast.Node) {
	var ds []directive
	rest := nodes
	for i, n := range nodes {
		if t, ok := n.(*ast.TextNode); ok && strings.TrimSpace(t.Value) == "" {
			continue
		}
		e, ok := n.(*ast.ExprNode)
		if !ok {
			break
		}
		d, ok := parseDirective(e)
		if !ok {
			break
		}
		ds = append(ds, d)
		rest = nodes[i+1:]
	}
	if len(ds) == 0 {
		return nil, nodes
	}
	if len(rest) > 0 {
		if t, ok := rest[0].(*ast.TextNode); ok {
			v := strings.TrimPrefix(strings.TrimPrefix(t.Value, "\r"), "\n")
			if strings.TrimSpace(t.Value) == "" {
				v = ""
			}
			rest = rest[1:]
			if v != "" {
				rest = append([]ast.Node{&ast.TextNode{Pos: t.Pos, Value: v}}, rest...)
			}
		}
	}
	return ds, rest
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
