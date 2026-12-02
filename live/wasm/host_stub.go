//go:build !tinygo

package wasm

// On builds without TinyGo the host is in memory, so island code and the
// codecs run and test as ordinary Go.

// Message is one value an island sent to its host.
type Message struct {
	Name  string
	Value []byte
}

var (
	declared = map[string]string{}
	sent     []Message
	isReady  bool
)

func hostDeclare(name, layout string) { declared[name] = layout }
func hostSet(name string, b []byte)   { sent = append(sent, Message{name, append([]byte(nil), b...)}) }
func hostReady()                      { isReady = true }

// StubDeliver plays the page writing a signal.
func StubDeliver(name string, b []byte) { deliver(name, b) }

// StubSent returns the messages sent so far and clears them.
func StubSent() []Message {
	out := sent
	sent = nil
	return out
}

// StubLayouts returns the layout of each signal passed to the host by Ready.
func StubLayouts() map[string]string {
	out := make(map[string]string, len(declared))
	for k, v := range declared {
		out[k] = v
	}
	return out
}

// StubIsReady reports whether Ready ran.
func StubIsReady() bool { return isReady }
