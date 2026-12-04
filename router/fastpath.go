package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Shared header values for the content types typed routes answer with.
// Assigning one skips Header.Set's allocation. net/http copies the handler's
// header map before writing it, and each slice has length and capacity 1,
// so an Add on the same key appends to a new array: nothing writes into
// these.
var (
	ctJSON = []string{"application/json"}
	ctText = []string{"text/plain; charset=utf-8"}
	ctHTML = []string{"text/html; charset=utf-8"}
)

const maxPooledBuffer = 64 << 10

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuffer() *bytes.Buffer { return bufPool.Get().(*bytes.Buffer) }

func putBuffer(b *bytes.Buffer) {
	if b.Cap() > maxPooledBuffer {
		return
	}
	b.Reset()
	bufPool.Put(b)
}

type jsonEncoder struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var jsonPool = sync.Pool{New: func() any {
	e := new(jsonEncoder)
	e.enc = json.NewEncoder(&e.buf)
	return e
}}

// encodeJSON encodes v as json.Marshal does, into a pooled buffer, and
// returns the bytes. The caller releases the encoder after writing them; it
// is nil when v was a compact json.RawMessage returned as is.
func encodeJSON(v any) (*jsonEncoder, []byte, error) {
	if raw, ok := v.(json.RawMessage); ok && rawIsCompact(raw) {
		return nil, raw, nil
	}
	e := jsonPool.Get().(*jsonEncoder)
	if err := e.enc.Encode(v); err != nil {
		e.release()
		return nil, nil, err
	}
	b := e.buf.Bytes()
	return e, b[:len(b)-1], nil
}

func (e *jsonEncoder) release() {
	if e == nil || e.buf.Cap() > maxPooledBuffer {
		return
	}
	e.buf.Reset()
	jsonPool.Put(e)
}

// rawIsCompact reports whether json.Marshal would return raw unchanged: it
// is valid JSON with no whitespace and none of the characters Marshal
// escapes for HTML (<, >, &, U+2028, U+2029). Such a value is written
// as is, without Marshal's validate-and-copy.
func rawIsCompact(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	for _, c := range raw {
		switch c {
		case ' ', '\t', '\n', '\r', '<', '>', '&', 0xE2:
			return false
		}
	}
	return json.Valid(raw)
}

var httpDate atomic.Pointer[dateValue]

type dateValue struct {
	unix int64
	val  []string
}

// HTTPDate returns the current time formatted for the Date header
// (http.TimeFormat), computed at most once per second for the whole process.
// The slice is shared: assign it to a header map, never write into it.
// net/http writes its own Date header without allocating, so this is for
// servers and adapters that do not.
func HTTPDate() []string {
	now := time.Now()
	sec := now.Unix()
	if d := httpDate.Load(); d != nil && d.unix == sec {
		return d.val
	}
	d := &dateValue{unix: sec, val: []string{now.UTC().Format(http.TimeFormat)}}
	httpDate.Store(d)
	return d.val
}
