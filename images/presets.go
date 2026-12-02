package images

import (
	"image"
	"slices"
)

// Variant is one image a preset produces for a given original.
type Variant struct {
	// PresetWidth is the preset width that asked for this variant.
	PresetWidth int
	// Op is the transform that builds it.
	Op Op
	// Width and Height are the output size.
	Width, Height int
}

// PresetVariants lists the variants of p for an original described by src,
// in format order, then width order. encodes is what the processor can
// write. Widths that come out the same size, such as several widths above
// the original under Within, are listed once.
//
// Unset preset fields default to: Cover when an Aspect is set, else Within;
// the original's own format family (PNG for PNG and GIF, else JPEG); and
// quality 75. Preset formats the processor cannot encode are dropped.
func PresetVariants(p Preset, src Info, encodes []Format) []Variant {
	var out []Variant
	for _, f := range presetFormatsFor(p, src.Format, encodes) {
		seen := map[image.Point]bool{}
		for _, w := range p.Widths {
			op := presetOp(p, w, f)
			dw, dh, _ := plan(src.Width, src.Height, op)
			if seen[image.Pt(dw, dh)] {
				continue
			}
			seen[image.Pt(dw, dh)] = true
			out = append(out, Variant{PresetWidth: w, Op: op, Width: dw, Height: dh})
		}
	}
	return out
}

func presetOp(p Preset, width int, f Format) Op {
	op := Op{Width: width, Fit: p.Fit, Format: f, Quality: defaultQuality}
	if p.Aspect.W > 0 && p.Aspect.H > 0 {
		op.Height = max(1, width*p.Aspect.H/p.Aspect.W)
		if op.Fit == "" {
			op.Fit = Cover
		}
	}
	if op.Fit == "" {
		op.Fit = Within
	}
	return op
}

// presetFormatsFor picks the formats of p for an original of format src.
func presetFormatsFor(p Preset, src Format, encodes []Format) []Format {
	var out []Format
	for _, f := range p.Formats {
		if slices.Contains(encodes, f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		if f := defaultFormat(src); slices.Contains(encodes, f) {
			return []Format{f}
		}
		if len(encodes) > 0 {
			return encodes[:1]
		}
	}
	return out
}

// presetFormats is every format a preset URL may ask for, whatever the
// original's format.
func presetFormats(p Preset, encodes []Format) []Format {
	out := presetFormatsFor(p, PNG, encodes)
	for _, f := range presetFormatsFor(p, JPEG, encodes) {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}
