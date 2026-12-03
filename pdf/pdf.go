// Package pdf writes simple PDF 1.4 documents in pure Go: flowing text with
// word wrap, headings, rules, tables that break across pages, page numbers,
// and document metadata. It is meant for invoices, receipts and certificates
// of analysis, not for typesetting. Text uses the built-in Helvetica and
// Helvetica-Bold fonts with WinAnsi encoding, so Western European characters
// work and others print as "?". It depends only on the standard library.
package pdf

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Page sizes in points (1/72 inch).
var (
	A4     = Size{595.28, 841.89}
	Letter = Size{612, 792}
)

// Size is a page size in points.
type Size struct{ W, H float64 }

// Align is horizontal text alignment.
type Align int

// Alignments.
const (
	Left Align = iota
	Center
	Right
)

// Color is an RGB color with channels from 0 to 1. The zero value is black.
type Color struct{ R, G, B float64 }

// Gray returns a gray level from 0 (black) to 1 (white).
func Gray(v float64) Color { return Color{v, v, v} }

// RGB returns a color from 0-255 channels.
func RGB(r, g, b uint8) Color { return Color{float64(r) / 255, float64(g) / 255, float64(b) / 255} }

// Metadata is the document information dictionary.
type Metadata struct {
	Title    string
	Author   string
	Subject  string
	Keywords string
	Creator  string
	// Created defaults to the time of Bytes.
	Created time.Time
}

// Option configures New.
type Option func(*Document)

// PageSize sets the page size. Default A4.
func PageSize(s Size) Option { return func(d *Document) { d.size = s } }

// Margin sets all four margins in points. Default 56 (about 2 cm).
func Margin(pts float64) Option { return func(d *Document) { d.margin = pts } }

// WithMetadata sets the document metadata.
func WithMetadata(m Metadata) Option { return func(d *Document) { d.meta = m } }

// PageNumbers prints "Page i of n" at the bottom of every page.
func PageNumbers() Option { return func(d *Document) { d.numbers = true } }

// Compress deflates page content streams.
func Compress() Option { return func(d *Document) { d.compress = true } }

// ErrRowTooTall is returned for a table row that cannot fit on one page.
var ErrRowTooTall = errors.New("pdf: table row is taller than a page")

type page struct{ buf bytes.Buffer }

// Document is a PDF under construction. Content flows from the top of the
// first page and continues on new pages as needed. A Document is not safe for
// concurrent use.
type Document struct {
	size     Size
	margin   float64
	meta     Metadata
	numbers  bool
	compress bool

	pages []*page
	y     float64
}

// New returns an empty Document with one page.
func New(opts ...Option) *Document {
	d := &Document{size: A4, margin: 56}
	for _, o := range opts {
		o(d)
	}
	if d.size.W <= 0 || d.size.H <= 0 {
		d.size = A4
	}
	if d.margin < 0 || d.margin*2 >= min(d.size.W, d.size.H) {
		d.margin = 56
	}
	d.addPage()
	return d
}

func (d *Document) addPage() {
	d.pages = append(d.pages, &page{})
	d.y = 0
}

func (d *Document) cur() *page { return d.pages[len(d.pages)-1] }

func (d *Document) contentW() float64 { return d.size.W - 2*d.margin }

func (d *Document) bottomReserve() float64 {
	if d.numbers {
		return 24
	}
	return 0
}

func (d *Document) usableH() float64 { return d.size.H - 2*d.margin - d.bottomReserve() }

// ensure starts a new page unless h more points fit on this one.
func (d *Document) ensure(h float64) {
	if d.y > 0 && d.y+h > d.usableH() {
		d.addPage()
	}
}

// PageBreak starts a new page.
func (d *Document) PageBreak() {
	if d.y > 0 || len(d.cur().buf.Bytes()) > 0 {
		d.addPage()
	}
}

// Space moves down by pts points.
func (d *Document) Space(pts float64) {
	if pts > 0 {
		d.y += pts
	}
}

// Pages returns the number of pages so far.
func (d *Document) Pages() int { return len(d.pages) }

