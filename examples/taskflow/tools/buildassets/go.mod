module github.com/fletchhq/fletch/examples/taskflow/tools/buildassets

go 1.27

require (
	github.com/fletchhq/fletch/assets v0.2.0
	github.com/fletchhq/fletch/assets/pipeline v0.2.0
)

require (
	github.com/andybalholm/brotli v1.3.0 // indirect
	github.com/evanw/esbuild v0.28.2 // indirect
	golang.org/x/sys v0.0.0-20220715151400-c0bba94af5f8 // indirect
)

replace (
	github.com/fletchhq/fletch/assets => ../../../../assets
	github.com/fletchhq/fletch/assets/pipeline => ../../../../assets/pipeline
)
