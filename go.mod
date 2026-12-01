module github.com/fletchhq/fletch

go 1.27

require (
	github.com/fletchhq/fletch/assets v0.0.0
	github.com/fletchhq/fletch/ax v0.0.0
	github.com/fletchhq/fletch/crest v0.0.0
	github.com/fletchhq/fletch/crest/tools v0.0.0
	github.com/fletchhq/fletch/images v0.0.0
	github.com/fletchhq/fletch/live v0.0.0
	github.com/fletchhq/fletch/router v0.0.0
)

require github.com/coder/websocket v1.8.15 // indirect

replace (
	github.com/fletchhq/fletch/assets => ./assets
	github.com/fletchhq/fletch/assets/pipeline => ./assets/pipeline
	github.com/fletchhq/fletch/ax => ./ax
	github.com/fletchhq/fletch/crest => ./crest
	github.com/fletchhq/fletch/crest/tools => ./crest/tools
	github.com/fletchhq/fletch/images => ./images
	github.com/fletchhq/fletch/live => ./live
	github.com/fletchhq/fletch/router => ./router
)
