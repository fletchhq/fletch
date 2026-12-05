package passkey

import (
	"bytes"
	"errors"
	"testing"
)

func TestCBORDecode(t *testing.T) {
	enc := cborEnc(cmap{{1, 2}, {-1, -300}, {"s", "text"}, {"b", []byte{9, 8}}, {"a", []any{int64(70000), true, nil}}})
	v, n, err := cborDecode(append(enc, 0xff))
	if err != nil || n != len(enc) {
		t.Fatalf("%v %d", err, n)
	}
	m := v.(cborMap)
	if i, _ := m.int(1); i != 2 {
		t.Fatal("1")
	}
	if i, _ := m.int(-1); i != -300 {
		t.Fatal("-1")
	}
	if s, _ := m.text("s"); s != "text" {
		t.Fatal("s")
	}
	if b, _ := m.bytes("b"); !bytes.Equal(b, []byte{9, 8}) {
		t.Fatal("b")
	}
	if a, _ := m.get("a"); len(a.([]any)) != 3 || a.([]any)[0] != int64(70000) || a.([]any)[1] != true {
		t.Fatalf("a %v", a)
	}
}

func TestCBORRejects(t *testing.T) {
	deep := bytes.Repeat([]byte{0x81}, cborMaxDepth+2)
	deep = append(deep, 0x00)
	for name, b := range map[string][]byte{
		"empty":           {},
		"truncated len":   {0x59, 0x01},
		"bytes past end":  {0x45, 1, 2},
		"huge array":      {0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"huge map":        {0xba, 0xff, 0xff, 0xff, 0xff},
		"indefinite":      {0x5f, 0x41, 0x00, 0xff},
		"tag":             {0xc0, 0x00},
		"float":           {0xf9, 0x3c, 0x00},
		"uint overflow":   {0x1b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"array key":       {0xa1, 0x80, 0x00},
		"duplicate key":   {0xa2, 0x01, 0x00, 0x01, 0x00},
		"too deep":        deep,
		"reserved info":   {0x1c},
		"map value short": {0xa1, 0x01},
		"f16 as false":    {0xf9, 0x00, 0x14},
		"f16 as true":     {0xf9, 0x00, 0x15},
		"f16 as null":     {0xf9, 0x00, 0x16},
		"f16 as undef":    {0xf9, 0x00, 0x17},
		"f32 as false":    {0xfa, 0x00, 0x00, 0x00, 0x14},
		"f32 as true":     {0xfa, 0x00, 0x00, 0x00, 0x15},
		"f32 as null":     {0xfa, 0x00, 0x00, 0x00, 0x16},
		"f32 as undef":    {0xfa, 0x00, 0x00, 0x00, 0x17},
		"f64 as false":    {0xfb, 0, 0, 0, 0, 0, 0, 0, 0x14},
		"f64 as true":     {0xfb, 0, 0, 0, 0, 0, 0, 0, 0x15},
		"f64 as null":     {0xfb, 0, 0, 0, 0, 0, 0, 0, 0x16},
		"f64 as undef":    {0xfb, 0, 0, 0, 0, 0, 0, 0, 0x17},
		"simple8 false":   {0xf8, 0x14},
		"simple8 true":    {0xf8, 0x15},
		"simple8 null":    {0xf8, 0x16},
		"simple8 undef":   {0xf8, 0x17},
	} {
		if _, _, err := cborDecode(b); !errors.Is(err, errCBOR) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func FuzzParseAuthData(f *testing.F) {
	a := &authenticator{alg: EdDSA, credID: []byte{1, 2, 3}, aaguid: make([]byte, 16)}
	f.Add(a.authData(ceremony{}, flagUP|flagUV, nil), false)
	key := cborEnc(cmap{{1, 1}, {3, -8}, {-1, 6}, {-2, make([]byte, 32)}})
	att := append(make([]byte, 16), 0, 3, 1, 2, 3)
	f.Add(a.authData(ceremony{}, flagUP|flagAT, append(att, key...)), true)
	f.Fuzz(func(t *testing.T, b []byte, attested bool) {
		_, _ = parseAuthData(b, attested)
		_, _, _ = cborDecode(b)
		_, _ = ParsePublicKey(b)
	})
}
