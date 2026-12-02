module github.com/fletchhq/fletch/images/prewarm

go 1.27

require (
	github.com/fletchhq/fletch/images v0.0.0
	github.com/fletchhq/fletch/quiver v0.0.0
)

replace (
	github.com/fletchhq/fletch/images => ../
	github.com/fletchhq/fletch/quiver => ../../quiver
)
