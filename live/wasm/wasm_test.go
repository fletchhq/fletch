//go:build !tinygo

package wasm

import (
	"bytes"
	"slices"
	"testing"
)

type pt struct {
	Name string
	Tags []string
	On   bool
	N    int32
	F    float64
}

var ptCodec = Codec[pt]{
	Layout: "name:s,tags:S,on:b,n:i,f:f",
	Encode: func(e *Encoder, v pt) {
		e.String(v.Name)
		e.Strings(v.Tags)
		e.Bool(v.On)
		e.Int32(v.N)
		e.Float64(v.F)
	},
	Decode: func(d *Decoder) pt {
		return pt{Name: d.String(), Tags: d.Strings(), On: d.Bool(), N: d.Int32(), F: d.Float64()}
	},
}

func TestFixedLayoutBytes(t *testing.T) {
	got := Marshal(ptCodec, pt{Name: "ab", Tags: []string{"x"}, On: true, N: -2, F: 1})
	want := []byte{
		2, 0, 0, 0, 'a', 'b',
		1, 0, 0, 0, 1, 0, 0, 0, 'x',
		1,
		0xfe, 0xff, 0xff, 0xff,
		0, 0, 0, 0, 0, 0, 0xf0, 0x3f,
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("layout changed:\n got %v\nwant %v", got, want)
	}
	back, err := Unmarshal(ptCodec, got)
	if err != nil || back.Name != "ab" || !slices.Equal(back.Tags, []string{"x"}) || !back.On || back.N != -2 || back.F != 1 {
		t.Fatalf("round trip = %+v, %v", back, err)
	}
}

func TestDecodeRejectsBadInput(t *testing.T) {
	good := Marshal(ptCodec, pt{Name: "ab", Tags: []string{"x", "y"}})
	for n := range good {
		if _, err := Unmarshal(ptCodec, good[:n]); err == nil {
			t.Fatalf("a %d-byte prefix decoded", n)
		}
	}
	if _, err := Unmarshal(ptCodec, append(slices.Clone(good), 0)); err == nil {
		t.Fatal("trailing byte decoded")
	}
	huge := []byte{0xff, 0xff, 0xff, 0xff}
	if _, err := Unmarshal(String, huge); err == nil {
		t.Fatal("string longer than the input decoded")
	}
	if _, err := Unmarshal(Strings, huge); err == nil {
		t.Fatal("string count beyond the input decoded")
	}
}

func TestSignalsRoundTripThroughHost(t *testing.T) {
	Register(ptCodec)
	in := Signal[string]("in")
	out := Signal[pt]("out")
	in.OnChange(func(s string) { out.Set(pt{Name: s, On: len(s) > 0}) })
	Ready()

	if !StubIsReady() {
		t.Fatal("Ready did not reach the host")
	}
	if l := StubLayouts(); l["in"] != "s" || l["out"] != ptCodec.Layout {
		t.Fatalf("layouts = %v", l)
	}
	StubDeliver("in", Marshal(String, "hi"))
	if in.Get() != "hi" {
		t.Fatalf("Get = %q", in.Get())
	}
	sent := StubSent()
	if len(sent) != 1 || sent[0].Name != "out" {
		t.Fatalf("sent = %v", sent)
	}
	got, err := Unmarshal(ptCodec, sent[0].Value)
	if err != nil || got.Name != "hi" || !got.On {
		t.Fatalf("out = %+v, %v", got, err)
	}
	StubDeliver("in", []byte{1})
	StubDeliver("nope", nil)
	if in.Get() != "hi" || len(StubSent()) != 0 {
		t.Fatal("corrupt or unknown delivery changed state")
	}
}

func TestUnregisteredTypePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	Signal[struct{ X int }]("bad")
}
