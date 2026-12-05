package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
)

// KeyOf hashes the plugin tag and Version, the element's static attributes
// in name order, its raw body, and extra option bytes.
func KeyOf(spec ElementSpec, el *ast.Element, extra ...[]byte) Key {
	h := sha256.New()
	field := func(s string) {
		_, _ = io.WriteString(h, strconv.Itoa(len(s)))
		_, _ = io.WriteString(h, ":")
		_, _ = io.WriteString(h, s)
	}
	field(spec.Tag)
	field(spec.Version)
	field(el.Tag)
	var attrs []*ast.Attribute
	for _, a := range el.Attrs {
		if a.Kind != ast.AttrExpr {
			attrs = append(attrs, a)
		}
	}
	sort.SliceStable(attrs, func(i, j int) bool { return attrs[i].Name < attrs[j].Name })
	for _, a := range attrs {
		field(a.Name)
		field(el.StaticAttr(a.Name))
	}
	field(el.RawBody)
	for _, b := range extra {
		field(string(b))
	}
	return Key(hex.EncodeToString(h.Sum(nil)))
}

// Dedent drops leading and trailing blank lines and removes the
// indentation shared by every non-blank line.
func Dedent(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	prefix := ""
	first := true
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ind := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if first {
			prefix, first = ind, false
			continue
		}
		for !strings.HasPrefix(ind, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(l, prefix)
	}
	return strings.Join(lines, "\n")
}

// ImageSize returns the pixel size of a PNG, JPEG, or GIF, or the declared
// size of an SVG (width and height, else the viewBox).
func ImageSize(format string, data []byte) (w, h int, err error) {
	if strings.EqualFold(strings.TrimPrefix(format, "."), "svg") {
		return svgSize(data)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, err
	}
	return cfg.Width, cfg.Height, nil
}

func svgSize(data []byte) (int, int, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := d.Token()
		if err != nil {
			return 0, 0, fmt.Errorf("plugin: no <svg> element: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "svg" {
			continue
		}
		var width, height, viewBox string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "width":
				width = a.Value
			case "height":
				height = a.Value
			case "viewBox":
				viewBox = a.Value
			}
		}
		w, werr := strconv.ParseFloat(strings.TrimSuffix(width, "px"), 64)
		h, herr := strconv.ParseFloat(strings.TrimSuffix(height, "px"), 64)
		if werr == nil && herr == nil {
			return int(w), int(h), nil
		}
		f := strings.Fields(strings.ReplaceAll(viewBox, ",", " "))
		if len(f) == 4 {
			vw, e1 := strconv.ParseFloat(f[2], 64)
			vh, e2 := strconv.ParseFloat(f[3], 64)
			if e1 == nil && e2 == nil {
				return int(vw), int(vh), nil
			}
		}
		return 0, 0, fmt.Errorf("plugin: <svg> has no usable width/height or viewBox")
	}
}
