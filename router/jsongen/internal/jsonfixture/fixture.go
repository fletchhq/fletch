// Package jsonfixture holds types marked for router/jsongen, whose
// generated AppendJSON the tests compare with encoding/json.
package jsonfixture

import (
	"fmt"
	"time"
)

type (
	// Level is a named string.
	Level string
	// Count is a named integer.
	Count int16
	// Ratio is a named float32.
	Ratio float32
	// Flag is a named bool.
	Flag bool
	// Blob is a named byte slice.
	Blob []byte
	// Raw is a named byte.
	Raw byte
	// Raws is a slice of a named byte, which encoding/json writes as
	// base64.
	Raws []Raw
)

// Stamp has its own MarshalJSON, so it is encoded by json.Marshal.
type Stamp struct{ S string }

// MarshalJSON writes the stamp with a prefix.
func (s Stamp) MarshalJSON() ([]byte, error) { return []byte(`"stamp:` + s.S + `"`), nil }

// Text has its own MarshalText.
type Text int

// MarshalText writes the number with a prefix.
func (t Text) MarshalText() ([]byte, error) { return fmt.Appendf(nil, "t<%d>", int(t)), nil }

// Zeroer decides its own zero.
type Zeroer struct{ N int }

// IsZero reports a negative N.
func (z Zeroer) IsZero() bool { return z.N < 0 }

// PtrZeroer decides its own zero on the pointer.
type PtrZeroer struct{ N int }

// IsZero reports N == 7.
func (z *PtrZeroer) IsZero() bool { return z.N == 7 }

// Inner is a marked struct used inside others.
//
//fletch:json
type Inner struct {
	A string `json:"a"`
	B *int   `json:"b,omitempty"`
}

type base struct {
	ID     int64 `json:"id"`
	Name   string
	Deep   string `json:"Deep"`
	Tag    string
	hidden int
}

// Mid is embedded by pointer.
type Mid struct {
	Deep string
	Name string `json:"name"`
	Tag  string
	MidN int `json:",omitempty"`
}

// Dup1 and Dup2 both have X at the same depth, so encoding/json drops it.
type Dup1 struct{ X, Y int }

// Dup2 is Dup1's twin.
type Dup2 struct {
	X int
	Z int `json:"Y"`
}

type twice struct{ T int }

// Twin1 and Twin2 embed the same struct, whose fields encoding/json then
// drops.
type Twin1 struct{ twice }

// Twin2 is Twin1's twin.
type Twin2 struct{ twice }

// Everything covers the kinds and options AppendJSON supports.
//
//fletch:json
type Everything struct {
	base
	*Mid
	Dup1
	Dup2
	Twin1
	Twin2

	S  string
	SE string `json:",omitempty"`
	SZ string `json:"sz,omitzero"`
	Q  string `json:"q,string"`

	I   int `json:"i"`
	I8  int8
	I16 int16
	I32 int32
	I64 int64 `json:",string"`
	U   uint
	U8  uint8
	U64 uint64 `json:"u64,omitempty"`
	UP  uintptr

	F32 float32
	F64 float64 `json:"f64,omitempty"`
	FQ  float64 `json:",string"`
	FZ  float32 `json:",omitzero"`

	B  bool
	BQ bool `json:",string"`
	BE bool `json:",omitempty"`

	P  *string
	PI *int `json:",string"`
	PP **int

	Bytes  []byte
	BytesE []byte `json:",omitempty"`
	BytesZ []byte `json:",omitzero"`
	Blob   Blob
	Raws   Raws

	Ints     []int
	Strs     []string `json:",omitempty"`
	StrsZ    []string `json:",omitzero"`
	Nested   [][]float64
	PtrSlice []*Inner

	In  Inner
	InP *Inner `json:",omitempty"`
	Ins []Inner

	Lvl Level
	Cnt Count `json:",omitempty"`
	R   Ratio
	Fl  Flag

	St  Stamp
	StP *Stamp
	Tx  Text
	TxE Text `json:",omitempty"`
	TxQ Text `json:",string"`

	M    map[string]int
	ME   map[string]int `json:",omitempty"`
	Any  any
	AnyE any `json:",omitempty"`
	AnyZ any `json:",omitzero"`
	Arr  [2]int
	ArrE [0]int `json:",omitempty"`
	Anon struct {
		X int `json:"x"`
	}

	Time  time.Time
	TimeZ time.Time     `json:",omitzero"`
	Dur   time.Duration `json:",omitempty"`

	Z  Zeroer    `json:",omitzero"`
	PZ PtrZeroer `json:",omitzero"`
	ZP *Zeroer   `json:",omitzero"`

	Iface fmt.Stringer `json:",omitempty"`

	Dash      int    `json:"-"`
	DashComma int    `json:"-,"`
	HTML      string `json:"<html>&"`
	Unicode   int    `json:"ünï"`

	unexported int
}

// World is a TechEmpower row.
//
//fletch:json
type World struct {
	ID           int32 `json:"id"`
	RandomNumber int32 `json:"randomNumber"`
}

// Worlds is a marked slice type.
//
//fletch:json
type Worlds []World

// Data is a marked byte slice type, which encodes as base64.
//
//fletch:json
type Data []byte

// Optional starts with an optional member, so later commas depend on it.
//
//fletch:json
type Optional struct {
	A string `json:"a,omitempty"`
	B int    `json:"b,omitempty"`
	C bool   `json:"c"`
}

// Empty has no members.
//
//fletch:json
type Empty struct {
	hidden int
}

var _ = Empty{}.hidden
var _ = base{}.hidden
var _ = Everything{}.unexported
