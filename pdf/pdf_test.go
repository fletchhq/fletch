package pdf

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var created = time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)

// parsed is a minimal reader for the PDFs this package writes: it follows
// startxref to the xref table, checks every offset, and returns the objects.
type parsed struct {
	raw     []byte
	objects map[int]string
	trailer string
}

func parse(t *testing.T, raw []byte) parsed {
	t.Helper()
	if !bytes.HasPrefix(raw, []byte("%PDF-1.4\n%")) || !bytes.HasSuffix(raw, []byte("\n%%EOF\n")) {
		t.Fatalf("bad header or trailer: %q ... %q", raw[:12], raw[len(raw)-12:])
	}
	i := bytes.LastIndex(raw, []byte("startxref\n"))
	rest := string(raw[i+len("startxref\n"):])
	xrefOff, err := strconv.Atoi(strings.SplitN(rest, "\n", 2)[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw[xrefOff:], []byte("xref\n0 ")) {
		t.Fatalf("startxref %d does not point at the xref table", xrefOff)
	}
	lines := strings.Split(string(raw[xrefOff:]), "\n")
	var count int
	_, _ = fmt.Sscanf(lines[1], "0 %d", &count)
	if lines[2] != "0000000000 65535 f " {
		t.Fatalf("xref free entry %q", lines[2])
	}
	p := parsed{raw: raw, objects: map[int]string{}}
	for n := 1; n < count; n++ {
		entry := lines[2+n]
		if len(entry) != 19 || !strings.HasSuffix(entry, " 00000 n ") {
			t.Fatalf("xref entry %d is %q", n, entry)
		}
		off, _ := strconv.Atoi(entry[:10])
		head := fmt.Sprintf("%d 0 obj\n", n)
		if !bytes.HasPrefix(raw[off:], []byte(head)) {
			t.Fatalf("object %d: offset %d does not start with %q", n, off, head)
		}
		end := bytes.Index(raw[off:], []byte("\nendobj\n"))
		if end < 0 {
			t.Fatalf("object %d has no endobj", n)
		}
		p.objects[n] = string(raw[off+len(head) : off+end])
	}
	j := bytes.Index(raw[xrefOff:], []byte("trailer\n"))
	p.trailer = string(raw[xrefOff+j:])
	if !strings.Contains(p.trailer, fmt.Sprintf("/Size %d", count)) || !strings.Contains(p.trailer, "/Root 1 0 R") {
		t.Fatalf("trailer %q", p.trailer)
	}
	return p
}

// pageText returns the decoded content stream of each page.
func (p parsed) pageContents(t *testing.T) []string {
	t.Helper()
	var out []string
	for n := 6; ; n += 2 {
		body, ok := p.objects[n+1]
		if !ok {
			return out
		}
		if !strings.HasPrefix(p.objects[n], "<< /Type /Page ") {
			t.Fatalf("object %d is not a page: %s", n, p.objects[n])
		}
		_, stream, _ := strings.Cut(body, "stream\n")
		stream = strings.TrimSuffix(stream, "\nendstream")
		hdr, _, _ := strings.Cut(body, "stream\n")
		m := regexp.MustCompile(`/Length (\d+)`).FindStringSubmatch(hdr)
		if l, _ := strconv.Atoi(m[1]); l != len(stream) {
			t.Fatalf("object %d: /Length %d but stream is %d bytes", n+1, l, len(stream))
		}
		if strings.Contains(hdr, "/FlateDecode") {
			r, err := zlib.NewReader(strings.NewReader(stream))
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			stream = string(b)
		}
		out = append(out, stream)
	}
}

var tjRe = regexp.MustCompile(`\((?:[^()\\]|\\.)*\) Tj`)

func shownText(content string) []string {
	var out []string
	for _, m := range tjRe.FindAllString(content, -1) {
		s := strings.TrimSuffix(m, " Tj")
		out = append(out, s[1:len(s)-1])
	}
	return out
}

func build(t *testing.T, d *Document) parsed {
	t.Helper()
	raw, err := d.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return parse(t, raw)
}

func TestMinimalDocumentIsStructurallyValid(t *testing.T) {
	d := New(WithMetadata(Metadata{Title: "Invoice #1", Author: "Acme (Pty)", Subject: "Billing", Keywords: "a,b", Creator: "billing-svc", Created: created}))
	d.Heading(1, "Invoice")
	d.Text("Thank you for your business.")
	p := build(t, d)
	if !strings.Contains(p.objects[2], "/Count 1") || !strings.Contains(p.objects[2], "/Kids [6 0 R]") {
		t.Fatal(p.objects[2])
	}
	for _, want := range []string{"/Title (Invoice #1)", "/Author (Acme \\(Pty\\))", "/Subject (Billing)", "/Keywords (a,b)", "/Creator (billing-svc)", "/Producer (Fletch pdf)", "/CreationDate (D:20261202150405Z)"} {
		if !strings.Contains(p.objects[5], want) {
			t.Errorf("info lacks %s: %s", want, p.objects[5])
		}
	}
	if !strings.Contains(p.objects[3], "/BaseFont /Helvetica ") || !strings.Contains(p.objects[4], "/BaseFont /Helvetica-Bold ") {
		t.Fatal("fonts")
	}
	if !strings.Contains(p.objects[6], "/MediaBox [0 0 595.28 841.89]") {
		t.Fatal(p.objects[6])
	}
	text := strings.Join(shownText(p.pageContents(t)[0]), "|")
	if text != "Invoice|Thank you for your business." {
		t.Fatal(text)
	}
}

func TestBytesIsRepeatableAndDoesNotMutate(t *testing.T) {
	d := New(PageNumbers(), WithMetadata(Metadata{Created: created}))
	d.Text("hello")
	a, _ := d.Bytes()
	b, _ := d.Bytes()
	if !bytes.Equal(a, b) {
		t.Fatal("Bytes is not repeatable")
	}
	d.Text("more")
	c, _ := d.Bytes()
	if bytes.Equal(a, c) {
		t.Fatal("adding content changed nothing")
	}
	var buf bytes.Buffer
	if n, err := d.WriteTo(&buf); err != nil || n != int64(buf.Len()) || !bytes.Equal(buf.Bytes(), c) {
		t.Fatalf("WriteTo: %d %v", n, err)
	}
}

func TestHelveticaMetrics(t *testing.T) {
	cases := []struct {
		s    string
		bold bool
		want float64
	}{
		{"Hello", false, 2.278 * 10},
		{"Hello", true, (722 + 556 + 278 + 278 + 611) * 10.0 / 1000},
		{" ", false, 2.78},
		{"WWW", false, 3 * 9.44},
		{"", false, 0},
		{"é", false, 5.56},
		{"€", false, 5.56},
		{"日", false, 5.56},
	}
	for _, c := range cases {
		if got := textWidth(c.s, 10, c.bold); got < c.want-0.001 || got > c.want+0.001 {
			t.Errorf("width(%q, bold=%v) = %v, want %v", c.s, c.bold, got, c.want)
		}
	}
	if len(helvWidths) != 95 || len(helvBoldWidths) != 95 {
		t.Fatal("tables must cover 32..126")
	}
}

func TestEscapingAndEncoding(t *testing.T) {
	d := New(WithMetadata(Metadata{Title: "Zoë — Quote", Created: created}))
	d.Text(`a (b) c\d`)
	d.Text("Café € “q” 日本")
	p := build(t, d)
	got := shownText(p.pageContents(t)[0])
	if got[0] != `a \(b\) c\\d` {
		t.Fatalf("%q", got[0])
	}
	if got[1] != `Caf\351 \200 \223q\224 ??` {
		t.Fatalf("%q", got[1])
	}
	if !strings.Contains(p.objects[5], "/Title <FEFF005A006F00EB00200014") && !strings.Contains(p.objects[5], "/Title <FEFF005A006F00EB0020201400") {
		t.Fatalf("non-ASCII metadata must be UTF-16BE: %s", p.objects[5])
	}
}

func TestWrapRespectsWidthAndNewlines(t *testing.T) {
	const w = 200.0
	text := "The quick brown fox jumps over the lazy dog and keeps running far away\n\nSecond paragraph here"
	lines := wrap(text, w, 11, false)
	if len(lines) < 4 || lines[len(lines)-1] != "Second paragraph here" {
		t.Fatalf("%q", lines)
	}
	blank := 0
	for _, l := range lines {
		if textWidth(l, 11, false) > w+0.001 {
			t.Errorf("line %q is %.1f wide", l, textWidth(l, 11, false))
		}
		if l == "" {
			blank++
		}
	}
	if blank != 1 {
		t.Fatalf("a blank line separates paragraphs: %q", lines)
	}
	long := wrap("Supercalifragilisticexpialidocious_and_then_some_more_letters", 80, 11, false)
	if len(long) < 3 {
		t.Fatalf("an overlong word is split: %q", long)
	}
	for _, l := range long {
		if textWidth(l, 11, false) > 80.001 {
			t.Errorf("%q too wide", l)
		}
	}
	if strings.Join(long, "") != "Supercalifragilisticexpialidocious_and_then_some_more_letters" {
		t.Fatal("splitting lost characters")
	}
	if got := wrap("", 100, 11, false); len(got) != 1 || got[0] != "" {
		t.Fatalf("%q", got)
	}
}

func TestPagesFlowAndNumbers(t *testing.T) {
	d := New(PageNumbers(), WithMetadata(Metadata{Created: created}))
	for i := 0; i < 120; i++ {
		d.Text(fmt.Sprintf("Line number %d", i))
	}
	if d.Pages() < 3 {
		t.Fatalf("pages = %d", d.Pages())
	}
	p := build(t, d)
	pages := p.pageContents(t)
	if len(pages) != d.Pages() || !strings.Contains(p.objects[2], fmt.Sprintf("/Count %d", len(pages))) {
		t.Fatalf("%d pages", len(pages))
	}
	seen := 0
	for i, c := range pages {
		texts := shownText(c)
		if last := texts[len(texts)-1]; last != fmt.Sprintf("Page %d of %d", i+1, len(pages)) {
			t.Errorf("page %d footer %q", i+1, last)
		}
		seen += len(texts) - 1
	}
	if seen != 120 {
		t.Fatalf("%d lines placed, want 120", seen)
	}
}

func TestPageBreakAndSpaceAndRule(t *testing.T) {
	d := New()
	d.PageBreak()
	if d.Pages() != 1 {
		t.Fatal("PageBreak on an empty page must not add one")
	}
	d.Text("one")
	d.Space(10)
	d.Rule()
	d.PageBreak()
	d.Text("two")
	d.Space(-5)
	if d.Pages() != 2 {
		t.Fatalf("pages = %d", d.Pages())
	}
	p := build(t, d)
	if !strings.Contains(p.pageContents(t)[0], " m ") || !strings.Contains(p.pageContents(t)[0], " l S") {
		t.Fatal("no rule drawn")
	}
}

func TestTableLayoutAlignmentAndPaging(t *testing.T) {
	cols := []Column{{Header: "Item", Width: 3}, {Header: "Qty", Width: 1, Align: Right}, {Header: "Amount", Width: 1.5, Align: Right}}
	var rows [][]string
	for i := 0; i < 80; i++ {
		rows = append(rows, []string{fmt.Sprintf("Widget %d with a rather long description that wraps inside the cell to prove row heights", i), "2", fmt.Sprintf("$%d.00", i)})
	}
	rows = append(rows, []string{"Total", "", "$3,160.00"})
	d := New(PageNumbers(), WithMetadata(Metadata{Created: created}))
	d.Heading(2, "Lines")
	if err := d.Table(Table{Columns: cols, Rows: rows, BoldLastRow: true}); err != nil {
		t.Fatal(err)
	}
	p := build(t, d)
	pages := p.pageContents(t)
	if len(pages) < 3 {
		t.Fatalf("pages = %d", len(pages))
	}
	for i, c := range pages {
		if n := strings.Count(c, "(Amount) Tj"); n != 1 {
			t.Errorf("page %d has %d header rows, want 1 (repeated on each page)", i+1, n)
		}
	}
	all := strings.Join(pages, "\n")
	for i := 0; i < 80; i++ {
		if !strings.Contains(all, fmt.Sprintf("(Widget %d ", i)) {
			t.Fatalf("row %d is missing", i)
		}
	}
	if !strings.Contains(all, "/F2 10.00 Tf 0.00 0.00 0.00 rg") || !strings.Contains(all, "($3,160.00) Tj") {
		t.Fatal("bold total row missing")
	}
	re := regexp.MustCompile(`([\d.]+) ([\d.]+) Td \(\$(\d+)\.00\) Tj`)
	right := 595.28 - 56 - cellPadX
	for _, m := range re.FindAllStringSubmatch(pages[0], 3) {
		x, _ := strconv.ParseFloat(m[1], 64)
		w := textWidth("$"+m[3]+".00", 10, false)
		if x+w < right-0.05 || x+w > right+0.05 {
			t.Errorf("right-aligned cell ends at %.2f, want %.2f", x+w, right)
		}
	}
	if strings.Count(pages[0], " re f") < 1 {
		t.Fatal("header fill missing")
	}
}

func TestTableErrors(t *testing.T) {
	d := New()
	if err := d.Table(Table{}); err == nil {
		t.Error("no columns accepted")
	}
	if err := d.Table(Table{Columns: []Column{{Header: "a"}, {Header: "b"}}, Rows: [][]string{{"only one"}}}); err == nil || !strings.Contains(err.Error(), "row 0 has 1 cells, want 2") {
		t.Errorf("ragged row: %v", err)
	}
	huge := strings.Repeat("word ", 4000)
	if err := d.Table(Table{Columns: []Column{{Header: "a"}}, Rows: [][]string{{huge}}}); !errors.Is(err, ErrRowTooTall) {
		t.Errorf("tall row: %v", err)
	}
}

func TestStylesAlignmentAndSizes(t *testing.T) {
	d := New(PageSize(Letter), Margin(72))
	d.Text("right", Style{Align: Right, Size: 12, Color: RGB(255, 0, 0)})
	d.Text("centered", Style{Align: Center, Bold: true})
	d.Heading(3, "small heading")
	p := build(t, d)
	c := p.pageContents(t)[0]
	if !strings.Contains(p.objects[6], "/MediaBox [0 0 612.00 792.00]") {
		t.Fatal(p.objects[6])
	}
	rightX := 72 + (612 - 144) - textWidth("right", 12, false)
	if !strings.Contains(c, fmt.Sprintf("/F1 12.00 Tf 1.00 0.00 0.00 rg %.2f ", rightX)) {
		t.Fatalf("right alignment/color: %s", c)
	}
	if !strings.Contains(c, "/F2 11.00 Tf") || !strings.Contains(c, "/F2 12.00 Tf") {
		t.Fatalf("styles: %s", c)
	}
}

func TestCompress(t *testing.T) {
	mk := func(opts ...Option) []byte {
		d := New(append(opts, WithMetadata(Metadata{Created: created}))...)
		for i := 0; i < 40; i++ {
			d.Text("Repeated line of text for compression")
		}
		b, err := d.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	plain, small := mk(), mk(Compress())
	if len(small) >= len(plain) {
		t.Fatalf("compressed %d >= plain %d", len(small), len(plain))
	}
	got := strings.Join(shownText(parse(t, small).pageContents(t)[0]), "|")
	want := strings.Join(shownText(parse(t, plain).pageContents(t)[0]), "|")
	if got != want {
		t.Fatal("compressed content differs")
	}
}

func TestInvalidOptionsFallBack(t *testing.T) {
	d := New(PageSize(Size{}), Margin(10000))
	d.Text("x")
	if _, err := d.Bytes(); err != nil {
		t.Fatal(err)
	}
	if d.size != A4 || d.margin != 56 {
		t.Fatalf("%v %v", d.size, d.margin)
	}
}

// TestExternalReaders opens a rich document with poppler when it is
// installed: a real reader must accept the file and extract the text.
func TestExternalReaders(t *testing.T) {
	pdfinfo, err1 := exec.LookPath("pdfinfo")
	pdftotext, err2 := exec.LookPath("pdftotext")
	if err1 != nil || err2 != nil {
		t.Skip("poppler (pdfinfo, pdftotext) is not installed")
	}
	d := New(PageNumbers(), Compress(), WithMetadata(Metadata{Title: "Invoice INV-0042", Author: "Fletch Test", Subject: "External validation", Created: created}))
	d.Heading(1, "Invoice INV-0042")
	d.Text("Bill to: Zoë Müller (Café Ltd)\nNet 30 — due 2027-01-01")
	d.Rule()
	var rows [][]string
	for i := 1; i <= 60; i++ {
		rows = append(rows, []string{fmt.Sprintf("Service line %d", i), "1", fmt.Sprintf("%d.00", i*10)})
	}
	rows = append(rows, []string{"Total", "", "18,300.00"})
	if err := d.Table(Table{Columns: []Column{{Header: "Description", Width: 4}, {Header: "Qty", Align: Right}, {Header: "Amount", Align: Right, Width: 2}}, Rows: rows, BoldLastRow: true}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "inv.pdf")
	raw, _ := d.Bytes()
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(pdfinfo, file)
	cmd.Stderr = &stderr
	info, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("pdfinfo: %v\n%s\n%s", err, info, stderr.String())
	}
	for _, want := range []string{`Title:\s+Invoice INV-0042`, `Author:\s+Fletch Test`, `PDF version:\s+1\.4`, fmt.Sprintf(`Pages:\s+%d\n`, d.Pages())} {
		if !regexp.MustCompile(want).Match(info) {
			t.Errorf("pdfinfo lacks %q:\n%s", want, info)
		}
	}
	stderr.Reset()
	cmd = exec.Command(pdftotext, "-layout", file, "-")
	cmd.Stderr = &stderr
	text, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("pdftotext: %v\n%s", err, stderr.String())
	}
	for _, want := range []string{"Invoice INV-0042", "Zoë Müller (Café Ltd)", "Net 30 — due 2027-01-01", "Service line 60", "18,300.00", "Page 1 of " + fmt.Sprint(d.Pages())} {
		if !strings.Contains(string(text), want) {
			t.Errorf("pdftotext lacks %q", want)
		}
	}
}
