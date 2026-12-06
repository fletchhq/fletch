module fletch.page/bench

go 1.27

require (
	fletch.page/crest v0.5.0
	fletch.page/crest/tools v0.5.0
	fletch.page/live v0.5.0
	fletch.page/router v0.5.0
)

require github.com/coder/websocket v1.8.15 // indirect

replace (
	fletch.page/crest => ../crest
	fletch.page/crest/tools => ../crest/tools
	fletch.page/live => ../live
	fletch.page/router => ../router
)
