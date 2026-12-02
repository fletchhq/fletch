//go:build cgo

package vips

/*
#cgo pkg-config: vips
#include <stdlib.h>
#include <string.h>
#include <vips/vips.h>

static int fletch_init(void) {
	if (VIPS_INIT("fletch")) return -1;
	vips_cache_set_max(0);
	vips_cache_set_max_mem(0);
	vips_cache_set_max_files(0);
	vips_block_untrusted_set(TRUE);
	return 0;
}

static int fletch_has_operation(const char *nickname) {
	return vips_type_find("VipsOperation", nickname) != 0;
}

typedef struct {
	int width, height, swap, av1;
	char loader[64];
} fletch_header;

static int fletch_probe(const void *buf, size_t len, fletch_header *out) {
	const char *loader = vips_foreign_find_load_buffer(buf, len);
	if (!loader) return -1;
	g_strlcpy(out->loader, loader, sizeof(out->loader));
	VipsImage *img = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL);
	if (!img) return -1;
	out->width = vips_image_get_width(img);
	out->height = vips_image_get_height(img);
	out->swap = vips_image_get_orientation_swap(img);
	out->av1 = 0;
	const char *compression = NULL;
	if (vips_image_get_typeof(img, "heif-compression") &&
	    !vips_image_get_string(img, "heif-compression", &compression) &&
	    compression && strcmp(compression, "av1") == 0)
		out->av1 = 1;
	g_object_unref(img);
	return 0;
}

static int fletch_thumbnail_save(const void *buf, size_t len, int width, int height, int cover, double blur,
		const char *suffix, void **out, size_t *outlen, int *outw, int *outh) {
	VipsImage *thumb = NULL, *blurred = NULL;
	int r;
	if (cover)
		r = vips_thumbnail_buffer((void *)buf, len, &thumb, width, "height", height,
			"size", VIPS_SIZE_BOTH, "crop", VIPS_INTERESTING_CENTRE, NULL);
	else
		r = vips_thumbnail_buffer((void *)buf, len, &thumb, width, "height", height,
			"size", VIPS_SIZE_FORCE, NULL);
	if (r) return -1;
	VipsImage *img = thumb;
	if (blur > 0) {
		if (vips_gaussblur(thumb, &blurred, blur, NULL)) {
			g_object_unref(thumb);
			return -1;
		}
		img = blurred;
	}
	*outw = vips_image_get_width(img);
	*outh = vips_image_get_height(img);
	r = vips_image_write_to_buffer(img, suffix, out, outlen, NULL);
	if (blurred) g_object_unref(blurred);
	g_object_unref(thumb);
	return r;
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/fletchhq/fletch/images"
)

type processor struct {
	cfg config
}

// New returns a libvips Processor. It does no work until first use, when
// libvips is initialized once per process with its operation cache off and
// untrusted loaders blocked.
func New(opts ...Option) (images.Processor, error) {
	return &processor{cfg: newConfig(opts)}, nil
}

var lib struct {
	once    sync.Once
	err     error
	name    string
	encodes []images.Format
	decodes []images.Format
	keep    string
}

func initLib() error {
	lib.once.Do(func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if C.fletch_init() != 0 {
			lib.err = fmt.Errorf("vips: init: %s", vipsError())
			return
		}
		lib.name = "images.vips@" + version + "+libvips" + C.GoString(C.vips_version_string())
		lib.keep = "strip"
		if C.vips_version(0) > 8 || C.vips_version(0) == 8 && C.vips_version(1) >= 15 {
			lib.keep = "keep=none"
		}
		has := func(op string) bool {
			cs := C.CString(op)
			defer C.free(unsafe.Pointer(cs))
			return C.fletch_has_operation(cs) != 0
		}
		sample := samplePNG()
		canEncode := func(f images.Format) bool {
			_, _, _, err := renderUnchecked(sample, 4, 4, false, 0, suffix(f, defaultQuality))
			return err == nil
		}
		for _, f := range []images.Format{images.AVIF, images.WebP, images.JPEG, images.PNG} {
			if canEncode(f) {
				lib.encodes = append(lib.encodes, f)
			}
		}
		for _, l := range []struct {
			op string
			f  images.Format
		}{{"jpegload_buffer", images.JPEG}, {"pngload_buffer", images.PNG}, {"gifload_buffer", images.GIF}, {"webpload_buffer", images.WebP}, {"heifload_buffer", images.AVIF}} {
			if has(l.op) {
				lib.decodes = append(lib.decodes, l.f)
			}
		}
		C.vips_thread_shutdown()
	})
	return lib.err
}

func vipsError() string {
	msg := strings.TrimSpace(C.GoString(C.vips_error_buffer()))
	C.vips_error_clear()
	return msg
}

func suffix(f images.Format, quality int) string {
	if quality <= 0 {
		quality = defaultQuality
	}
	keep := lib.keep
	if keep == "" {
		keep = "strip"
	}
	switch f {
	case images.JPEG:
		return fmt.Sprintf(".jpg[Q=%d,%s,background=255,optimize_coding]", min(quality, 100), keep)
	case images.PNG:
		return fmt.Sprintf(".png[%s]", keep)
	case images.WebP:
		return fmt.Sprintf(".webp[Q=%d,%s]", min(quality, 100), keep)
	case images.AVIF:
		return fmt.Sprintf(".avif[Q=%d,%s,compression=av1]", min(quality, 100), keep)
	}
	return ""
}

func (p *processor) Name() string {
	if err := initLib(); err != nil {
		return "images.vips@" + version
	}
	return lib.name
}

func (p *processor) Formats() []images.Format {
	if initLib() != nil {
		return nil
	}
	return append([]images.Format(nil), lib.encodes...)
}

func (p *processor) Describe() images.ProcessorDescription {
	d := images.ProcessorDescription{Name: p.Name(), MaxPixels: p.cfg.maxPixels, MaxBytes: p.cfg.maxBytes}
	if initLib() == nil {
		d.Decodes = append([]images.Format(nil), lib.decodes...)
		d.Encodes = append([]images.Format(nil), lib.encodes...)
	}
	return d
}

// call runs fn on a locked OS thread with the original copied into C
// memory, which libvips may read until fn returns.
func call(data []byte, fn func(buf unsafe.Pointer, n C.size_t) error) error {
	if err := initLib(); err != nil {
		return err
	}
	return onThread(data, fn)
}

func onThread(data []byte, fn func(buf unsafe.Pointer, n C.size_t) error) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty image", images.ErrUnsupported)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer C.vips_thread_shutdown()
	buf := C.CBytes(data)
	defer C.free(buf)
	return fn(buf, C.size_t(len(data)))
}

func read(ctx context.Context, r io.Reader, lim config) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := readLimited(r, lim.maxBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: over the %d byte limit", err, lim.maxBytes)
	}
	return data, nil
}

func (p *processor) Probe(ctx context.Context, r io.Reader) (images.Info, error) {
	data, err := read(ctx, r, p.cfg)
	if err != nil {
		return images.Info{}, err
	}
	return probe(data, p.cfg)
}

func probe(data []byte, lim config) (images.Info, error) {
	if err := checkStdlibHeader(data, lim.maxPixels); err != nil {
		return images.Info{}, err
	}
	var hdr C.fletch_header
	err := call(data, func(buf unsafe.Pointer, n C.size_t) error {
		if C.fletch_probe(buf, n, &hdr) != 0 {
			return fmt.Errorf("%w: %s", images.ErrUnsupported, vipsError())
		}
		return nil
	})
	if err != nil {
		return images.Info{}, err
	}
	loader := strings.ToLower(C.GoString(&hdr.loader[0]))
	var f images.Format
	switch {
	case strings.Contains(loader, "jpeg"):
		f = images.JPEG
	case strings.Contains(loader, "png"):
		f = images.PNG
	case strings.Contains(loader, "gif"):
		f = images.GIF
	case strings.Contains(loader, "webp"):
		f = images.WebP
	case strings.Contains(loader, "heif") && hdr.av1 != 0:
		f = images.AVIF
	default:
		return images.Info{}, fmt.Errorf("%w: %s", images.ErrUnsupported, loader)
	}
	w, h := int(hdr.width), int(hdr.height)
	if hdr.swap != 0 {
		w, h = h, w
	}
	if w <= 0 || h <= 0 {
		return images.Info{}, fmt.Errorf("vips: header declares %dx%d", w, h)
	}
	if int64(w)*int64(h) > int64(lim.maxPixels) {
		return images.Info{}, fmt.Errorf("%w: %dx%d is over the %d pixel limit", images.ErrTooLarge, w, h, lim.maxPixels)
	}
	return images.Info{Format: f, Width: w, Height: h, Size: int64(len(data))}, nil
}

// render thumbnails data to w x h (cropping to the center when cover),
// optionally blurs, and encodes it with suffix.
func render(data []byte, w, h int, cover bool, blur float64, suffix string) ([]byte, int, int, error) {
	if err := initLib(); err != nil {
		return nil, 0, 0, err
	}
	return renderUnchecked(data, w, h, cover, blur, suffix)
}

func renderUnchecked(data []byte, w, h int, cover bool, blur float64, suffix string) ([]byte, int, int, error) {
	var out []byte
	var ow, oh C.int
	err := onThread(data, func(buf unsafe.Pointer, n C.size_t) error {
		cs := C.CString(suffix)
		defer C.free(unsafe.Pointer(cs))
		var res unsafe.Pointer
		var resLen C.size_t
		c := C.int(0)
		if cover {
			c = 1
		}
		if C.fletch_thumbnail_save(buf, n, C.int(w), C.int(h), c, C.double(blur), cs, &res, &resLen, &ow, &oh) != 0 {
			return fmt.Errorf("vips: %s", vipsError())
		}
		defer C.g_free(C.gpointer(res))
		out = C.GoBytes(res, C.int(resLen))
		return nil
	})
	return out, int(ow), int(oh), err
}

func (p *processor) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	lim := p.cfg.forOp(op)
	data, err := read(ctx, r, lim)
	if err != nil {
		return images.Info{}, err
	}
	in, err := probe(data, lim)
	if err != nil {
		return images.Info{}, err
	}
	format := op.Format
	if format == "" {
		format = defaultFormat(in.Format)
	}
	if !slices.Contains(lib.encodes, format) {
		return images.Info{}, fmt.Errorf("%w: cannot encode %q", images.ErrUnsupported, format)
	}
	dw, dh, cover := plan(in.Width, in.Height, op)
	if int64(dw)*int64(dh) > int64(lim.maxPixels) {
		return images.Info{}, fmt.Errorf("%w: output %dx%d is over the %d pixel limit", images.ErrTooLarge, dw, dh, lim.maxPixels)
	}
	if err := ctx.Err(); err != nil {
		return images.Info{}, err
	}
	out, ow, oh, err := render(data, dw, dh, cover, 0, suffix(format, op.Quality))
	if err != nil {
		return images.Info{}, err
	}
	n, err := io.Copy(w, bytes.NewReader(out))
	if err != nil {
		return images.Info{}, err
	}
	return images.Info{Format: format, Width: ow, Height: oh, Size: n}, nil
}

func (p *processor) Placeholder(ctx context.Context, r io.Reader, spec images.PlaceholderSpec) (string, error) {
	if spec.Kind == images.None || spec.Kind == "" {
		return "", nil
	}
	if spec.Kind != images.Blur {
		return "", fmt.Errorf("vips: unknown placeholder %q", spec.Kind)
	}
	data, err := read(ctx, r, p.cfg)
	if err != nil {
		return "", err
	}
	in, err := probe(data, p.cfg)
	if err != nil {
		return "", err
	}
	width := spec.Width
	if width <= 0 {
		width = placeholderWidth
	}
	dw, dh, _ := plan(in.Width, in.Height, images.Op{Width: width, Fit: images.Within})
	out, _, _, err := render(data, dw, dh, false, 1, suffix(images.JPEG, 40))
	if err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(out), nil
}
