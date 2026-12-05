package images

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"image"
	"io"
)

const tagOrientation = 0x0112

// jpegOrientation returns the EXIF Orientation (1 to 8) of the JPEG data,
// or 1 when there is none or it is malformed.
func jpegOrientation(data []byte) int {
	return scanJPEG(bufio.NewReader(bytes.NewReader(data)), nil)
}

// scanJPEG walks the marker segments of the JPEG in r up to its first scan
// and returns the orientation of the first valid EXIF APP1 segment, or 1.
// It skips other APPn and COM segments without buffering them, so EXIF after
// a large ICC profile is found in a bounded amount of memory. When keep is
// not nil it receives every byte read except whole APPn and COM segments:
// keep followed by the rest of r is a JPEG with the same frame header.
func scanJPEG(r *bufio.Reader, keep *bytes.Buffer) int {
	put := func(b ...byte) {
		if keep != nil {
			keep.Write(b)
		}
	}
	var soi [2]byte
	n, _ := io.ReadFull(r, soi[:])
	put(soi[:n]...)
	if n < 2 || soi[0] != 0xFF || soi[1] != 0xD8 {
		return 1
	}
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 1
		}
		if b != 0xFF {
			put(b)
			return 1
		}
		m, err := r.ReadByte()
		if err != nil {
			put(b)
			return 1
		}
		switch {
		case m == 0xFF:
			put(b)
			_ = r.UnreadByte()
			continue
		case m == 0x01 || (m >= 0xD0 && m <= 0xD8):
			put(b, m)
			continue
		case m == 0xD9 || m == 0xDA:
			put(b, m)
			return 1
		}
		var l [2]byte
		k, _ := io.ReadFull(r, l[:])
		size := int64(binary.BigEndian.Uint16(l[:])) - 2
		app := m >= 0xE0 && m <= 0xEF || m == 0xFE
		if k < 2 || size < 0 || !app {
			put(b, m)
			put(l[:k]...)
			if k < 2 || size < 0 {
				return 1
			}
			w := io.Discard
			if keep != nil {
				w = keep
			}
			if _, err := io.CopyN(w, r, size); err != nil {
				return 1
			}
			continue
		}
		if m != 0xE1 {
			if _, err := io.CopyN(io.Discard, r, size); err != nil {
				return 1
			}
			continue
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 1
		}
		if o := tiffOrientation(payload); o != 0 {
			return o
		}
	}
}

// tiffOrientation reads Orientation from an APP1 payload, or returns 0 when
// the payload is not EXIF or has no valid tag.
func tiffOrientation(p []byte) int {
	if len(p) < 6+8 || string(p[:6]) != "Exif\x00\x00" {
		return 0
	}
	t := p[6:]
	var bo binary.ByteOrder
	switch string(t[:4]) {
	case "II*\x00":
		bo = binary.LittleEndian
	case "MM\x00*":
		bo = binary.BigEndian
	default:
		return 0
	}
	off := uint64(bo.Uint32(t[4:]))
	if off+2 > uint64(len(t)) {
		return 0
	}
	count := uint64(bo.Uint16(t[off:]))
	for k := range count {
		e := off + 2 + k*12
		if e+12 > uint64(len(t)) {
			return 0
		}
		if bo.Uint16(t[e:]) != tagOrientation {
			continue
		}
		if bo.Uint16(t[e+2:]) != 3 || bo.Uint32(t[e+4:]) != 1 {
			return 0
		}
		if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
			return v
		}
		return 0
	}
	return 0
}

// orient applies EXIF orientation o (2 to 8) to img and returns an RGBA
// image whose origin is (0, 0). Orientations 5 to 8 swap the dimensions.
func orient(img image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return img
	}
	src := toRGBA(img)
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			copy(dst.Pix[y*dst.Stride+x*4:y*dst.Stride+x*4+4], src.Pix[sy*src.Stride+sx*4:sy*src.Stride+sx*4+4])
		}
	}
	return dst
}
