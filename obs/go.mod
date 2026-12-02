module github.com/fletchhq/fletch/obs

go 1.27

require (
	github.com/coder/websocket v1.8.15
	github.com/fletchhq/fletch/crest v0.0.0
	github.com/fletchhq/fletch/data v0.0.0
	github.com/fletchhq/fletch/live v0.0.0
	github.com/fletchhq/fletch/quiver v0.0.0
	github.com/fletchhq/fletch/router v0.0.0
	go.opentelemetry.io/otel v1.47.0
	go.opentelemetry.io/otel/sdk v1.47.0
	go.opentelemetry.io/otel/trace v1.47.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
)

replace (
	github.com/fletchhq/fletch/crest => ../crest
	github.com/fletchhq/fletch/data => ../data
	github.com/fletchhq/fletch/live => ../live
	github.com/fletchhq/fletch/quiver => ../quiver
	github.com/fletchhq/fletch/router => ../router
)
