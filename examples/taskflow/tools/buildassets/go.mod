module fletch.page/examples/taskflow/tools/buildassets

go 1.27

require (
	fletch.page/assets v0.5.0
	fletch.page/assets/pipeline v0.5.0
)

require (
	github.com/andybalholm/brotli v1.3.0 // indirect
	github.com/evanw/esbuild v0.28.2 // indirect
	golang.org/x/sys v0.0.0-20220715151400-c0bba94af5f8 // indirect
)

replace (
	fletch.page/assets => ../../../../assets
	fletch.page/assets/pipeline => ../../../../assets/pipeline
)
