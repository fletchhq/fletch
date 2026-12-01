// Package icon is the built-in <f:icon> Crest element. It inlines an SVG
// at build time and uses only the public crest/ast and crest/plugin API.
//
//	<f:icon name="lucide:check" size="16" class="text-green-600" />
//
// name "set:icon" reads <dir>/set/icon.svg; a name without a set reads
// <dir>/icon.svg.
package icon

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// DefaultDir is where icons are read from, relative to the directory the
// compiler runs in (the app root).
var DefaultDir = filepath.Join("assets", "icons")

type element struct {
	dir string
}

// Option configures Element.
type Option func(*element)

// WithDir reads icons from dir instead of DefaultDir.
func WithDir(dir string) Option { return func(e *element) { e.dir = dir } }

// Element returns the <f:icon> plugin.
func Element(opts ...Option) plugin.ElementPlugin {
	e := &element{dir: DefaultDir}
	for _, o := range opts {
		o(e)
	}
	return e
}

func (e *element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "f:icon",
		Description: "Inlines an SVG icon at build time.",
		Mode:        plugin.StaticOnly,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "name", Type: plugin.String, Required: true, Doc: `"set:icon" reads assets/icons/set/icon.svg`},
			{Name: "class", Type: plugin.String},
			{Name: "size", Type: plugin.Int, Default: "20", Doc: "width and height in pixels"},
		},
	}
}

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(:[a-z0-9][a-z0-9-]*)?$`)

func (e *element) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	name := el.StaticAttr("name")
	if !validName.MatchString(name) {
		return plugin.Result{}, el.Errorf(`icon name %q must look like "set:icon" (lowercase letters, digits, dashes)`, name)
	}
	file := filepath.Join(e.dir, filepath.FromSlash(strings.Replace(name, ":", "/", 1))+".svg")
	src, err := os.ReadFile(file)
	if err != nil {
		return plugin.Result{}, el.Errorf("icon %q: %v", name, err)
	}
	out, err := inline(src, el.StaticAttr("size"), el.StaticAttr("class"))
	if err != nil {
		return plugin.Result{}, el.Errorf("icon %q: %v", name, err)
	}
	return plugin.Result{HTML: out}, nil
}

var replaced = map[string]bool{"width": true, "height": true, "class": true, "aria-hidden": true}

// inline returns the SVG from its root element on, with width, height, and
// class replaced and aria-hidden set.
func inline(src []byte, size, class string) (string, error) {
	d := xml.NewDecoder(bytes.NewReader(src))
	for {
		start := d.InputOffset()
		tok, err := d.RawToken()
		if err != nil {
			return "", fmt.Errorf("no <svg> root element: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Space != "" || se.Name.Local != "svg" {
			return "", fmt.Errorf("root element is <%s>, want <svg>", rawName(se.Name))
		}
		end := d.InputOffset()
		var b strings.Builder
		b.WriteString("<svg")
		for _, a := range se.Attr {
			if a.Name.Space == "" && replaced[a.Name.Local] {
				continue
			}
			fmt.Fprintf(&b, ` %s="%s"`, rawName(a.Name), html.EscapeString(a.Value))
		}
		fmt.Fprintf(&b, ` width="%s" height="%s"`, size, size)
		if class != "" {
			fmt.Fprintf(&b, ` class="%s"`, html.EscapeString(class))
		}
		b.WriteString(` aria-hidden="true"`)
		tag := string(src[start:end])
		if strings.HasSuffix(tag, "/>") {
			b.WriteString("/>")
			return b.String(), nil
		}
		b.WriteString(">")
		b.WriteString(strings.TrimSpace(string(src[end:])))
		return b.String(), nil
	}
}

func rawName(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return n.Space + ":" + n.Local
}
