//go:build tinygo

package wasm

import "unsafe"

// The JavaScript host (live/client) provides these imports and reads and
// writes the island's linear memory directly.

//go:wasmimport fletch declare
func declare(name *byte, nameLen uint32, layout *byte, layoutLen uint32)

//go:wasmimport fletch set
func set(name *byte, nameLen uint32, value *byte, valueLen uint32)

//go:wasmimport fletch ready
func ready()

func ptr(s string) *byte { return unsafe.StringData(s) }

func hostDeclare(name, layout string) {
	declare(ptr(name), uint32(len(name)), ptr(layout), uint32(len(layout)))
}

func hostSet(name string, b []byte) {
	set(ptr(name), uint32(len(name)), unsafe.SliceData(b), uint32(len(b)))
}

func hostReady() { ready() }

// pinned keeps buffers the host fills alive until it calls fletch_signal.
var pinned = map[*byte][]byte{}

// fletchAlloc gives the host n bytes of linear memory to write into.
//
//go:wasmexport fletch_alloc
func fletchAlloc(n uint32) *byte {
	b := make([]byte, n+1)
	p := &b[0]
	pinned[p] = b
	return p
}

// fletchSignal delivers a value the host wrote at p: the name, then the
// value, in one buffer from fletch_alloc.
//
//go:wasmexport fletch_signal
func fletchSignal(p *byte, nameLen, valueLen uint32) {
	b := pinned[p]
	delete(pinned, p)
	deliver(string(b[:nameLen]), b[nameLen:nameLen+valueLen])
}

// userMain is the island's main function. TinyGo builds wasm-unknown as a
// reactor that does not run main, so the host calls fletch_start instead.
//
//go:linkname userMain main.main
func userMain()

//go:wasmexport fletch_start
func fletchStart() { userMain() }
