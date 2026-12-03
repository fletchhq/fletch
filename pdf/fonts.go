package pdf

// Helvetica and Helvetica-Bold advertised widths in 1/1000 em for the ASCII
// printable range 32..126, from the Adobe core-14 font metrics.
var helvWidths = [95]uint16{
	278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278,
	556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778,
	667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556,
	556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584,
}

var helvBoldWidths = [95]uint16{
	278, 333, 474, 556, 556, 889, 722, 238, 333, 333, 389, 584, 278, 333, 278, 278,
	556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 333, 333, 584, 584, 584, 611,
	975, 722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778,
	667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 333, 278, 333, 584, 556,
	333, 556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611,
	611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500, 389, 280, 389, 584,
}

// winAnsiExtra maps Unicode to the WinAnsi (cp1252) bytes 0x80..0x9F.
var winAnsiExtra = map[rune]byte{
	'€': 0x80, '‚': 0x82, 'ƒ': 0x83, '„': 0x84, '…': 0x85, '†': 0x86, '‡': 0x87, 'ˆ': 0x88,
	'‰': 0x89, 'Š': 0x8A, '‹': 0x8B, 'Œ': 0x8C, 'Ž': 0x8E, '‘': 0x91, '’': 0x92, '“': 0x93,
	'”': 0x94, '•': 0x95, '–': 0x96, '—': 0x97, '˜': 0x98, '™': 0x99, 'š': 0x9A, '›': 0x9B,
	'œ': 0x9C, 'ž': 0x9E, 'Ÿ': 0x9F,
}

// winAnsi converts r to its WinAnsi byte, or '?' when the font has no glyph.
func winAnsi(r rune) byte {
	switch {
	case r == '\t':
		return ' '
	case r >= 32 && r <= 126:
		return byte(r)
	case r >= 160 && r <= 255:
		return byte(r)
	}
	if b, ok := winAnsiExtra[r]; ok {
		return b
	}
	return '?'
}

// accentBase gives the ASCII letter whose width approximates a Latin-1
// accented letter, indexed from 192.
const accentBase = "AAAAAAACEEEEIIIIDNOOOOO\xd7OUUUUYTsaaaaaaaceeeeiiiidnooooo\xf7ouuuuyty"

func glyphWidth(b byte, bold bool) float64 {
	tbl := &helvWidths
	if bold {
		tbl = &helvBoldWidths
	}
	switch {
	case b >= 32 && b <= 126:
		return float64(tbl[b-32])
	case b == 0xA0:
		return 278
	case b >= 192:
		switch c := accentBase[b-192]; c {
		case 0xd7, 0xf7:
			return 584
		default:
			if c >= 32 && c <= 126 {
				return float64(tbl[c-32])
			}
		}
	}
	switch b {
	case 0x85, 0x97, 0x99:
		return 1000
	case 0x96:
		return 556
	case 0x95:
		return 350
	case 0x91, 0x92:
		return 222
	case 0x93, 0x94:
		if bold {
			return 500
		}
		return 333
	case 0xA9, 0xAE:
		return 737
	case 0xB0:
		return 400
	case 0xB1, 0xD7, 0xF7:
		return 584
	case 0xDF:
		return 611
	}
	return 556
}

// textWidth is the width of s in points at the font size.
func textWidth(s string, size float64, bold bool) float64 {
	w := 0.0
	for _, r := range s {
		w += glyphWidth(winAnsi(r), bold)
	}
	return w * size / 1000
}
