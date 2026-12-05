module example.com/standalone-live

go 1.27

require (
	github.com/fletchhq/fletch/crest v0.3.0
	github.com/fletchhq/fletch/live v0.3.0
)

require github.com/coder/websocket v1.8.15 // indirect

replace github.com/fletchhq/fletch/crest => ../../crest

replace github.com/fletchhq/fletch/live => ../../live
