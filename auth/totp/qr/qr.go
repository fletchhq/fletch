// Package qr encodes text as a QR Code (ISO/IEC 18004, byte mode, versions
// 1 to 40) and renders it as SVG. It depends only on the standard library.
//
//	c, _ := qr.Encode(uri, qr.M)
//	svg := c.SVG(qr.WithTitle("Scan with your authenticator app"))
package qr

import (
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
)

// Level is the error correction level.
type Level int

// Error correction levels, recovering about 7%, 15%, 25%, and 30% of the
// symbol.
const (
	L Level = iota
	M
	Q
	H
)

// ErrTooLong means the text does not fit in a version 40 symbol at the
// requested level.
var ErrTooLong = errors.New("qr: text too long")

// Code is an encoded QR Code symbol.
type Code struct {
	version int
	size    int
	level   Level
	mask    int
	dark    [][]bool
	fn      [][]bool
}

// Version is the symbol version, 1 to 40.
func (c *Code) Version() int { return c.version }

// Size is the width and height in modules, without the quiet zone.
func (c *Code) Size() int { return c.size }

// Level is the error correction level.
func (c *Code) Level() Level { return c.level }

// Black reports whether the module at column x, row y is dark. Coordinates
// outside the symbol are light.
func (c *Code) Black(x, y int) bool {
	return x >= 0 && y >= 0 && x < c.size && y < c.size && c.dark[y][x]
}

// Encode encodes text in byte mode in the smallest version that fits at
// level.
func Encode(text string, level Level) (*Code, error) {
	if level < L || level > H {
		return nil, fmt.Errorf("qr: invalid level %d", level)
	}
	data := []byte(text)
	ver := 0
	for v := 1; v <= 40; v++ {
		if dataCapacityBits(v, level) >= 4+countBits(v)+8*len(data) {
			ver = v
			break
		}
	}
	if ver == 0 {
		return nil, ErrTooLong
	}
	c := &Code{version: ver, size: ver*4 + 17, level: level}
	c.dark = grid(c.size)
	c.fn = grid(c.size)
	c.drawFunctionPatterns()
	c.drawCodewords(addECCAndInterleave(dataCodewords(data, ver, level), ver, level))

	best, bestPenalty := 0, -1
	for m := range 8 {
		c.applyMask(m)
		c.drawFormatBits(m)
		if p := c.penalty(); bestPenalty < 0 || p < bestPenalty {
			best, bestPenalty = m, p
		}
		c.applyMask(m)
	}
	c.mask = best
	c.applyMask(best)
	c.drawFormatBits(best)
	return c, nil
}

func grid(n int) [][]bool {
	g := make([][]bool, n)
	for i := range g {
		g[i] = make([]bool, n)
	}
	return g
}

func countBits(ver int) int {
	if ver <= 9 {
		return 8
	}
	return 16
}

func dataCapacityBits(ver int, level Level) int {
	return (rawDataModules(ver)/8 - eccPerBlock[level][ver]*numBlocks[level][ver]) * 8
}

func dataCodewords(data []byte, ver int, level Level) []byte {
	capBits := dataCapacityBits(ver, level)
	var bits []bool
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, (v>>i)&1 == 1)
		}
	}
	put(0b0100, 4)
	put(len(data), countBits(ver))
	for _, b := range data {
		put(int(b), 8)
	}
	put(0, min(4, capBits-len(bits)))
	put(0, (8-len(bits)%8)%8)
	out := make([]byte, len(bits)/8, capBits/8)
	for i, b := range bits {
		if b {
			out[i>>3] |= 0x80 >> (i & 7)
		}
	}
	for pad := byte(0xEC); len(out) < capBits/8; pad ^= 0xEC ^ 0x11 {
		out = append(out, pad)
	}
	return out
}

func (c *Code) setFunction(x, y int, dark bool) {
	c.dark[y][x] = dark
	c.fn[y][x] = true
}

