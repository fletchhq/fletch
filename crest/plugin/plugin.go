// Package plugin is the public extension API of the Crest compiler. Built-in
// elements and third-party plugins use the same API; there are no private
// hooks.
package plugin

import (
	"context"
	goast "go/ast"

	"github.com/fletchhq/fletch/crest/ast"
)

// ElementPlugin compiles one element tag (or tag prefix).
type ElementPlugin interface {
	// Spec describes the element. The compiler checks attributes against it
	// before Build runs.
	Spec() ElementSpec
	// Build expands one use of the element. el is a copy whose attributes
	// passed the Spec check and include their defaults. An error is
	// reported as W0340, at the position of an *ast.Error or else at the
	// element. The same input must give the same Result.
	Build(ctx context.Context, bc *BuildContext, el *ast.Element) (Result, error)
}

// Mode says whether an element accepts dynamic attribute values.
type Mode uint8

const (
	// StaticOnly elements reject dynamic attributes with W0332.
	StaticOnly Mode = iota
	// StaticOrRuntime elements may answer dynamic attributes with a RuntimeCall.
	StaticOrRuntime
)

// MarshalText encodes m as static_only or static_or_runtime.
func (m Mode) MarshalText() ([]byte, error) {
	if m == StaticOrRuntime {
		return []byte("static_or_runtime"), nil
	}
	return []byte("static_only"), nil
}

// ElementSpec describes an element to the compiler, the LSP, and AX.
type ElementSpec struct {
	Tag         string     `json:"tag"`
	Prefix      bool       `json:"prefix,omitempty"`
	Description string     `json:"description,omitempty"`
	RawBody     bool       `json:"raw_body,omitempty"`
	Mode        Mode       `json:"mode"`
	Version     string     `json:"version"`
	Attrs       []AttrSpec `json:"attrs,omitempty"`
}

// Matches reports whether the spec handles tag.
func (s ElementSpec) Matches(tag string) bool {
	if s.Prefix {
		return len(tag) > len(s.Tag) && tag[:len(s.Tag)] == s.Tag
	}
	return tag == s.Tag
}

// AttrType is the type of a plugin attribute: one of the constants below,
// or a Go type name such as "images.Ref" that go build checks.
type AttrType string

// The built-in attribute types.
const (
	String AttrType = "string"
	Int    AttrType = "int"
	Bool   AttrType = "bool"
	Enum   AttrType = "enum"
	URL    AttrType = "url"
)

// AttrSpec describes one attribute.
type AttrSpec struct {
	Name     string   `json:"name"`
	Type     AttrType `json:"type"`
	Required bool     `json:"required,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Default  string   `json:"default,omitempty"`
	Doc      string   `json:"doc,omitempty"`
}

// BuildContext is what the compiler hands a plugin's Build.
type BuildContext struct {
	File   string
	Sink   AssetSink
	Cache  BuildCache
	Has    func(tag string) bool
	Report func(Diagnostic)
}

// Result is a plugin's output. Exactly one of HTML, Crest, or Call is set.
type Result struct {
	// HTML is static markup with no asset references.
	HTML string
	// Crest nodes are compiled as if written in the template; they may
	// contain other plugin elements.
	Crest []ast.Node
	// Call delegates to a runtime helper for dynamic values.
	Call   *RuntimeCall
	Assets []AssetRef
}

// RuntimeCall is a Go expression, evaluated at render time, that must
// yield a crest.Component. The generated file imports Imports.
type RuntimeCall struct {
	Imports []string
	Expr    goast.Expr
}

// AssetSink stores build artifacts. Emit is content-addressed, idempotent,
// and safe for concurrent use.
type AssetSink interface {
	Emit(ctx context.Context, kind, ext string, data []byte) (AssetRef, error)
}

// AssetRef names an emitted artifact. Identical bytes give an identical ref.
type AssetRef struct {
	Logical   string `json:"logical"`
	Hash      string `json:"hash"`
	Integrity string `json:"integrity"`
}

// BuildCache runs fn once per key and keeps its output across builds.
type BuildCache interface {
	Do(ctx context.Context, key Key, fn func(context.Context) ([]byte, error)) ([]byte, error)
}

// Key is a BuildCache key: a hex SHA-256.
type Key string
