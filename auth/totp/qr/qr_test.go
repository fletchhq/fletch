package qr

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRSRemainderKnownVector(t *testing.T) {
	// "HELLO WORLD" at 1-M, alphanumeric mode (thonky.com QR tutorial).
	data := []byte{32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17}
	want := []byte{196, 35, 39, 119, 235, 215, 231, 226, 93, 23}
	if got := rsRemainder(data, rsDivisor(10)); !bytes.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFormatBitsKnownValues(t *testing.T) {
	for _, c := range []struct {
		level Level
		mask  int
		want  string
	}{
		{L, 0, "111011111000100"},
		{M, 0, "101010000010010"},
		{Q, 0, "011010101011111"},
		{H, 0, "001011010001001"},
		{L, 7, "110100101110110"},
		{H, 7, "000100000111011"},
	} {
		if got := fmt.Sprintf("%015b", formatBits(c.level, c.mask)); got != c.want {
			t.Errorf("level %d mask %d: %s, want %s", c.level, c.mask, got, c.want)
		}
	}
	if got := fmt.Sprintf("%018b", versionBits(7)); got != "000111110010010100" {
		t.Errorf("version 7 bits %s", got)
	}
}

func TestAlignmentPositions(t *testing.T) {
	for v, want := range map[int][]int{
		1:  nil,
		2:  {6, 18},
		7:  {6, 22, 38},
		14: {6, 26, 46, 66},
		32: {6, 34, 60, 86, 112, 138},
		36: {6, 24, 50, 76, 102, 128, 154},
		40: {6, 30, 58, 86, 114, 142, 170},
	} {
		if got := alignmentPositions(v); !slices.Equal(got, want) {
			t.Errorf("version %d: %v, want %v", v, got, want)
		}
	}
}

func TestByteCapacityMatchesStandard(t *testing.T) {
	for v, want := range map[int][4]int{
		1:  {17, 14, 11, 7},
		2:  {32, 26, 20, 14},
		5:  {106, 84, 60, 44},
		7:  {154, 122, 86, 64},
		10: {271, 213, 151, 119},
		20: {858, 666, 482, 382},
		40: {2953, 2331, 1663, 1273},
	} {
		for lv := L; lv <= H; lv++ {
			got := (dataCapacityBits(v, lv) - 4 - countBits(v)) / 8
			if got != want[lv] {
				t.Errorf("version %d level %d: %d bytes, want %d", v, lv, got, want[lv])
			}
		}
	}
	for v := 1; v <= 40; v++ {
		for lv := L; lv <= H; lv++ {
			raw := rawDataModules(v) / 8
			if blocks := numBlocks[lv][v]; raw/blocks <= eccPerBlock[lv][v] {
				t.Errorf("version %d level %d: blocks have no data", v, lv)
			}
		}
	}
}

func TestEncodeDecodesAcrossVersionsAndLevels(t *testing.T) {
	inputs := []string{
		"",
		"a",
		"otpauth://totp/Acme:ada%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=Acme&algorithm=SHA1&digits=6&period=30",
		"otpauth://totp/Very%20Long%20Issuer%20Name%20Incorporated:someone.with.a.long.address%2Btag%40subdomain.example.co.uk?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQGEZDGNBV&issuer=Very%20Long%20Issuer%20Name%20Incorporated&algorithm=SHA512&digits=8&period=30",
		strings.Repeat("x", 500),
		strings.Repeat("\xff\x00", 600),
	}
	for _, in := range inputs {
		for lv := L; lv <= H; lv++ {
			c, err := Encode(in, lv)
			if err != nil {
				t.Fatalf("len %d level %d: %v", len(in), lv, err)
			}
			got, err := decode(c.size, c.Black)
			if err != nil {
				t.Fatalf("len %d level %d version %d: %v", len(in), lv, c.version, err)
			}
			if got != in {
				t.Fatalf("len %d level %d: decoded %q", len(in), lv, got)
			}
			if c.Version() > 1 {
				smaller := (dataCapacityBits(c.version-1, lv) - 4 - countBits(c.version-1)) / 8
				if smaller >= len(in) {
					t.Errorf("len %d level %d: version %d is not the smallest", len(in), lv, c.version)
				}
			}
		}
	}
}

func TestEveryVersionDecodes(t *testing.T) {
	for v := 1; v <= 40; v++ {
		n := (dataCapacityBits(v, M) - 4 - countBits(v)) / 8
		in := strings.Repeat("Q", n)
		c, err := Encode(in, M)
		if err != nil || c.version != v {
			t.Fatalf("capacity %d: version %d, %v", n, c.version, err)
		}
		got, err := decode(c.size, c.Black)
		if err != nil || got != in {
			t.Fatalf("version %d: %v", v, err)
		}
	}
}

func TestTooLong(t *testing.T) {
	if _, err := Encode(strings.Repeat("a", 2332), M); !errors.Is(err, ErrTooLong) {
		t.Fatalf("got %v", err)
	}
	if _, err := Encode("a", Level(9)); err == nil {
		t.Fatal("invalid level accepted")
	}
}

type svgDoc struct {
	XMLName xml.Name `xml:"svg"`
	ViewBox string   `xml:"viewBox,attr"`
	Width   string   `xml:"width,attr"`
	Role    string   `xml:"role,attr"`
	Label   string   `xml:"aria-label,attr"`
	Title   string   `xml:"title"`
	Rect    *struct {
		Fill string `xml:"fill,attr"`
	} `xml:"rect"`
	Path struct {
		Fill string `xml:"fill,attr"`
		D    string `xml:"d,attr"`
	} `xml:"path"`
}

var pathCmd = regexp.MustCompile(`^M(\d+) (\d+)h(\d+)v1h-(\d+)z`)

func TestSVGIsValidAndDecodes(t *testing.T) {
	uri := "otpauth://totp/Acme:ada%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=Acme&algorithm=SHA1&digits=6&period=30"
	c, err := Encode(uri, M)
	if err != nil {
		t.Fatal(err)
	}
	svg := c.SVG(WithTitle(`Scan <me> & "go"`), WithColors("#111", "white"), WithModuleSize(4))
	var doc svgDoc
	if err := xml.Unmarshal([]byte(svg), &doc); err != nil {
		t.Fatalf("not well-formed XML: %v\n%s", err, svg)
	}
	dim := c.size + 8
	if doc.ViewBox != fmt.Sprintf("0 0 %d %d", dim, dim) || doc.Width != strconv.Itoa(dim*4) {
		t.Fatalf("viewBox %q width %q", doc.ViewBox, doc.Width)
	}
	if doc.Role != "img" || doc.Label != `Scan <me> & "go"` || doc.Title != doc.Label {
		t.Fatalf("accessible name %q %q %q", doc.Role, doc.Label, doc.Title)
	}
	if doc.Rect == nil || doc.Rect.Fill != "white" || doc.Path.Fill != "#111" {
		t.Fatal("colors not applied")
	}

	grid := make([][]bool, dim)
	for i := range grid {
		grid[i] = make([]bool, dim)
	}
	for d := doc.Path.D; d != ""; {
		m := pathCmd.FindStringSubmatch(d)
		if m == nil {
			t.Fatalf("unexpected path data at %q", d[:min(len(d), 30)])
		}
		x, _ := strconv.Atoi(m[1])
		y, _ := strconv.Atoi(m[2])
		w, _ := strconv.Atoi(m[3])
		if m[3] != m[4] || x+w > dim || y >= dim {
			t.Fatalf("bad run %q", m[0])
		}
		for i := range w {
			grid[y][x+i] = true
		}
		d = d[len(m[0]):]
	}
	for i := range dim {
		for _, b := range []bool{grid[0][i], grid[3][i], grid[i][0], grid[i][dim-1], grid[dim-1][i]} {
			if b {
				t.Fatal("quiet zone is not empty")
			}
		}
	}
	got, err := decode(c.size, func(x, y int) bool { return grid[y+4][x+4] })
	if err != nil || got != uri {
		t.Fatalf("decoded %q, %v", got, err)
	}

	plain := c.SVG(WithBorder(0), WithColors("#000", ""))
	if strings.Contains(plain, "<rect") || strings.Contains(plain, "width=") ||
		!strings.Contains(plain, fmt.Sprintf(`viewBox="0 0 %d %d"`, c.size, c.size)) {
		t.Fatalf("options ignored: %s", plain[:120])
	}
}

// decode reads a symbol back to its byte-mode text: format information,
// mask, codeword placement, de-interleaving, a Reed-Solomon syndrome check of
// every block, and the data segment.
func decode(size int, black func(x, y int) bool) (string, error) {
	if (size-17)%4 != 0 || size < 21 || size > 177 {
		return "", fmt.Errorf("bad size %d", size)
	}
	ver := (size - 17) / 4
	read := func(coords [][2]int) int {
		v := 0
		for i, p := range coords {
			if black(p[0], p[1]) {
				v |= 1 << i
			}
		}
		return v
	}
	var a, b [][2]int
	for i := range 6 {
		a = append(a, [2]int{8, i})
	}
	a = append(a, [2]int{8, 7}, [2]int{8, 8}, [2]int{7, 8})
	for i := 9; i < 15; i++ {
		a = append(a, [2]int{14 - i, 8})
	}
	for i := range 8 {
		b = append(b, [2]int{size - 1 - i, 8})
	}
	for i := 8; i < 15; i++ {
		b = append(b, [2]int{8, size - 15 + i})
	}
	fa, fb := read(a), read(b)
	if fa != fb {
		return "", errors.New("format copies differ")
	}
	if !black(8, size-8) {
		return "", errors.New("dark module missing")
	}
	data := (fa ^ 0x5412) >> 10
	level := Level(slices.Index([]int{1, 0, 3, 2}, data>>3))
	mask := data & 7
	if formatBits(level, mask) != fa {
		return "", errors.New("format BCH check failed")
	}
	if ver >= 7 {
		var vc [][2]int
		for i := range 18 {
			vc = append(vc, [2]int{size - 11 + i%3, i / 3})
		}
		if read(vc) != versionBits(ver) {
			return "", errors.New("version information mismatch")
		}
	}

	tmpl := &Code{version: ver, size: size, level: level, dark: grid(size), fn: grid(size)}
	tmpl.drawFunctionPatterns()
	for y := range size {
		for x := range size {
			if tmpl.fn[y][x] && tmpl.dark[y][x] != black(x, y) && !isFormatArea(x, y, size) {
				return "", fmt.Errorf("function module (%d,%d) wrong", x, y)
			}
		}
	}
	raw := rawDataModules(ver) / 8
	cw := make([]byte, raw)
	i := 0
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range size {
			for j := range 2 {
				x, y := right-j, vert
				if (right+1)&2 == 0 {
					y = size - 1 - vert
				}
				if tmpl.fn[y][x] || i >= raw*8 {
					continue
				}
				if black(x, y) != maskBit(mask, x, y) {
					cw[i>>3] |= 0x80 >> (i & 7)
				}
				i++
			}
		}
	}

	blocks := numBlocks[level][ver]
	eccLen := eccPerBlock[level][ver]
	short := blocks - raw%blocks
	shortLen := raw / blocks
	all := make([][]byte, blocks)
	k := 0
	for i := range shortLen + 1 {
		for j := range blocks {
			if i == shortLen-eccLen && j < short {
				all[j] = append(all[j], 0)
				continue
			}
			all[j] = append(all[j], cw[k])
			k++
		}
	}
	var msg []byte
	for j, blk := range all {
		if j < short {
			blk = append(blk[:shortLen-eccLen], blk[shortLen-eccLen+1:]...)
		}
		root := byte(1)
		for range eccLen {
			var s byte
			for _, c := range blk {
				s = gfMul(s, root) ^ c
			}
			if s != 0 {
				return "", fmt.Errorf("block %d: Reed-Solomon syndrome not zero", j)
			}
			root = gfMul(root, 2)
		}
		msg = append(msg, blk[:len(blk)-eccLen]...)
	}

	pos := 0
	bits := func(n int) int {
		v := 0
		for range n {
			v = v<<1 | int(msg[pos>>3]>>(7-pos&7)&1)
			pos++
		}
		return v
	}
	if mode := bits(4); mode != 0b0100 {
		return "", fmt.Errorf("mode %04b", mode)
	}
	n := bits(countBits(ver))
	if pos+n*8 > len(msg)*8 {
		return "", errors.New("count exceeds data")
	}
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(bits(8))
	}
	return string(out), nil
}

func isFormatArea(x, y, size int) bool {
	return (y == 8 && (x <= 8 || x >= size-8)) || (x == 8 && (y <= 8 || y >= size-8))
}