func (d *Document) fontName(bold bool) string {
	if bold {
		return "F2"
	}
	return "F1"
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) }

func pdfString(s string) string {
	var b strings.Builder
	b.WriteByte('(')
	for _, r := range s {
		c := winAnsi(r)
		switch {
		case c == '(' || c == ')' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 32 || c > 126:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(')')
	return b.String()
}

// drawText writes one line with its baseline at distance base from the top
// margin, left edge at x from the left margin.
func (d *Document) drawText(p *page, s string, x, base, size float64, bold bool, c Color) {
	if s == "" {
		return
	}
	fmt.Fprintf(&p.buf, "BT /%s %s Tf %s %s %s rg %s %s Td %s Tj ET\n",
		d.fontName(bold), num(size), num(c.R), num(c.G), num(c.B),
		num(d.margin+x), num(d.size.H-d.margin-base), pdfString(s))
}

func (d *Document) fillRect(p *page, x, top, w, h float64, c Color) {
	fmt.Fprintf(&p.buf, "%s %s %s rg %s %s %s %s re f\n", num(c.R), num(c.G), num(c.B),
		num(d.margin+x), num(d.size.H-d.margin-top-h), num(w), num(h))
}

func (d *Document) hline(p *page, x1, x2, top, width float64, c Color) {
	fmt.Fprintf(&p.buf, "%s w %s %s %s RG %s %s m %s %s l S\n", num(width), num(c.R), num(c.G), num(c.B),
		num(d.margin+x1), num(d.size.H-d.margin-top), num(d.margin+x2), num(d.size.H-d.margin-top))
}

// wrap breaks s into lines no wider than width points. Newlines in s are
// kept; a word wider than the width is split by characters.
func wrap(s string, width, size float64, bold bool) []string {
	var lines []string
	for _, para := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(para) == "" {
			lines = append(lines, "")
			continue
		}
		cur := ""
		flush := func() {
			if cur != "" {
				lines = append(lines, cur)
				cur = ""
			}
		}
		for _, word := range strings.Fields(para) {
			for textWidth(word, size, bold) > width {
				rs := []rune(word)
				n := 1
				for n < len(rs) && textWidth(string(rs[:n+1]), size, bold) <= width {
					n++
				}
				if cur != "" {
					flush()
				}
				lines = append(lines, string(rs[:n]))
				word = string(rs[n:])
			}
			if word == "" {
				continue
			}
			if cur == "" {
				cur = word
			} else if textWidth(cur+" "+word, size, bold) <= width {
				cur += " " + word
			} else {
				flush()
				cur = word
			}
		}
		flush()
	}
	return lines
}

// Style describes a run of text.
type Style struct {
	// Size in points. Default 11.
	Size  float64
	Bold  bool
	Align Align
	Color Color
	// SpaceAfter is extra space below. Default 6.
	SpaceAfter float64
}

func (s Style) norm() Style {
	if s.Size <= 0 {
		s.Size = 11
	}
	if s.SpaceAfter == 0 {
		s.SpaceAfter = 6
	}
	return s
}

func lineH(size float64) float64 { return size * 1.3 }

func (d *Document) alignedX(s string, x, w, size float64, bold bool, a Align) float64 {
	switch a {
	case Right:
		return x + w - textWidth(s, size, bold)
	case Center:
		return x + (w-textWidth(s, size, bold))/2
	}
	return x
}

// Text adds a wrapped paragraph. It starts a new page when a line does not
// fit.
func (d *Document) Text(s string, style ...Style) {
	st := Style{}
	if len(style) > 0 {
		st = style[0]
	}
	st = st.norm()
	for _, line := range wrap(s, d.contentW(), st.Size, st.Bold) {
		d.ensure(lineH(st.Size))
		d.drawText(d.cur(), line, d.alignedX(line, 0, d.contentW(), st.Size, st.Bold, st.Align), d.y+st.Size, st.Size, st.Bold, st.Color)
		d.y += lineH(st.Size)
	}
	d.y += st.SpaceAfter
}

// Heading adds a bold heading. Level 1 is 20 pt, 2 is 15 pt, 3 and above 12 pt.
// A heading is kept with the line that follows it when it fits.
func (d *Document) Heading(level int, s string) {
	size := 12.0
	switch {
	case level <= 1:
		size = 20
	case level == 2:
		size = 15
	}
	d.ensure(lineH(size)*float64(len(wrap(s, d.contentW(), size, true))) + lineH(11)*2)
	if d.y > 0 {
		d.y += size * 0.5
	}
	d.Text(s, Style{Size: size, Bold: true, SpaceAfter: size * 0.4})
}

// Rule draws a thin horizontal line across the text width.
func (d *Document) Rule() {
	d.ensure(8)
	d.y += 3
	d.hline(d.cur(), 0, d.contentW(), d.y, 0.75, Gray(0.6))
	d.y += 5
}

// Column describes one table column.
type Column struct {
	Header string
	// Width is the column's share of the table width; zero counts as 1.
	Width float64
	Align Align
}

// Table is a grid of text with a header row.
type Table struct {
	Columns []Column
	Rows    [][]string
	// FontSize defaults to 10.
	FontSize float64
	// HeaderFill defaults to light gray.
	HeaderFill Color
	// BoldLastRow draws the final row in bold, for totals.
	BoldLastRow bool
}

const (
	cellPadX = 4.0
	cellPadY = 3.5
)

// Table draws t. A row never splits across pages; the header repeats on each
// new page. A row that cannot fit on a page of its own returns ErrRowTooTall.
func (d *Document) Table(t Table) error {
	if len(t.Columns) == 0 {
		return errors.New("pdf: table has no columns")
	}
	size := t.FontSize
	if size <= 0 {
		size = 10
	}
	fill := t.HeaderFill
	if fill == (Color{}) {
		fill = Gray(0.9)
	}
	total := 0.0
	weights := make([]float64, len(t.Columns))
	for i, c := range t.Columns {
		weights[i] = c.Width
		if weights[i] <= 0 {
			weights[i] = 1
		}
		total += weights[i]
	}
	widths := make([]float64, len(weights))
	for i := range weights {
		widths[i] = d.contentW() * weights[i] / total
	}
	for i, row := range t.Rows {
		if len(row) != len(t.Columns) {
			return fmt.Errorf("pdf: table row %d has %d cells, want %d", i, len(row), len(t.Columns))
		}
	}
	header := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		header[i] = c.Header
	}

	layout := func(cells []string, bold bool) ([][]string, float64) {
		lines := make([][]string, len(cells))
		most := 1
		for i, c := range cells {
			lines[i] = wrap(c, widths[i]-2*cellPadX, size, bold)
			most = max(most, len(lines[i]))
		}
		return lines, float64(most)*lineH(size) + 2*cellPadY
	}
	draw := func(lines [][]string, h float64, bold, shaded bool) {
		p := d.cur()
		if shaded {
			d.fillRect(p, 0, d.y, d.contentW(), h, fill)
		}
		x := 0.0
		for i, col := range t.Columns {
			for j, line := range lines[i] {
				lx := d.alignedX(line, x+cellPadX, widths[i]-2*cellPadX, size, bold, col.Align)
				d.drawText(p, line, lx, d.y+cellPadY+float64(j)*lineH(size)+size, size, bold, Color{})
			}
			x += widths[i]
		}
		d.hline(p, 0, d.contentW(), d.y+h, 0.5, Gray(0.75))
		d.y += h
	}
	drawHeader := func() {
		lines, h := layout(header, true)
		draw(lines, h, true, true)
	}

	_, hh := layout(header, true)
	d.ensure(hh + lineH(size) + 2*cellPadY)
	drawHeader()
	for i, row := range t.Rows {
		bold := t.BoldLastRow && i == len(t.Rows)-1
		lines, h := layout(row, bold)
		if h+hh > d.usableH() {
			return ErrRowTooTall
		}
		if d.y+h > d.usableH() {
			d.addPage()
			drawHeader()
		}
		draw(lines, h, bold, false)
	}
	d.y += 8
	return nil
}

