package iconset_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/elements/icon/iconset"
)

var icons = fstest.MapFS{
	"check.svg":        {Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" stroke-width="2" class="lucide" aria-hidden="false"><path d="M20 6 9 17l-5-5"/></svg>`)},
	"lucide/x.svg":     {Data: []byte(`<?xml version="1.0"?><svg viewBox="0 0 24 24"/>`)},
	"titled.svg":       {Data: []byte(`<svg viewBox="0 0 24 24"><title>Warning</title><path d="M1 1"/></svg>`)},
	"labelled.svg":     {Data: []byte(`<svg viewBox="0 0 24 24" aria-label="Warning"><path d="M1 1"/></svg>`)},
	"not-svg.svg":      {Data: []byte(`<div/>`)},
	"lucide/other.txt": {Data: []byte(`x`)},
}

func render(t *testing.T, c iconset.Component) (string, error) {
	t.Helper()
	var b bytes.Buffer
	err := c.Render(context.Background(), &b)
	return b.String(), err
}

func TestRenderAttributes(t *testing.T) {
	s := iconset.New(icons)
	got, err := s.Render("check", iconset.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" stroke-width="2" width="20" height="20" aria-hidden="true" focusable="false"><path d="M20 6 9 17l-5-5"/></svg>`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	got, _ = s.Render("check", iconset.Options{Size: 16, Stroke: 1.75, Class: `a" onload="x()`})
	if strings.Count(got, "stroke-width") != 1 || !strings.Contains(got, `width="16" height="16" stroke-width="1.75" class="a&#34; onload=&#34;x()"`) {
		t.Fatalf("stroke, size, or escaped class wrong: %s", got)
	}
	if strings.Contains(got, `onload="`) {
		t.Fatalf("class broke out of its attribute: %s", got)
	}

	got, _ = s.Render("lucide:x", iconset.Options{Stroke: 2})
	if got != `<svg viewBox="0 0 24 24" width="20" height="20" stroke-width="2" aria-hidden="true" focusable="false"/>` {
		t.Fatalf("self-closing svg in a set: %s", got)
	}
}

func TestLabelledIconsStayVisibleToAssistiveTech(t *testing.T) {
	s := iconset.New(icons)
	for _, name := range []string{"titled", "labelled"} {
		got, err := s.Render(name, iconset.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "aria-hidden") || !strings.Contains(got, `focusable="false"`) {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestRenderErrors(t *testing.T) {
	s := iconset.New(icons)
	if _, err := s.Render("missing", iconset.Options{}); !errors.Is(err, iconset.ErrUnknownIcon) {
		t.Errorf("unknown icon: err = %v", err)
	}
	for _, name := range []string{"../check", "Check", "lucide/x", "", "a:b:c", `x"><script>`} {
		if _, err := s.Render(name, iconset.Options{}); !errors.Is(err, iconset.ErrUnknownIcon) || !strings.Contains(err.Error(), "must look like") {
			t.Errorf("%q: err = %v", name, err)
		}
	}
	if _, err := s.Render("not-svg", iconset.Options{}); err == nil || !strings.Contains(err.Error(), "want <svg>") {
		t.Errorf("non-svg root: err = %v", err)
	}
	if _, err := s.Render("check", iconset.Options{Size: -1}); err == nil {
		t.Error("negative size accepted")
	}
	if _, err := s.Render("check", iconset.Options{Stroke: -2}); err == nil {
		t.Error("negative stroke accepted")
	}
}

func TestIconUsesInstalledSet(t *testing.T) {
	iconset.Use(nil)
	if _, err := render(t, iconset.Icon("check", iconset.Options{})); !errors.Is(err, iconset.ErrNoSet) {
		t.Fatalf("no set: err = %v", err)
	}
	iconset.Use(iconset.New(icons))
	defer iconset.Use(nil)
	got, err := render(t, iconset.Icon("lucide:x", iconset.Options{Size: 12, Class: "c"}))
	if err != nil || !strings.Contains(got, `width="12" height="12" class="c"`) {
		t.Fatalf("got %s, %v", got, err)
	}
	if _, err := render(t, iconset.Icon("nope", iconset.Options{})); !errors.Is(err, iconset.ErrUnknownIcon) {
		t.Fatalf("unknown: err = %v", err)
	}
}

func TestSourceRendersGivenSVG(t *testing.T) {
	got, err := render(t, iconset.Source(`<svg viewBox="0 0 1 1" stroke-width="3"><path/></svg>`, iconset.Options{Size: 8, Stroke: 0.5}))
	if err != nil || got != `<svg viewBox="0 0 1 1" width="8" height="8" stroke-width="0.5" aria-hidden="true" focusable="false"><path/></svg>` {
		t.Fatalf("got %s, %v", got, err)
	}
}

type px string

func TestSizeAndStrokeConvertExpressionValues(t *testing.T) {
	for _, tc := range []struct {
		got, want int
	}{
		{iconset.Size(16), 16},
		{iconset.Size(int64(24)), 24},
		{iconset.Size(uint8(8)), 8},
		{iconset.Size(16.0), 16},
		{iconset.Size("16"), 16},
		{iconset.Size(px("12")), 12},
		{iconset.Size(""), 0},
		{iconset.Size("0"), 0},
		{iconset.Size(1.5), -1},
		{iconset.Size("16px"), -1},
		{iconset.Size(" 16"), -1},
		{iconset.Size("1.5"), -1},
		{iconset.Size(`16" onload="alert(1)`), -1},
	} {
		if tc.got != tc.want {
			t.Errorf("Size = %d, want %d", tc.got, tc.want)
		}
	}
	for _, tc := range []struct {
		got, want float64
	}{
		{iconset.Stroke(2), 2},
		{iconset.Stroke(float32(0.5)), 0.5},
		{iconset.Stroke(1.75), 1.75},
		{iconset.Stroke("1.75"), 1.75},
		{iconset.Stroke(".5"), 0.5},
		{iconset.Stroke("2"), 2},
		{iconset.Stroke(""), 0},
	} {
		if tc.got != tc.want {
			t.Errorf("Stroke = %v, want %v", tc.got, tc.want)
		}
	}
	for _, bad := range []string{"thick", "NaN", "Inf", "0x1p1", "1_0", "2px", `2" onclick="x`} {
		if f := iconset.Stroke(bad); !math.IsNaN(f) {
			t.Errorf("Stroke(%q) = %v, want NaN", bad, f)
		}
	}
}

func TestHostileSizeAndStrokeStringsFailTheRender(t *testing.T) {
	s := iconset.New(icons)
	for _, o := range []iconset.Options{
		{Size: iconset.Size(`16" onload="alert(1)`)},
		{Stroke: iconset.Stroke(`2" onclick="x`)},
		{Size: iconset.Size("-4")},
		{Stroke: iconset.Stroke("-1")},
	} {
		got, err := s.Render("check", o)
		if err == nil || got != "" {
			t.Errorf("%+v: got %q, %v", o, got, err)
		}
	}
	got, err := render(t, iconset.Source(`<svg viewBox="0 0 1 1"/>`, iconset.Options{Size: iconset.Size("16"), Stroke: iconset.Stroke("1.25")}))
	if err != nil || got != `<svg viewBox="0 0 1 1" width="16" height="16" stroke-width="1.25" aria-hidden="true" focusable="false"/>` {
		t.Fatalf("got %s, %v", got, err)
	}
}