func (c *Code) drawFunctionPatterns() {
	for i := range c.size {
		c.setFunction(6, i, i%2 == 0)
		c.setFunction(i, 6, i%2 == 0)
	}
	c.drawFinder(3, 3)
	c.drawFinder(c.size-4, 3)
	c.drawFinder(3, c.size-4)
	pos := alignmentPositions(c.version)
	n := len(pos)
	for i := range n {
		for j := range n {
			if (i == 0 && j == 0) || (i == 0 && j == n-1) || (i == n-1 && j == 0) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					c.setFunction(pos[i]+dx, pos[j]+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	c.drawFormatBits(0)
	c.drawVersion()
}

func (c *Code) drawFinder(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			x, y := cx+dx, cy+dy
			if x < 0 || y < 0 || x >= c.size || y >= c.size {
				continue
			}
			d := max(abs(dx), abs(dy))
			c.setFunction(x, y, d != 2 && d != 4)
		}
	}
}

// formatBits returns the 15-bit BCH-protected format information.
func formatBits(level Level, mask int) int {
	data := []int{1, 0, 3, 2}[level]<<3 | mask
	rem := data
	for range 10 {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	return (data<<10 | rem) ^ 0x5412
}

func (c *Code) drawFormatBits(mask int) {
	bits := formatBits(c.level, mask)
	bit := func(i int) bool { return (bits>>i)&1 == 1 }
	for i := range 6 {
		c.setFunction(8, i, bit(i))
	}
	c.setFunction(8, 7, bit(6))
	c.setFunction(8, 8, bit(7))
	c.setFunction(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		c.setFunction(14-i, 8, bit(i))
	}
	for i := range 8 {
		c.setFunction(c.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		c.setFunction(8, c.size-15+i, bit(i))
	}
	c.setFunction(8, c.size-8, true)
}

// versionBits returns the 18-bit BCH-protected version information.
func versionBits(ver int) int {
	rem := ver
	for range 12 {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	return ver<<12 | rem
}

func (c *Code) drawVersion() {
	if c.version < 7 {
		return
	}
	bits := versionBits(c.version)
	for i := range 18 {
		d := (bits>>i)&1 == 1
		a, b := c.size-11+i%3, i/3
		c.setFunction(a, b, d)
		c.setFunction(b, a, d)
	}
}

func (c *Code) drawCodewords(data []byte) {
	i := 0
	for right := c.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range c.size {
			for j := range 2 {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = c.size - 1 - vert
				}
				if !c.fn[y][x] && i < len(data)*8 {
					c.dark[y][x] = (data[i>>3]>>(7-i&7))&1 == 1
					i++
				}
			}
		}
	}
}

func maskBit(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	default:
		return ((x+y)%2+x*y%3)%2 == 0
	}
}

func (c *Code) applyMask(mask int) {
	for y := range c.size {
		for x := range c.size {
			if !c.fn[y][x] && maskBit(mask, x, y) {
				c.dark[y][x] = !c.dark[y][x]
			}
		}
	}
}

// penalty scores the symbol by the four rules of ISO/IEC 18004 7.8.3; the
// mask with the lowest score is used.
func (c *Code) penalty() int {
	n := c.size
	p := 0
	at := func(x, y int, col bool) bool {
		if col {
			return c.dark[x][y]
		}
		return c.dark[y][x]
	}
	finderA := []bool{true, false, true, true, true, false, true, false, false, false, false}
	finderB := []bool{false, false, false, false, true, false, true, true, true, false, true}
	for _, col := range []bool{false, true} {
		for y := range n {
			run := 1
			for x := 1; x < n; x++ {
				if at(x, y, col) == at(x-1, y, col) {
					run++
					continue
				}
				if run >= 5 {
					p += run - 2
				}
				run = 1
			}
			if run >= 5 {
				p += run - 2
			}
			for x := 0; x+11 <= n; x++ {
				a, b := true, true
				for k := range 11 {
					v := at(x+k, y, col)
					a = a && v == finderA[k]
					b = b && v == finderB[k]
				}
				if a {
					p += 40
				}
				if b {
					p += 40
				}
			}
		}
	}
	dark := 0
	for y := range n {
		for x := range n {
			if c.dark[y][x] {
				dark++
			}
			if x+1 < n && y+1 < n {
				v := c.dark[y][x]
				if c.dark[y][x+1] == v && c.dark[y+1][x] == v && c.dark[y+1][x+1] == v {
					p += 3
				}
			}
		}
	}
	total := n * n
	k := (abs(dark*20-total*10)+total-1)/total - 1
	return p + k*10
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// SVGOption configures SVG output.
type SVGOption func(*svgConfig)

type svgConfig struct {
	border     int
	fg, bg     string
	title      string
	moduleSize int
}

// WithBorder sets the quiet zone in modules. The default is 4, the minimum
// the standard asks for.
func WithBorder(modules int) SVGOption {
	return func(s *svgConfig) { s.border = max(0, modules) }
}

// WithColors sets the dark and light colors as CSS color values. The
// defaults are #000 and #fff; an empty background leaves it transparent.
func WithColors(foreground, background string) SVGOption {
	return func(s *svgConfig) { s.fg, s.bg = foreground, background }
}

// WithModuleSize sets the width and height attributes to this many pixels
// per module. By default the SVG has only a viewBox and scales to its
// container.
func WithModuleSize(px int) SVGOption {
	return func(s *svgConfig) { s.moduleSize = max(0, px) }
}

// WithTitle sets the accessible name, emitted as <title> and aria-label. The
// default is "QR code".
func WithTitle(title string) SVGOption {
	return func(s *svgConfig) { s.title = title }
}

// SVG renders the code as a standalone <svg> element. Dark modules are one
// path of unit squares on a module grid, with crisp edges at any scale.
func (c *Code) SVG(opts ...SVGOption) string {
	cfg := svgConfig{border: 4, fg: "#000", bg: "#fff", title: "QR code"}
	for _, o := range opts {
		o(&cfg)
	}
	dim := strconv.Itoa(c.size + 2*cfg.border)
	title := html.EscapeString(cfg.title)
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ` + dim + " " + dim + `"`)
	if cfg.moduleSize > 0 {
		px := strconv.Itoa((c.size + 2*cfg.border) * cfg.moduleSize)
		b.WriteString(` width="` + px + `" height="` + px + `"`)
	}
	b.WriteString(` shape-rendering="crispEdges" role="img" aria-label="` + title + `">`)
	b.WriteString(`<title>` + title + `</title>`)
	if cfg.bg != "" {
		b.WriteString(`<rect width="100%" height="100%" fill="` + html.EscapeString(cfg.bg) + `"/>`)
	}
	b.WriteString(`<path fill="` + html.EscapeString(cfg.fg) + `" d="`)
	for y := range c.size {
		for x := 0; x < c.size; {
			if !c.dark[y][x] {
				x++
				continue
			}
			start := x
			for x < c.size && c.dark[y][x] {
				x++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", start+cfg.border, y+cfg.border, x-start, x-start)
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}
