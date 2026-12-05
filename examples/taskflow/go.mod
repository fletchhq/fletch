module github.com/fletchhq/fletch/examples/taskflow

go 1.27

require (
	github.com/alicebob/miniredis/v2 v2.41.0
	github.com/fletchhq/fletch v0.2.0
	github.com/fletchhq/fletch/assets v0.2.0
	github.com/fletchhq/fletch/auth v0.2.0
	github.com/fletchhq/fletch/auth/oidc v0.2.0
	github.com/fletchhq/fletch/auth/redis v0.2.0
	github.com/fletchhq/fletch/cache v0.2.0
	github.com/fletchhq/fletch/cache/redis v0.2.0
	github.com/fletchhq/fletch/crest v0.2.0
	github.com/fletchhq/fletch/data v0.2.0
	github.com/fletchhq/fletch/data/sqlite v0.2.0
	github.com/fletchhq/fletch/images v0.2.0
	github.com/fletchhq/fletch/images/prewarm v0.2.0
	github.com/fletchhq/fletch/live v0.2.0
	github.com/fletchhq/fletch/live/wasm v0.2.0
	github.com/fletchhq/fletch/mail v0.2.0
	github.com/fletchhq/fletch/mail/postmark v0.2.0
	github.com/fletchhq/fletch/pubsub v0.2.0
	github.com/fletchhq/fletch/quiver v0.2.0
	github.com/fletchhq/fletch/quiver/sqlite v0.2.0
	github.com/fletchhq/fletch/router v0.2.0
	github.com/fletchhq/fletch/storage v0.2.0
	github.com/fletchhq/fletch/storage/s3 v0.2.0
	github.com/fletchhq/fletch/testkit v0.2.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/fletchhq/fletch/alpine v0.2.0 // indirect
	github.com/fletchhq/fletch/audit v0.2.0 // indirect
	github.com/fletchhq/fletch/ax v0.2.0 // indirect
	github.com/fletchhq/fletch/cli v0.2.0 // indirect
	github.com/fletchhq/fletch/config v0.2.0 // indirect
	github.com/fletchhq/fletch/crest/tools v0.2.0 // indirect
	github.com/fletchhq/fletch/data/postgres v0.2.0 // indirect
	github.com/fletchhq/fletch/httpengine v0.2.0 // indirect
	github.com/fletchhq/fletch/nock v0.2.0 // indirect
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
	github.com/fletchhq/fletch => ../..
	github.com/fletchhq/fletch/alpine => ../../alpine
	github.com/fletchhq/fletch/assets => ../../assets
	github.com/fletchhq/fletch/assets/pipeline => ../../assets/pipeline
	github.com/fletchhq/fletch/audit => ../../audit
	github.com/fletchhq/fletch/auth => ../../auth
	github.com/fletchhq/fletch/auth/oidc => ../../auth/oidc
	github.com/fletchhq/fletch/auth/redis => ../../auth/redis
	github.com/fletchhq/fletch/ax => ../../ax
	github.com/fletchhq/fletch/cache => ../../cache
	github.com/fletchhq/fletch/cache/redis => ../../cache/redis
	github.com/fletchhq/fletch/cli => ../../cli
	github.com/fletchhq/fletch/config => ../../config
	github.com/fletchhq/fletch/crest => ../../crest
	github.com/fletchhq/fletch/crest/tools => ../../crest/tools
	github.com/fletchhq/fletch/data => ../../data
	github.com/fletchhq/fletch/data/postgres => ../../data/postgres
	github.com/fletchhq/fletch/data/sqlite => ../../data/sqlite
	github.com/fletchhq/fletch/httpengine => ../../httpengine
	github.com/fletchhq/fletch/images => ../../images
	github.com/fletchhq/fletch/images/prewarm => ../../images/prewarm
	github.com/fletchhq/fletch/live => ../../live
	github.com/fletchhq/fletch/live/wasm => ../../live/wasm
	github.com/fletchhq/fletch/mail => ../../mail
	github.com/fletchhq/fletch/mail/postmark => ../../mail/postmark
	github.com/fletchhq/fletch/nock => ../../nock
	github.com/fletchhq/fletch/nock/postgres => ../../nock/postgres
	github.com/fletchhq/fletch/nock/sqlite => ../../nock/sqlite
	github.com/fletchhq/fletch/pubsub => ../../pubsub
	github.com/fletchhq/fletch/quiver => ../../quiver
	github.com/fletchhq/fletch/quiver/sqlite => ../../quiver/sqlite
	github.com/fletchhq/fletch/router => ../../router
	github.com/fletchhq/fletch/storage => ../../storage
	github.com/fletchhq/fletch/storage/s3 => ../../storage/s3
	github.com/fletchhq/fletch/testkit => ../../testkit
)

replace github.com/fletchhq/fletch/ai/mcp => ../../../../../tmp/fletch-ai-phase2/ai/mcp
