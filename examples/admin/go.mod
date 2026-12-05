module github.com/fletchhq/fletch/examples/admin

go 1.27

require (
	github.com/coder/websocket v1.8.15
	github.com/fletchhq/fletch v0.2.0
	github.com/fletchhq/fletch/admin v0.2.0
	github.com/fletchhq/fletch/auth v0.2.0
	github.com/fletchhq/fletch/auth/rbac v0.2.0
	github.com/fletchhq/fletch/crest v0.2.0
	github.com/fletchhq/fletch/images v0.2.0
	github.com/fletchhq/fletch/nock v0.2.0
	github.com/fletchhq/fletch/nock/sqlite v0.2.0
	github.com/fletchhq/fletch/pubsub v0.2.0
	github.com/fletchhq/fletch/quiver v0.2.0
	github.com/fletchhq/fletch/router v0.2.0
	github.com/fletchhq/fletch/storage v0.2.0
	github.com/fletchhq/fletch/storage/s3 v0.2.0
	github.com/fletchhq/fletch/testkit v0.0.0-00010101000000-000000000000
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/fletchhq/fletch/alpine v0.2.0 // indirect
	github.com/fletchhq/fletch/assets v0.2.0 // indirect
	github.com/fletchhq/fletch/audit v0.2.0 // indirect
	github.com/fletchhq/fletch/ax v0.2.0 // indirect
	github.com/fletchhq/fletch/cache v0.2.0 // indirect
	github.com/fletchhq/fletch/cli v0.2.0 // indirect
	github.com/fletchhq/fletch/config v0.2.0 // indirect
	github.com/fletchhq/fletch/data v0.2.0 // indirect
	github.com/fletchhq/fletch/data/postgres v0.2.0 // indirect
	github.com/fletchhq/fletch/data/sqlite v0.2.0 // indirect
	github.com/fletchhq/fletch/httpengine v0.2.0 // indirect
	github.com/fletchhq/fletch/live v0.2.0 // indirect
	github.com/fletchhq/fletch/mail v0.2.0 // indirect
	github.com/fletchhq/fletch/quiver/sqlite v0.2.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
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

replace github.com/fletchhq/fletch => ../..

replace github.com/fletchhq/fletch/admin => ../../admin

replace github.com/fletchhq/fletch/alpine => ../../alpine

replace github.com/fletchhq/fletch/assets => ../../assets

replace github.com/fletchhq/fletch/assets/pipeline => ../../assets/pipeline

replace github.com/fletchhq/fletch/audit => ../../audit

replace github.com/fletchhq/fletch/audit/postgres => ../../audit/postgres

replace github.com/fletchhq/fletch/auth => ../../auth

replace github.com/fletchhq/fletch/auth/apikey => ../../auth/apikey

replace github.com/fletchhq/fletch/auth/jwt => ../../auth/jwt

replace github.com/fletchhq/fletch/auth/oauth => ../../auth/oauth

replace github.com/fletchhq/fletch/auth/oidc => ../../auth/oidc

replace github.com/fletchhq/fletch/auth/rbac => ../../auth/rbac

replace github.com/fletchhq/fletch/auth/redis => ../../auth/redis

replace github.com/fletchhq/fletch/ax => ../../ax

replace github.com/fletchhq/fletch/bench => ../../bench

replace github.com/fletchhq/fletch/billing/stripe => ../../billing/stripe

replace github.com/fletchhq/fletch/cache => ../../cache

replace github.com/fletchhq/fletch/cache/postgres => ../../cache/postgres

replace github.com/fletchhq/fletch/cache/redis => ../../cache/redis

replace github.com/fletchhq/fletch/cli => ../../cli

replace github.com/fletchhq/fletch/config => ../../config

replace github.com/fletchhq/fletch/config/aws => ../../config/aws

replace github.com/fletchhq/fletch/crest => ../../crest

replace github.com/fletchhq/fletch/crest/tools => ../../crest/tools

replace github.com/fletchhq/fletch/data => ../../data

replace github.com/fletchhq/fletch/data/postgres => ../../data/postgres

replace github.com/fletchhq/fletch/data/sqlite => ../../data/sqlite

replace github.com/fletchhq/fletch/httpengine => ../../httpengine

replace github.com/fletchhq/fletch/images => ../../images

replace github.com/fletchhq/fletch/images/prewarm => ../../images/prewarm

replace github.com/fletchhq/fletch/images/vips => ../../images/vips

replace github.com/fletchhq/fletch/live => ../../live

replace github.com/fletchhq/fletch/live/wasm => ../../live/wasm

replace github.com/fletchhq/fletch/mail => ../../mail

replace github.com/fletchhq/fletch/mail/postmark => ../../mail/postmark

replace github.com/fletchhq/fletch/mail/resend => ../../mail/resend

replace github.com/fletchhq/fletch/mail/ses => ../../mail/ses

replace github.com/fletchhq/fletch/nock => ../../nock

replace github.com/fletchhq/fletch/nock/postgres => ../../nock/postgres

replace github.com/fletchhq/fletch/nock/sqlite => ../../nock/sqlite

replace github.com/fletchhq/fletch/obs => ../../obs

replace github.com/fletchhq/fletch/pdf => ../../pdf

replace github.com/fletchhq/fletch/pubsub => ../../pubsub

replace github.com/fletchhq/fletch/pubsub/nats => ../../pubsub/nats

replace github.com/fletchhq/fletch/pubsub/pgnotify => ../../pubsub/pgnotify

replace github.com/fletchhq/fletch/pubsub/postgres => ../../pubsub/postgres

replace github.com/fletchhq/fletch/pubsub/redis => ../../pubsub/redis

replace github.com/fletchhq/fletch/pubsub/sns => ../../pubsub/sns

replace github.com/fletchhq/fletch/quiver => ../../quiver

replace github.com/fletchhq/fletch/quiver/goqite => ../../quiver/goqite

replace github.com/fletchhq/fletch/quiver/postgres => ../../quiver/postgres

replace github.com/fletchhq/fletch/quiver/sqlite => ../../quiver/sqlite

replace github.com/fletchhq/fletch/quiver/sqs => ../../quiver/sqs

replace github.com/fletchhq/fletch/router => ../../router

replace github.com/fletchhq/fletch/router/ratelimit/postgres => ../../router/ratelimit/postgres

replace github.com/fletchhq/fletch/router/ratelimit/redis => ../../router/ratelimit/redis

replace github.com/fletchhq/fletch/storage => ../../storage

replace github.com/fletchhq/fletch/storage/blob => ../../storage/blob

replace github.com/fletchhq/fletch/storage/s3 => ../../storage/s3

replace github.com/fletchhq/fletch/storage/variants => ../../storage/variants

replace github.com/fletchhq/fletch/testkit => ../../testkit

replace github.com/fletchhq/fletch/ai/mcp => ../../../../../tmp/fletch-ai-phase2/ai/mcp
