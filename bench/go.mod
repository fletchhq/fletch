module github.com/fletchhq/fletch/bench

go 1.27

require (
	github.com/fletchhq/fletch/crest v0.1.0
	github.com/fletchhq/fletch/crest/tools v0.1.0
	github.com/fletchhq/fletch/live v0.1.0
	github.com/fletchhq/fletch/router v0.1.0
)

require github.com/coder/websocket v1.8.15 // indirect

replace (
	github.com/fletchhq/fletch/crest => ../crest
	github.com/fletchhq/fletch/crest/tools => ../crest/tools
	github.com/fletchhq/fletch/live => ../live
	github.com/fletchhq/fletch/router => ../router
)
