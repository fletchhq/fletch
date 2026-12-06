module fletch.page/examples/taskflow

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.41.0
	fletch.page v0.5.0
	fletch.page/assets v0.5.0
	fletch.page/auth v0.5.0
	fletch.page/auth/oidc v0.5.0
	fletch.page/auth/redis v0.5.0
	fletch.page/cache v0.5.0
	fletch.page/cache/redis v0.5.0
	fletch.page/crest v0.5.0
	fletch.page/data v0.5.0
	fletch.page/data/sqlite v0.5.0
	fletch.page/images v0.5.0
	fletch.page/images/prewarm v0.5.0
	fletch.page/live v0.5.0
	fletch.page/live/wasm v0.5.0
	fletch.page/mail v0.5.0
	fletch.page/mail/postmark v0.5.0
	fletch.page/pubsub v0.5.0
	fletch.page/quiver v0.5.0
	fletch.page/quiver/sqlite v0.5.0
	fletch.page/router v0.5.0
	fletch.page/storage v0.5.0
	fletch.page/storage/s3 v0.5.0
	fletch.page/testkit v0.5.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	fletch.page/alpine v0.5.0 // indirect
	fletch.page/audit v0.5.0 // indirect
	fletch.page/ax v0.5.0 // indirect
	fletch.page/cli v0.5.0 // indirect
	fletch.page/config v0.5.0 // indirect
	fletch.page/crest/tools v0.5.0 // indirect
	fletch.page/data/postgres v0.5.0 // indirect
	fletch.page/httpengine v0.5.0 // indirect
	fletch.page/nock v0.5.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/redis/go-redis/v9 v9.24.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.64.0 // indirect
)

replace (
	fletch.page => ../..
	fletch.page/alpine => ../../alpine
	fletch.page/assets => ../../assets
	fletch.page/assets/pipeline => ../../assets/pipeline
	fletch.page/audit => ../../audit
	fletch.page/auth => ../../auth
	fletch.page/auth/oidc => ../../auth/oidc
	fletch.page/auth/redis => ../../auth/redis
	fletch.page/ax => ../../ax
	fletch.page/cache => ../../cache
	fletch.page/cache/redis => ../../cache/redis
	fletch.page/cli => ../../cli
	fletch.page/config => ../../config
	fletch.page/crest => ../../crest
	fletch.page/crest/tools => ../../crest/tools
	fletch.page/data => ../../data
	fletch.page/data/postgres => ../../data/postgres
	fletch.page/data/sqlite => ../../data/sqlite
	fletch.page/httpengine => ../../httpengine
	fletch.page/images => ../../images
	fletch.page/images/prewarm => ../../images/prewarm
	fletch.page/live => ../../live
	fletch.page/live/wasm => ../../live/wasm
	fletch.page/mail => ../../mail
	fletch.page/mail/postmark => ../../mail/postmark
	fletch.page/nock => ../../nock
	fletch.page/nock/postgres => ../../nock/postgres
	fletch.page/nock/sqlite => ../../nock/sqlite
	fletch.page/pubsub => ../../pubsub
	fletch.page/quiver => ../../quiver
	fletch.page/quiver/sqlite => ../../quiver/sqlite
	fletch.page/router => ../../router
	fletch.page/storage => ../../storage
	fletch.page/storage/s3 => ../../storage/s3
	fletch.page/testkit => ../../testkit
)
