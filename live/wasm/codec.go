// Package wasm is the SDK for Tier 3 islands: Go code compiled with TinyGo
// that reads and writes signals through linear memory. It imports nothing
// outside the standard library, and nothing TinyGo cannot build well: no
// fmt, encoding/json, reflect, or regexp.
//
// Signal values cross the boundary in a fixed binary layout, little-endian
// with no padding:
//
//	bool      1 byte, 0 or 1
//	int32     4 bytes
//	float64   8 bytes
//	string    uint32 length, then the UTF-8 bytes
//	[]string  uint32 count, then each string
//
// A struct is its fields in declaration order. A Codec's Layout describes
// the same bytes to the JavaScript host: "s", "b", "i", "f", "S", or
// "name:k,name:k" for a struct. The same Codec runs on the server, so both
// sides share one layout.
package wasm

import (
	"errors"
	"math"
)

// ErrShort is the Decoder error for input that ends inside a value.
var ErrShort = errors.New("wasm: short input")

// Encoder appends values to a byte slice.
type Encoder struct{ b []byte }

// Bytes returns what was written.
func (e *Encoder) Bytes() []byte { return e.b }

func (e *Encoder) u32(v uint32) {
	e.b = append(e.b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}

// Bool writes v as one byte, 0 or 1.
func (e *Encoder) Bool(v bool) {
	if v {
		e.b = append(e.b, 1)
	} else {
		e.b = append(e.b, 0)
	}
}

// Int32 writes v as 4 little-endian bytes.
func (e *Encoder) Int32(v int32) { e.u32(uint32(v)) }

// Float64 writes v as 8 little-endian IEEE 754 bytes.
func (e *Encoder) Float64(v float64) {
	u := math.Float64bits(v)
	e.u32(uint32(u))
	e.u32(uint32(u >> 32))
}

func (e *Encoder) String(v string) {
	e.u32(uint32(len(v)))
	e.b = append(e.b, v...)
}

// Strings writes a uint32 count, then each string.
func (e *Encoder) Strings(v []string) {
	e.u32(uint32(len(v)))
	for _, s := range v {
		e.String(s)
	}
}

// Decoder reads values written by an Encoder. After the first failure every
// read returns the zero value and Err reports ErrShort.
type Decoder struct {
	b   []byte
	err error
}

// NewDecoder reads from b.
func NewDecoder(b []byte) *Decoder { return &Decoder{b: b} }

// Err is the first error a read hit.
func (d *Decoder) Err() error { return d.err }

// Len is the number of unread bytes.
func (d *Decoder) Len() int { return len(d.b) }

func (d *Decoder) take(n int) []byte {
	if d.err != nil || n < 0 || n > len(d.b) {
		d.err = ErrShort
		d.b = nil
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}

func (d *Decoder) u32() uint32 {
	p := d.take(4)
	if p == nil {
		return 0
	}
	return uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16 | uint32(p[3])<<24
}

// Bool reads a value written by Encoder.Bool.
func (d *Decoder) Bool() bool {
	p := d.take(1)
	return p != nil && p[0] != 0
}

// Int32 reads a value written by Encoder.Int32.
func (d *Decoder) Int32() int32 { return int32(d.u32()) }

// Float64 reads a value written by Encoder.Float64.
func (d *Decoder) Float64() float64 {
	lo := uint64(d.u32())
	hi := uint64(d.u32())
	return math.Float64frombits(lo | hi<<32)
}

func (d *Decoder) String() string {
	n := d.u32()
	if int64(n) > int64(len(d.b)) {
		d.err = ErrShort
		d.b = nil
		return ""
	}
	return string(d.take(int(n)))
}

// Strings reads a value written by Encoder.Strings.
func (d *Decoder) Strings() []string {
	n := d.u32()
	// Each string takes at least 4 bytes, so a count beyond that is corrupt.
	if int64(n)*4 > int64(len(d.b)) {
		d.err = ErrShort
		d.b = nil
		return nil
	}
	if n == 0 {
		return nil
	}
	out := make([]string, 0, n)
	for i := uint32(0); i < n; i++ {
		out = append(out, d.String())
	}
	return out
}

// Codec encodes and decodes values of T in the fixed layout. Layout is the
// description the JavaScript host uses; see the package comment.
type Codec[T any] struct {
	Layout string
	Encode func(*Encoder, T)
	Decode func(*Decoder) T
}

// Marshal returns v in c's layout.
func Marshal[T any](c Codec[T], v T) []byte {
	var e Encoder
	c.Encode(&e, v)
	return e.b
}

// Unmarshal reads a T from b. It fails when b is short or has bytes left.
func Unmarshal[T any](c Codec[T], b []byte) (T, error) {
	d := NewDecoder(b)
	v := c.Decode(d)
	if d.err == nil && len(d.b) != 0 {
		d.err = errors.New("wasm: trailing bytes")
	}
	return v, d.err
}

var codecs = map[any]any{}

// Register makes c the codec Signal[T] uses. Generated code calls it from
// init, so a type's codec is available wherever its package is imported.
func Register[T any](c Codec[T]) { codecs[(*T)(nil)] = c }

func codecOf[T any]() Codec[T] {
	c, ok := codecs[(*T)(nil)].(Codec[T])
	if !ok {
		panic("wasm: no codec registered for this signal type; generate one with fletch island gen")
	}
	return c
}

// The built-in codecs.
var (
	Bool = Codec[bool]{Layout: "b",
		Encode: func(e *Encoder, v bool) { e.Bool(v) },
		Decode: func(d *Decoder) bool { return d.Bool() }}
	Int32 = Codec[int32]{Layout: "i",
		Encode: func(e *Encoder, v int32) { e.Int32(v) },
		Decode: func(d *Decoder) int32 { return d.Int32() }}
	Float64 = Codec[float64]{Layout: "f",
		Encode: func(e *Encoder, v float64) { e.Float64(v) },
		Decode: func(d *Decoder) float64 { return d.Float64() }}
	String = Codec[string]{Layout: "s",
		Encode: func(e *Encoder, v string) { e.String(v) },
		Decode: func(d *Decoder) string { return d.String() }}
	Strings = Codec[[]string]{Layout: "S",
		Encode: func(e *Encoder, v []string) { e.Strings(v) },
		Decode: func(d *Decoder) []string { return d.Strings() }}
)

func init() {
	Register(Bool)
	Register(Int32)
	Register(Float64)
	Register(String)
	Register(Strings)
}