func textString(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] < 32 || s[i] > 126 {
			ascii = false
			break
		}
	}
	if ascii {
		return pdfString(s)
	}
	u := utf16.Encode([]rune(s))
	var b strings.Builder
	b.WriteString("<FEFF")
	for _, c := range u {
		fmt.Fprintf(&b, "%04X", c)
	}
	b.WriteByte('>')
	return b.String()
}

func pdfDate(t time.Time) string { return "(D:" + t.UTC().Format("20060102150405") + "Z)" }

// Bytes returns the finished PDF. It can be called more than once; the
// document is not changed.
func (d *Document) Bytes() ([]byte, error) {
	var out bytes.Buffer
	var offsets []int
	obj := func(n int, body string) {
		for len(offsets) < n {
			offsets = append(offsets, 0)
		}
		offsets[n-1] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")

	const (
		catalog = 1
		pagesID = 2
		fontReg = 3
		fontBld = 4
		info    = 5
		first   = 6
	)
	n := len(d.pages)
	kids := make([]string, n)
	for i := range d.pages {
		kids[i] = fmt.Sprintf("%d 0 R", first+2*i)
	}
	obj(catalog, fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", pagesID))
	obj(pagesID, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n))
	obj(fontReg, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj(fontBld, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")

	created := d.meta.Created
	if created.IsZero() {
		created = time.Now()
	}
	var im strings.Builder
	im.WriteString("<< ")
	for _, kv := range [][2]string{{"Title", d.meta.Title}, {"Author", d.meta.Author}, {"Subject", d.meta.Subject}, {"Keywords", d.meta.Keywords}} {
		if kv[1] != "" {
			fmt.Fprintf(&im, "/%s %s ", kv[0], textString(kv[1]))
		}
	}
	creator := d.meta.Creator
	if creator == "" {
		creator = "Fletch"
	}
	fmt.Fprintf(&im, "/Creator %s /Producer (Fletch pdf) /CreationDate %s >>", textString(creator), pdfDate(created))
	obj(info, im.String())

	for i, p := range d.pages {
		var content bytes.Buffer
		content.Write(p.buf.Bytes())
		if d.numbers {
			label := fmt.Sprintf("Page %d of %d", i+1, n)
			fmt.Fprintf(&content, "BT /F1 9 Tf 0.4 0.4 0.4 rg %s %s Td %s Tj ET\n",
				num(d.size.W/2-textWidth(label, 9, false)/2), num(d.margin*0.55), pdfString(label))
		}
		pid, cid := first+2*i, first+2*i+1
		obj(pid, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %s %s] /Resources << /Font << /F1 %d 0 R /F2 %d 0 R >> >> /Contents %d 0 R >>",
			pagesID, num(d.size.W), num(d.size.H), fontReg, fontBld, cid))
		data, filter := content.Bytes(), ""
		if d.compress {
			var z bytes.Buffer
			w := zlib.NewWriter(&z)
			if _, err := w.Write(data); err != nil {
				return nil, err
			}
			if err := w.Close(); err != nil {
				return nil, err
			}
			data, filter = z.Bytes(), " /Filter /FlateDecode"
		}
		obj(cid, fmt.Sprintf("<< /Length %d%s >>\nstream\n%s\nendstream", len(data), filter, data))
	}

	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	sum := sha256.Sum256(out.Bytes())
	id := hex.EncodeToString(sum[:16])
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R /Info %d 0 R /ID [<%s> <%s>] >>\nstartxref\n%d\n%%%%EOF\n",
		len(offsets)+1, catalog, info, id, id, xref)
	return out.Bytes(), nil
}

// WriteTo writes the finished PDF to w.
func (d *Document) WriteTo(w io.Writer) (int64, error) {
	b, err := d.Bytes()
	if err != nil {
		return 0, err
	}
	n, err := w.Write(b)
	return int64(n), err
}
