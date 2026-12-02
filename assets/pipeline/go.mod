module github.com/fletchhq/fletch/assets/pipeline

go 1.27

require (
	github.com/andybalholm/brotli v1.3.0
	github.com/evanw/esbuild v0.28.2
	github.com/fletchhq/fletch/assets v0.0.0
)

require golang.org/x/sys v0.0.0-20220715151400-c0bba94af5f8 // indirect

replace github.com/fletchhq/fletch/assets => ../
