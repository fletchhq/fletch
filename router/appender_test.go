package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"testing"
)

type appendedRow struct {
	ID int `json:"id"`
}

func (r appendedRow) AppendJSON(dst []byte) []byte {
	return append(strconv.AppendInt(append(dst, `{"id":`...), int64(r.ID), 10), '}')
}

// tagged is wrong on purpose, so a test can tell which encoder ran.
type tagged struct{}

func (tagged) AppendJSON(dst []byte) []byte { return append(dst, `"appender"`...) }

type marshalsToo struct{ tagged }

func (marshalsToo) MarshalJSON() ([]byte, error) { return []byte(`"marshaler"`), nil }

type failing struct{}

func (failing) AppendJSON([]byte) []byte { panic(&json.UnsupportedValueError{Str: "NaN"}) }

func TestJSONUsesAppender(t *testing.T) {
	var reported error
	r := New(WithErrorReporter(func(_ context.Context, err error) { reported = err }))
	GetJSON(r, "", "/row", func(*Ctx, *bareIn) (appendedRow, error) { return appendedRow{ID: 7}, nil })
	GetJSON(r, "", "/tagged", func(*Ctx, *bareIn) (tagged, error) { return tagged{}, nil })
	GetJSON(r, "", "/marshaler", func(*Ctx, *bareIn) (marshalsToo, error) { return marshalsToo{}, nil })
	GetJSON(r, "", "/failing", func(*Ctx, *bareIn) (failing, error) { return failing{}, nil })

	for target, want := range map[string]string{
		"/row":       `{"id":7}`,
		"/tagged":    `"appender"`,
		"/marshaler": `"marshaler"`,
	} {
		x := newFake(http.MethodGet, target)
		if !r.ServeFast(x, nil) || x.body.String() != want || x.ctype != "application/json" {
			t.Errorf("%s: %q %q", target, x.body.String(), x.ctype)
		}
	}
	x := newFake(http.MethodGet, "/failing")
	r.ServeFast(x, nil)
	var uve *json.UnsupportedValueError
	if x.status != http.StatusInternalServerError || !errors.As(reported, &uve) {
		t.Fatalf("failing appender: status %d, reported %v", x.status, reported)
	}
}

func TestJSONAppenderRepanicsNonErrors(t *testing.T) {
	defer func() {
		if r := recover(); r != "boom" {
			t.Fatalf("recovered %v, want the appender's own panic", r)
		}
	}()
	_, _ = appendJSON(panicky{}, nil)
}

type panicky struct{}

func (panicky) AppendJSON([]byte) []byte { panic("boom") }

// appendFake is a fakeExchange that appends bodies in place, as
// httpengine.Context does.
type appendFake struct {
	*fakeExchange
	appended int
	pending  [2]any
}

func (f *appendFake) StartBody(status int, ctype string) []byte {
	f.pending = [2]any{status, ctype}
	return f.body.Bytes()
}

func (f *appendFake) EndBody(b []byte) {
	f.appended++
	f.status, f.ctype = f.pending[0].(int), f.pending[1].(string)
	f.body.Reset()
	f.body.Write(b)
}

func (f *appendFake) AbortBody() { f.pending = [2]any{} }

type failingPage struct{}

func (failingPage) Render(_ context.Context, w io.Writer) error {
	_, _ = io.WriteString(w, "half a page")
	return errors.New("render failed")
}

func TestResponsesAppendInPlace(t *testing.T) {
	r := New()
	GetText(r, "", "/text", func(*Ctx, *bareIn) (string, error) { return "hi", nil })
	GetJSON(r, "", "/json", func(*Ctx, *bareIn) (map[string]int, error) { return map[string]int{"a": 1}, nil })
	GetJSON(r, "", "/row", func(*Ctx, *bareIn) (appendedRow, error) { return appendedRow{ID: 2}, nil })
	GetJSON(r, "", "/bad", func(*Ctx, *bareIn) (float64, error) { return math.NaN(), nil })
	GetHTML(r, "", "/page", func(*Ctx, *bareIn) (Renderer, error) {
		return RenderFunc(func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "<p>ok</p>"); return err }), nil
	})
	GetHTML(r, "", "/badpage", func(*Ctx, *bareIn) (Renderer, error) { return failingPage{}, nil })

	for target, want := range map[string]string{
		"/text":    "200 text/plain; charset=utf-8 hi",
		"/json":    `200 application/json {"a":1}`,
		"/row":     `200 application/json {"id":2}`,
		"/bad":     `500 application/json {"error":"internal server error"}`,
		"/page":    "200 text/html; charset=utf-8 <p>ok</p>",
		"/badpage": `500 application/json {"error":"internal server error"}`,
	} {
		x := &appendFake{fakeExchange: newFake(http.MethodGet, target)}
		if !r.ServeFast(x, nil) {
			t.Fatalf("%s not served", target)
		}
		if got := fmt.Sprintf("%d %s %s", x.status, x.ctype, x.body.String()); got != want || x.appended != 1 {
			t.Errorf("%s: %q after %d appends, want %q", target, got, x.appended, want)
		}
	}
}
