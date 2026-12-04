// Package iconset renders <f:icon> SVGs. The <f:icon> element uses it at
// build time to inline icons whose attributes are all constant, and the
// code it generates calls Icon or Source when an attribute is a Go
// expression. An app that renders icons by a name only known at run time
// installs its icons once at startup:
//
//	//go:embed icons
//	var icons embed.FS
//
//	sub, _ := fs.Sub(icons, "icons")
//	iconset.Use(iconset.New(sub))
//
// A name "set:icon" reads set/icon.svg from the set; a name without a set
// reads icon.svg.
package iconset

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// DefaultSize is the width and height of an icon whose Options.Size is 0.
const DefaultSize = 20

// Options are the attributes of <f:icon> other than name.
type Options struct {
	// Size is the width and height in pixels; 0 means DefaultSize.
	Size int
	// Class replaces the class of the source SVG.
	Class string
	// Stroke sets stroke-width on the <svg>, replacing the source's own; 0
	// keeps the source's.
	Stroke float64
}

// Component is the shape of crest.Component, declared here so this package
// needs nothing from Crest.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

var (
	// ErrUnknownIcon is returned for a name the set has no file for.
	ErrUnknownIcon = errors.New("iconset: unknown icon")
	// ErrNoSet is returned when Icon renders before Use installed a set.
	ErrNoSet = errors.New("iconset: no icon set; install one at startup with iconset.Use(iconset.New(fsys))")
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(:[a-z0-9][a-z0-9-]*)?$`)

// Set is a directory of SVG icons. Files are read once and kept.
type Set struct {
	fsys  fs.FS
	files sync.Map
}

// New returns the set of icons in fsys.
func New(fsys fs.FS) *Set { return &Set{fsys: fsys} }

// Render returns the markup of the icon called name.
func (s *Set) Render(name string, o Options) (string, error) {
	src, err := s.SVG(name)
	if err != nil {
		return "", err
	}
	return render(src, o)
}

// SVG returns the source of the icon called name.
func (s *Set) SVG(name string) ([]byte, error) {
	if !validName.MatchString(name) {
		return nil, fmt.Errorf("iconset: icon name %q must look like \"set:icon\" (lowercase letters, digits, dashes)", name)
	}
	if b, ok := s.files.Load(name); ok {
		return b.([]byte), nil
	}
	b, err := fs.ReadFile(s.fsys, strings.Replace(name, ":", "/", 1)+".svg")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w %q", ErrUnknownIcon, name)
	}
	if err != nil {
		return nil, fmt.Errorf("iconset: icon %q: %w", name, err)
	}
	s.files.Store(name, b)
	return b, nil
}

var current atomic.Pointer[Set]

// Use makes s the set that Icon renders from.
func Use(s *Set) { current.Store(s) }

// Icon returns the component for an <f:icon> whose name is a Go
// expression. The name is looked up in the Use set when it renders.
func Icon(name string, o Options) Component { return named{name: name, o: o} }

type named struct {
	name string
	o    Options
}

func (n named) Render(_ context.Context, w io.Writer) error {
	s := current.Load()
	if s == nil {
		return ErrNoSet
	}
	out, err := s.Render(n.name, n.o)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, out)
	return err
}

// Source returns the component for an <f:icon> whose name is constant and
// whose other attributes are Go expressions: src is the icon's SVG, read
// when the template compiled.
func Source(src string, o Options) Component { return source{src: src, o: o} }

type source struct {
	src string
	o   Options
}

func (s source) Render(_ context.Context, w io.Writer) error {
	out, err := render([]byte(s.src), s.o)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, out)
	return err
}

// render returns the SVG from its root element on, with width, height,
// and class replaced, stroke-width replaced when Options.Stroke is set,
// and focusable="false". aria-hidden="true" is added unless the source
// labels the icon with aria-label, aria-labelledby, or a <title>.
func render(src []byte, o Options) (string, error) {
	size := o.Size
	if size == 0 {
		size = DefaultSize
	}
	if size < 0 {
		return "", fmt.Errorf("iconset: size %d is negative", size)
	}
	stroke := ""
	if o.Stroke != 0 {
		if o.Stroke < 0 || math.IsNaN(o.Stroke) || math.IsInf(o.Stroke, 0) {
			return "", fmt.Errorf("iconset: stroke %v must be a positive number", o.Stroke)
		}
		stroke = strconv.FormatFloat(o.Stroke, 'f', -1, 64)
	}
	d := xml.NewDecoder(bytes.NewReader(src))
	for {
		start := d.InputOffset()
		tok, err := d.RawToken()
		if err != nil {
			return "", fmt.Errorf("iconset: no <svg> root element: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Space != "" || se.Name.Local != "svg" {
			return "", fmt.Errorf("iconset: root element is <%s>, want <svg>", rawName(se.Name))
		}
		end := d.InputOffset()
		body := strings.TrimSpace(string(src[end:]))
		labelled := strings.Contains(body, "<title")
		var b strings.Builder
		b.WriteString("<svg")
		for _, a := range se.Attr {
			if a.Name.Space == "" {
				switch a.Name.Local {
				case "aria-label", "aria-labelledby":
					labelled = true
				case "width", "height", "class", "aria-hidden", "focusable":
					continue
				case "stroke-width":
					if stroke != "" {
						continue
					}
				}
			}
			fmt.Fprintf(&b, ` %s="%s"`, rawName(a.Name), html.EscapeString(a.Value))
		}
		fmt.Fprintf(&b, ` width="%d" height="%d"`, size, size)
		if stroke != "" {
			fmt.Fprintf(&b, ` stroke-width="%s"`, stroke)
		}
		if o.Class != "" {
			fmt.Fprintf(&b, ` class="%s"`, html.EscapeString(o.Class))
		}
		if !labelled {
			b.WriteString(` aria-hidden="true"`)
		}
		b.WriteString(` focusable="false"`)
		if strings.HasSuffix(string(src[start:end]), "/>") {
			b.WriteString("/>")
			return b.String(), nil
		}
		b.WriteString(">")
		b.WriteString(body)
		return b.String(), nil
	}
}

func rawName(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return n.Space + ":" + n.Local
}
