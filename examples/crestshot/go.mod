module github.com/fletchhq/fletch/examples/crestshot

go 1.27

require (
	github.com/fletchhq/fletch/crest v0.3.0
	github.com/fletchhq/fletch/crest/tools v0.3.0
	github.com/watzon/goshot v0.8.1
)

require (
	github.com/alecthomas/chroma/v2 v2.14.0 // indirect
	github.com/disintegration/imaging v1.6.2 // indirect
	github.com/dlclark/regexp2 v1.11.4 // indirect
	github.com/fogleman/gg v1.3.0 // indirect
	github.com/go-text/typesetting v0.3.4 // indirect
	github.com/golang/freetype v0.0.0-20170609003504-e2365dfdc4a0 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/image v0.23.0 // indirect
	golang.org/x/text v0.21.0 // indirect
)

replace github.com/fletchhq/fletch/crest => ../../crest

replace github.com/fletchhq/fletch/crest/tools => ../../crest/tools
