// Command quickparse is the Tier 3 island behind the quick-add input: it
// reads the $draft signal and writes the parsed task to $preview, running
// the same quick.Parse as the server. TinyGo builds it with
// `fletch island build quickparse`; plain Go builds and tests it too, with
// the in-memory host of live/wasm.
package main

import (
	"github.com/fletchhq/fletch/examples/taskflow/app/quick"
	_ "github.com/fletchhq/fletch/examples/taskflow/islands/quickparse/wire"
	"github.com/fletchhq/fletch/live/wasm"
)

var (
	draft   = wasm.Signal[string]("draft")
	preview = wasm.Signal[quick.Task]("preview")
)

func main() {
	draft.OnChange(func(line string) { preview.Set(quick.Parse(line)) })
	wasm.Ready()
}
