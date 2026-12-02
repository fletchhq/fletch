module github.com/fletchhq/fletch/images/prewarm

go 1.27

require (
	github.com/fletchhq/fletch/images v0.0.0
	github.com/fletchhq/fletch/quiver v0.0.0
)

require golang.org/x/image v0.48.0 // indirect

replace (
	github.com/fletchhq/fletch/images => ../
	github.com/fletchhq/fletch/quiver => ../../quiver
)
