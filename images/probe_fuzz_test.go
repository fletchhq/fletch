package images

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func pngWithDims(w, h uint32) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 2
	chunk := append([]byte("IHDR"), ihdr...)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], 13)
	b.Write(l[:])
	b.Write(chunk)
	binary.BigEndian.PutUint32(l[:], crc32.ChecksumIEEE(chunk))
	b.Write(l[:])
	return b.Bytes()
}

func gifWithDims(w, h uint16) []byte {
	b := []byte("GIF89a")
	b = binary.LittleEndian.AppendUint16(b, w)
	b = binary.LittleEndian.AppendUint16(b, h)
	return append(b, 0x80, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x2c, 0, 0, 0, 0, 1, 0, 1, 0, 0, 2, 2, 0x44, 1, 0, 0x3b)
}

func jpegWithDims(w, h uint16) []byte {
	b := []byte{0xff, 0xd8, 0xff, 0xc0, 0, 11, 8}
	b = binary.BigEndian.AppendUint16(b, h)
	b = binary.BigEndian.AppendUint16(b, w)
	return append(b, 1, 1, 0x11, 0, 0xff, 0xd9)
}

// gifFrameSmallerThanScreen declares a 12336x48 logical screen holding one
// 1x1 frame.
var gifFrameSmallerThanScreen = []byte("GIF87a000\x00\x8000000000,0  \x00\x01\x00\x01\x000\x02\x02a1\x00")

func FuzzProbeImage(f *testing.F) {
	im := image.NewRGBA(image.Rect(0, 0, 4, 3))
	im.Set(1, 1, color.RGBA{R: 200, A: 255})
	var pb, jb, gb bytes.Buffer
	_ = png.Encode(&pb, im)
	_ = jpeg.Encode(&jb, im, nil)
	_ = gif.Encode(&gb, im, nil)

	seeds := [][]byte{
		pb.Bytes(), jb.Bytes(), gb.Bytes(),
		pb.Bytes()[:8], pb.Bytes()[:20], pb.Bytes()[:len(pb.Bytes())/2],
		jb.Bytes()[:2], jb.Bytes()[:len(jb.Bytes())/2],
		gb.Bytes()[:6], gb.Bytes()[:10],
		pngWithDims(65535, 65535), pngWithDims(1<<31-1, 1<<31-1), pngWithDims(0, 0), pngWithDims(1<<32-1, 1),
		pngWithDims(1000, 1000), pngWithDims(1001, 1000),
		gifWithDims(65535, 65535), gifWithDims(0, 0), gifWithDims(1, 1),
		jpegWithDims(65535, 65535), jpegWithDims(0, 0), jpegWithDims(1, 1),
		[]byte("RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00\x00\x00\x00\x00\x9d\x01\x2a\xff\xff\xff\xff"),
		[]byte("RIFF\x00\x00\x00\x00WEBP"),
		[]byte("BM"), []byte("GIF"), []byte("\x89PNG"), []byte("\xff\xd8"),
		[]byte("<svg xmlns='http://www.w3.org/2000/svg' width='99999' height='99999'/>"),
		gifFrameSmallerThanScreen,
		{}, {0}, bytes.Repeat([]byte{0xff}, 256), bytes.Repeat([]byte{0}, 4096),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	limits := Limits{MaxPixels: 1_000_000, MaxBytes: 1 << 20}
	p := NewProcessor(limits)
	ctx := context.Background()

	f.Fuzz(func(t *testing.T, data []byte) {
		info, err := p.Probe(ctx, bytes.NewReader(data))
		if err != nil {
			return
		}
		if info.Width <= 0 || info.Height <= 0 {
			t.Fatalf("accepted non-positive dimensions %dx%d", info.Width, info.Height)
		}
		if int64(info.Width)*int64(info.Height) > int64(limits.MaxPixels) {
			t.Fatalf("accepted %dx%d over the %d pixel limit", info.Width, info.Height, limits.MaxPixels)
		}
		if int64(len(data)) > limits.MaxBytes {
			t.Fatalf("accepted %d bytes over the %d byte limit", len(data), limits.MaxBytes)
		}
		var out bytes.Buffer
		_, _ = p.Process(ctx, bytes.NewReader(data), Op{Width: 8, Format: PNG}, &out)
	})
}

func offsetFrameGIF(t *testing.T) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	im := image.NewPaletted(image.Rect(5, 3, 9, 7), pal)
	im.SetColorIndex(6, 4, 1)
	var b bytes.Buffer
	g := &gif.GIF{Image: []*image.Paletted{im}, Delay: []int{0}, Config: image.Config{ColorModel: pal, Width: 9, Height: 7}}
	if err := gif.EncodeAll(&b, g); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestProcessUsesDecodedFrameBounds(t *testing.T) {
	p := NewProcessor(Limits{MaxPixels: 1_000_000, MaxBytes: 1 << 20})
	ctx := context.Background()
	cases := []struct {
		name string
		data []byte
		w, h int
	}{
		{"frame smaller than screen", gifFrameSmallerThanScreen, 1, 1},
		{"frame offset inside screen", offsetFrameGIF(t), 4, 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, op := range []Op{{}, {Width: 8, Format: PNG}, {Width: 3, Height: 2, Fit: Cover}, {Width: 50, Height: 50, Fit: Contain}} {
				var out bytes.Buffer
				info, err := p.Process(ctx, bytes.NewReader(c.data), op, &out)
				if err != nil {
					t.Fatalf("Process(%+v): %v", op, err)
				}
				got, err := png.DecodeConfig(&out)
				if err != nil || got.Width != info.Width || got.Height != info.Height {
					t.Fatalf("Process(%+v) = %+v, encoded %+v, %v", op, info, got, err)
				}
				if op == (Op{}) && (info.Width != c.w || info.Height != c.h) {
					t.Fatalf("identity size = %dx%d, want %dx%d", info.Width, info.Height, c.w, c.h)
				}
			}
			if _, err := p.Placeholder(ctx, bytes.NewReader(c.data), PlaceholderSpec{Kind: Blur}); err != nil {
				t.Fatalf("Placeholder: %v", err)
			}
		})
	}
}
