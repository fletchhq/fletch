package jsonfixture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

type appender interface{ AppendJSON([]byte) []byte }

// same checks that v.AppendJSON appends exactly what json.Marshal returns,
// or panics where Marshal fails.
func same(t *testing.T, v appender) {
	t.Helper()
	want, werr := json.Marshal(v)
	prefix := []byte("prefix")
	got, gerr := appendJSON(v, prefix)
	switch {
	case werr != nil && gerr == nil:
		t.Fatalf("%T: Marshal failed (%v), AppendJSON wrote %s", v, werr, got)
	case werr == nil && gerr != nil:
		t.Fatalf("%T: AppendJSON panicked (%v), Marshal wrote %s", v, gerr, want)
	case werr == nil && !bytes.Equal(got, append(prefix, want...)):
		t.Fatalf("%T:\n got %s\nwant %s%s", v, got, prefix, want)
	}
}

func appendJSON(v appender, dst []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = errors.New(fmt.Sprint(r))
			}
		}
	}()
	return v.AppendJSON(dst), nil
}

func intp(n int) *int { return &n }

func strp(s string) *string { return &s }

func everything(s string, n int64, u uint64, f float64, b bool, data []byte) Everything {
	pi := intp(int(n))
	e := Everything{
		base: base{ID: n, Name: s, Deep: s + "d", Tag: s},
		Dup1: Dup1{X: int(n), Y: 2}, Dup2: Dup2{X: 3, Z: 4},
		S: s, SE: s, SZ: s, Q: s,
		I: int(n), I8: int8(n), I16: int16(n), I32: int32(n), I64: n,
		U: uint(u), U8: uint8(u), U64: u, UP: uintptr(u),
		F32: float32(f), F64: f, FQ: f, FZ: float32(f),
		B: b, BQ: !b, BE: b,
		P: strp(s), PI: pi, PP: &pi,
		Bytes: data, BytesE: data, BytesZ: data, Blob: data, Raws: Raws{1, 2, Raw(u)},
		Ints: []int{int(n), 0, -1}, Strs: []string{s, "<&>"}, StrsZ: []string{},
		Nested:   [][]float64{{f, 1.5}, nil, {}},
		PtrSlice: []*Inner{{A: s}, nil, {A: "x", B: intp(4)}},
		In:       Inner{A: s, B: pi}, InP: &Inner{A: s}, Ins: []Inner{{A: s}},
		Lvl: Level(s), Cnt: Count(n), R: Ratio(f), Fl: Flag(b),
		St: Stamp{s}, StP: &Stamp{"p"}, Tx: Text(n), TxE: Text(n), TxQ: Text(n),
		M: map[string]int{s: 1, "b": 2}, ME: map[string]int{}, Any: s, AnyE: 0, AnyZ: nil,
		Arr:  [2]int{int(n), 1},
		Time: time.Unix(n%1e9, 0).UTC(), TimeZ: time.Time{}, Dur: time.Duration(n),
		Z: Zeroer{N: int(n)}, PZ: PtrZeroer{N: int(n)}, ZP: &Zeroer{N: int(n)},
		Dash: 1, DashComma: 2, HTML: s, Unicode: 5,
	}
	e.Anon.X = int(n)
	if b {
		e.Mid = &Mid{Deep: s, Name: s, Tag: s, MidN: int(n)}
		e.Iface = time.Duration(n)
	}
	return e
}

func TestAppendJSONMatchesMarshal(t *testing.T) {
	same(t, Everything{})
	same(t, Inner{})
	same(t, Empty{})
	same(t, Optional{})
	same(t, Optional{B: 1})
	same(t, Optional{A: "a", C: true})
	same(t, Worlds(nil))
	same(t, Worlds{})
	same(t, Worlds{{1, 2}, {3, -4}})
	same(t, Data(nil))
	same(t, Data{})
	same(t, Data("hello, world"))
	strs := []string{
		"", "plain", `quote " backslash \ slash /`, "<script>&amp;</script>",
		"\x00\x01\x1f\b\f\n\r\t\x7f", "ünïcødé ✓ 🚀", "\u2028\u2029", "bad \xff\xfe utf8", "\xed\xa0\x80",
		"Hello, World!", strings.Repeat("x", 300),
	}
	floats := []float64{0, math.Copysign(0, -1), 1, -1.5, 1e-7, 1e20, 1e21, 123456789.125, 3.4e38, 5e-324, math.MaxFloat64, 0.1, 1e-6, 2.5e-7}
	for i, s := range strs {
		for j, f := range floats {
			n := int64(i*1000003 - j*7919)
			same(t, everything(s, n, uint64(n)*31, f, (i+j)%2 == 0, []byte(s)))
		}
	}
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		same(t, Everything{F64: f})
		same(t, Everything{FZ: float32(f)})
	}
	same(t, Everything{PZ: PtrZeroer{N: 7}, Z: Zeroer{N: -1}, ZP: &Zeroer{N: -1}})
	same(t, Everything{Any: make(chan int)})
}

func FuzzAppendJSON(f *testing.F) {
	f.Add("Hello, World!", int64(1), uint64(2), 1.5, true, []byte("x"))
	f.Add("<\u2028\xff>", int64(-7), uint64(1<<63), 1e21, false, []byte(nil))
	f.Add("", int64(0), uint64(0), math.Copysign(0, -1), true, []byte{})
	f.Fuzz(func(t *testing.T, s string, n int64, u uint64, fl float64, b bool, data []byte) {
		same(t, everything(s, n, u, fl, b, data))
		same(t, Worlds{{int32(n), int32(u)}})
		same(t, Optional{A: s, B: int(n), C: b})
		same(t, Data(data))
	})
}
