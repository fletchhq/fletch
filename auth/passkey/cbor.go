package passkey

import (
	"encoding/binary"
	"errors"
	"math"
)

// The subset of CBOR (RFC 8949) that WebAuthn uses: definite-length
// integers, byte and text strings, arrays, maps with integer or text keys,
// and the simple values. Tags, indefinite lengths, and floats are rejected;
// CTAP2 canonical encoding never produces them for the structures read here.

var errCBOR = errors.New("malformed CBOR")

const cborMaxDepth = 16

type cborPair struct {
	key any // int64 or string
	val any
}

// cborMap keeps entries in encoded order.
type cborMap []cborPair

func (m cborMap) get(key any) (any, bool) {
	if i, ok := key.(int); ok {
		key = int64(i)
	}
	for _, p := range m {
		if p.key == key {
			return p.val, true
		}
	}
	return nil, false
}

func (m cborMap) bytes(key any) ([]byte, bool) {
	v, _ := m.get(key)
	b, ok := v.([]byte)
	return b, ok
}

func (m cborMap) int(key any) (int64, bool) {
	v, _ := m.get(key)
	i, ok := v.(int64)
	return i, ok
}

func (m cborMap) text(key any) (string, bool) {
	v, _ := m.get(key)
	s, ok := v.(string)
	return s, ok
}

// cborDecode decodes one item from the start of b and returns it with the
// number of bytes it took.
func cborDecode(b []byte) (any, int, error) {
	d := cborDecoder{b: b}
	v, err := d.item(0)
	return v, d.off, err
}

type cborDecoder struct {
	b   []byte
	off int
}

func (d *cborDecoder) head() (major byte, arg uint64, err error) {
	if d.off >= len(d.b) {
		return 0, 0, errCBOR
	}
	ib := d.b[d.off]
	d.off++
	major, info := ib>>5, ib&0x1f
	var n int
	switch {
	case info < 24:
		return major, uint64(info), nil
	case info == 24:
		n = 1
	case info == 25:
		n = 2
	case info == 26:
		n = 4
	case info == 27:
		n = 8
	default:
		return 0, 0, errCBOR
	}
	if len(d.b)-d.off < n {
		return 0, 0, errCBOR
	}
	var buf [8]byte
	copy(buf[8-n:], d.b[d.off:d.off+n])
	d.off += n
	return major, binary.BigEndian.Uint64(buf[:]), nil
}

func (d *cborDecoder) item(depth int) (any, error) {
	if depth > cborMaxDepth {
		return nil, errCBOR
	}
	start := d.off
	major, arg, err := d.head()
	if err != nil {
		return nil, err
	}
	switch major {
	case 0:
		if arg > math.MaxInt64 {
			return nil, errCBOR
		}
		return int64(arg), nil
	case 1:
		if arg > math.MaxInt64 {
			return nil, errCBOR
		}
		return -1 - int64(arg), nil
	case 2, 3:
		if arg > uint64(len(d.b)-d.off) {
			return nil, errCBOR
		}
		s := d.b[d.off : d.off+int(arg)]
		d.off += int(arg)
		if major == 3 {
			return string(s), nil
		}
		return append([]byte(nil), s...), nil
	case 4:
		if arg > uint64(len(d.b)-d.off) {
			return nil, errCBOR
		}
		arr := make([]any, 0, arg)
		for range arg {
			v, err := d.item(depth + 1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	case 5:
		if arg > uint64(len(d.b)-d.off)/2 {
			return nil, errCBOR
		}
		m := make(cborMap, 0, arg)
		for range arg {
			k, err := d.item(depth + 1)
			if err != nil {
				return nil, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, errCBOR
			}
			if _, dup := m.get(k); dup {
				return nil, errCBOR
			}
			v, err := d.item(depth + 1)
			if err != nil {
				return nil, err
			}
			m = append(m, cborPair{k, v})
		}
		return m, nil
	case 7:
		if d.b[start]&0x1f >= 24 {
			return nil, errCBOR
		}
		switch arg {
		case 20:
			return false, nil
		case 21:
			return true, nil
		case 22, 23:
			return nil, nil
		}
	}
	return nil, errCBOR
}
