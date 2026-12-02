// Package rt renders <f:img> elements whose attributes are only known at
// render time. Generated code calls Picture; the app installs its
// images.Service in each request's context with WithService.
package rt

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/images"
)

// Component is the shape of crest.Component, declared here so this package
// needs nothing from Crest.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

// Options are the attributes of <f:img> other than src and alt.
type Options struct {
	Preset   string
	Sizes    string
	Class    string
	Priority bool
}

type serviceKey struct{}

// WithService returns a context whose <f:img> elements resolve through svc.
func WithService(ctx context.Context, svc images.Service) context.Context {
	return context.WithValue(ctx, serviceKey{}, svc)
}

// ErrNoService is returned when an <f:img> renders without WithService.
var ErrNoService = errors.New("rt: no images.Service in the context; install one with rt.WithService")

// Picture returns the component for one <f:img>.
func Picture(ref images.Ref, o Options, alt string) Component {
	return picture{ref: ref, o: o, alt: alt}
}

type picture struct {
	ref images.Ref
	o   Options
	alt string
}

func (p picture) Render(ctx context.Context, w io.Writer) error {
	svc, _ := ctx.Value(serviceKey{}).(images.Service)
	if svc == nil {
		return ErrNoService
	}
	pic, err := svc.Picture(ctx, p.ref, p.o.Preset)
	var denied *images.AuthError
	if errors.Is(err, images.ErrNotFound) && !errors.As(err, &denied) {
		_, err = io.WriteString(w, missingMarkup(ctx, svc, p.ref, p.o, p.alt))
		return err
	}
	if err != nil {
		return fmt.Errorf("<f:img src=%s preset=%q>: %w", p.ref, p.o.Preset, err)
	}
	_, err = io.WriteString(w, markup(pic, p.o, p.alt))
	return err
}

// missingMarkup renders the <img> for an original that is not there: the
// page survives, and the browser shows the alt text. The intrinsic size is
// unknown, so there is no width or height. srcset lists the preset's widths
// when the service can sign URLs.
func missingMarkup(ctx context.Context, svc images.Service, ref images.Ref, o Options, alt string) string {
	var b strings.Builder
	attr := func(name, value string) {
		b.WriteString(" " + name + `="` + html.EscapeString(value) + `"`)
	}
	b.WriteString("<img")
	for _, pr := range svc.Presets() {
		if pr.Name != o.Preset {
			continue
		}
		var set []string
		for _, w := range pr.Widths {
			if u, err := svc.URL(ctx, ref, images.Op{Width: w, Fit: images.Within}); err == nil {
				set = append(set, u+" "+strconv.Itoa(w)+"w")
			}
		}
		if len(set) > 0 {
			attr("src", strings.Fields(set[len(set)-1])[0])
			attr("srcset", strings.Join(set, ", "))
		}
		break
	}
	if o.Sizes != "" {
		attr("sizes", o.Sizes)
	}
	attr("alt", alt)
	if o.Class != "" {
		attr("class", o.Class)
	}
	attr("data-missing", "true")
	if o.Priority {
		attr("fetchpriority", "high")
	} else {
		attr("loading", "lazy")
	}
	attr("decoding", "async")
	b.WriteString(">")
	return b.String()
}

// markup renders pic as <picture> with a <source> per extra format, or as a
// plain <img> when there is one format.
func markup(pic images.Picture, o Options, alt string) string {
	var b strings.Builder
	attr := func(name, value string) {
		b.WriteString(" " + name + `="` + html.EscapeString(value) + `"`)
	}
	if len(pic.Sources) > 0 {
		b.WriteString("<picture>")
		for _, s := range pic.Sources {
			b.WriteString("<source")
			attr("type", s.Type)
			attr("srcset", s.Srcset)
			if o.Sizes != "" {
				attr("sizes", o.Sizes)
			}
			b.WriteString(">")
		}
	}
	b.WriteString("<img")
	attr("src", pic.Src)
	attr("srcset", pic.Srcset)
	if o.Sizes != "" {
		attr("sizes", o.Sizes)
	}
	attr("width", strconv.Itoa(pic.Width))
	attr("height", strconv.Itoa(pic.Height))
	attr("alt", alt)
	if o.Class != "" {
		attr("class", o.Class)
	}
	if o.Priority {
		attr("fetchpriority", "high")
	} else {
		attr("loading", "lazy")
	}
	attr("decoding", "async")
	if pic.Placeholder != "" {
		attr("style", "background:url("+pic.Placeholder+") center/cover no-repeat")
	}
	b.WriteString(">")
	if len(pic.Sources) > 0 {
		b.WriteString("</picture>")
	}
	return b.String()
}
