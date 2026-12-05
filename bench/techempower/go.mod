module github.com/fletchhq/fletch/bench/techempower

go 1.27

replace (
	github.com/fletchhq/fletch/alpine => ../../alpine
	github.com/fletchhq/fletch/assets => ../../assets
	github.com/fletchhq/fletch/assets/pipeline => ../../assets/pipeline
	github.com/fletchhq/fletch/audit => ../../audit
	github.com/fletchhq/fletch/auth => ../../auth
	github.com/fletchhq/fletch/ax => ../../ax
	github.com/fletchhq/fletch/cache => ../../cache
	github.com/fletchhq/fletch/cli => ../../cli
	github.com/fletchhq/fletch/config => ../../config
	github.com/fletchhq/fletch/crest => ../../crest
	github.com/fletchhq/fletch/crest/tools => ../../crest/tools
	github.com/fletchhq/fletch/data => ../../data
	github.com/fletchhq/fletch/data/sqlite => ../../data/sqlite
	github.com/fletchhq/fletch/httpengine => ../../httpengine
	github.com/fletchhq/fletch/images => ../../images
	github.com/fletchhq/fletch/live => ../../live
	github.com/fletchhq/fletch/mail => ../../mail
	github.com/fletchhq/fletch/nock => ../../nock
	github.com/fletchhq/fletch/nock/postgres => ../../nock/postgres
	github.com/fletchhq/fletch/nock/sqlite => ../../nock/sqlite
	github.com/fletchhq/fletch/pubsub => ../../pubsub
	github.com/fletchhq/fletch/quiver => ../../quiver
	github.com/fletchhq/fletch/quiver/sqlite => ../../quiver/sqlite
	github.com/fletchhq/fletch/router => ../../router
	github.com/fletchhq/fletch/storage => ../../storage
	github.com/fletchhq/fletch/storage/s3 => ../../storage/s3
)

replace github.com/fletchhq/fletch => ../..

require (
	github.com/fletchhq/fletch v0.2.0
	github.com/fletchhq/fletch/cache v0.2.0
	github.com/fletchhq/fletch/crest v0.2.0
	github.com/fletchhq/fletch/httpengine v0.2.0
	github.com/fletchhq/fletch/nock v0.2.0
	github.com/fletchhq/fletch/nock/postgres v0.2.0
	github.com/fletchhq/fletch/router v0.2.0
	github.com/go-chi/chi/v5 v5.5.0
	github.com/go-www/silverlining v1.3.3
	github.com/jackc/pgx/v5 v5.13.0
	github.com/panjf2000/gnet/v2 v2.10.0
	github.com/valyala/fasthttp v1.81.0
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	github.com/fletchhq/fletch/alpine v0.2.0 // indirect
	github.com/fletchhq/fletch/assets v0.2.0 // indirect
	github.com/fletchhq/fletch/audit v0.2.0 // indirect
	github.com/fletchhq/fletch/auth v0.2.0 // indirect
	github.com/fletchhq/fletch/ax v0.2.0 // indirect
	github.com/fletchhq/fletch/cli v0.2.0 // indirect
	github.com/fletchhq/fletch/config v0.2.0 // indirect
	github.com/fletchhq/fletch/data v0.2.0 // indirect
	github.com/fletchhq/fletch/images v0.2.0 // indirect
	github.com/fletchhq/fletch/live v0.2.0 // indirect
	github.com/fletchhq/fletch/mail v0.2.0 // indirect
	github.com/fletchhq/fletch/pubsub v0.2.0 // indirect
	github.com/fletchhq/fletch/quiver v0.2.0 // indirect
	github.com/fletchhq/fletch/quiver/sqlite v0.2.0 // indirect
	github.com/fletchhq/fletch/storage v0.2.0 // indirect
	github.com/gobwas/httphead v0.1.0 // indirect
	github.com/gobwas/pool v0.2.1 // indirect
	github.com/gobwas/ws v1.3.1 // indirect
	github.com/goccy/go-json v0.10.3 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/libp2p/go-reuseport v0.4.0 // indirect
	github.com/molecule-man/go-brrr v1.3.1 // indirect
	github.com/panjf2000/ants/v2 v2.12.1 // indirect
	github.com/valyala/bytebufferpool v1.0.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.28.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/fletchhq/fletch/ai/mcp => ../../../../../tmp/fletch-ai-phase2/ai/mcp

replace github.com/go-www/silverlining => ./third_party/silverlining
