package router

import (
	"context"
	"encoding/json"
	"errors"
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
