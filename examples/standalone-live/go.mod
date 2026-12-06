module example.com/standalone-live

go 1.27

require (
	fletch.page/crest v0.5.0
	fletch.page/live v0.5.0
)

require github.com/coder/websocket v1.8.15 // indirect

replace fletch.page/crest => ../../crest

replace fletch.page/live => ../../live
