module fletch.page/bench/techempower

go 1.27

replace (
	fletch.page/alpine => ../../alpine
	fletch.page/assets => ../../assets
	fletch.page/assets/pipeline => ../../assets/pipeline
	fletch.page/audit => ../../audit
	fletch.page/auth => ../../auth
	fletch.page/ax => ../../ax
	fletch.page/cache => ../../cache
	fletch.page/cli => ../../cli
	fletch.page/config => ../../config
	fletch.page/crest => ../../crest
	fletch.page/crest/tools => ../../crest/tools
	fletch.page/data => ../../data
	fletch.page/data/sqlite => ../../data/sqlite
	fletch.page/httpengine => ../../httpengine
	fletch.page/images => ../../images
	fletch.page/live => ../../live
	fletch.page/mail => ../../mail
	fletch.page/nock => ../../nock
	fletch.page/nock/postgres => ../../nock/postgres
	fletch.page/nock/sqlite => ../../nock/sqlite
	fletch.page/pubsub => ../../pubsub
	fletch.page/quiver => ../../quiver
	fletch.page/quiver/sqlite => ../../quiver/sqlite
	fletch.page/router => ../../router
	fletch.page/storage => ../../storage
	fletch.page/storage/s3 => ../../storage/s3
)

replace fletch.page => ../..

require (
	fletch.page v0.5.0
	fletch.page/cache v0.5.0
	fletch.page/crest v0.5.0
	fletch.page/httpengine v0.5.0
	fletch.page/nock v0.5.0
	fletch.page/nock/postgres v0.5.0
	fletch.page/router v0.5.0
	github.com/go-chi/chi/v5 v5.5.0
	github.com/go-www/silverlining v1.3.3
	github.com/jackc/pgx/v5 v5.13.0
	github.com/panjf2000/gnet/v2 v2.10.0
	github.com/valyala/fasthttp v1.81.0
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	fletch.page/alpine v0.5.0 // indirect
	fletch.page/assets v0.5.0 // indirect
	fletch.page/audit v0.5.0 // indirect
	fletch.page/auth v0.5.0 // indirect
	fletch.page/ax v0.5.0 // indirect
	fletch.page/cli v0.5.0 // indirect
	fletch.page/config v0.5.0 // indirect
	fletch.page/data v0.5.0 // indirect
	fletch.page/images v0.5.0 // indirect
	fletch.page/live v0.5.0 // indirect
	fletch.page/mail v0.5.0 // indirect
	fletch.page/pubsub v0.5.0 // indirect
	fletch.page/quiver v0.5.0 // indirect
	fletch.page/quiver/sqlite v0.5.0 // indirect
	fletch.page/storage v0.5.0 // indirect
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

replace github.com/go-www/silverlining => ./third_party/silverlining
