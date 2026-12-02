package wasm

// signalState is a signal's value as bytes plus its handlers, with the
// codec hidden, so the registry needs no per-type storage.
type signalState struct {
	layout string
	// in decodes host bytes, stores the value, and runs the handlers.
	in func([]byte)
}

var signals = map[string]*signalState{}
var order []string

// SignalHandle is one named signal shared with the page. Values the page
// writes arrive through OnChange; Set sends a value to the page.
type SignalHandle[T any] struct {
	name     string
	codec    Codec[T]
	val      T
	handlers []func(T)
}

// Signal declares the signal name. T is a built-in type (bool, int32,
// float64, string, []string) or a type with a registered codec. Declare
// signals at package level, before Ready.
func Signal[T any](name string) *SignalHandle[T] {
	h := &SignalHandle[T]{name: name, codec: codecOf[T]()}
	if _, dup := signals[name]; dup {
		panic("wasm: signal declared twice: " + name)
	}
	signals[name] = &signalState{layout: h.codec.Layout, in: h.receive}
	order = append(order, name)
	return h
}

// Get is the latest value, from the page or from Set.
func (h *SignalHandle[T]) Get() T { return h.val }

// Set stores v and sends it to the page.
func (h *SignalHandle[T]) Set(v T) {
	h.val = v
	hostSet(h.name, Marshal(h.codec, v))
}

// OnChange runs fn each time the page writes the signal. fn also runs for
// the values the page holds when the island becomes ready.
func (h *SignalHandle[T]) OnChange(fn func(T)) { h.handlers = append(h.handlers, fn) }

func (h *SignalHandle[T]) receive(b []byte) {
	v, err := Unmarshal(h.codec, b)
	if err != nil {
		return
	}
	h.val = v
	for _, fn := range h.handlers {
		fn(v)
	}
}

// Ready tells the page the island's signals are declared and its handlers
// are set. The page answers with the current value of each signal.
func Ready() {
	for _, name := range order {
		hostDeclare(name, signals[name].layout)
	}
	hostReady()
}

// deliver hands the page's bytes for a signal to its handlers.
func deliver(name string, b []byte) {
	if s := signals[name]; s != nil {
		s.in(b)
	}
}
