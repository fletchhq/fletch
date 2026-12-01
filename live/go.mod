module github.com/fletchhq/fletch/live

go 1.27

require (
	github.com/coder/websocket v1.8.15
	github.com/fletchhq/fletch/crest v0.0.0
)

replace github.com/fletchhq/fletch/crest => ../crest
