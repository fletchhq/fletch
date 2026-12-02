# TaskFlow

A small task board that uses every part of Fletch: typed JSON routes, a Live
board page written in Crest, pub/sub between tabs, a daily digest job, image
presets, built assets, and the testkit. It is a standalone module that points
at the repository's modules with `replace` directives, and it builds with
`CGO_ENABLED=0` and no Node on `PATH`.

## Run it

```sh
TASKFLOW_DEV=1 TASKFLOW_SEED=1 go run ./cmd/taskflow
```

Open <http://localhost:8080/dev/login/1> to sign in as the demo user `ada` and
land on the board. `TASKFLOW_DEV` adds that login route and is for local use
only; without it, your own sign-in code creates the sessions. The other
settings are listed at the top of `cmd/taskflow/main.go`.

`go run ./cmd/taskflow --fletch-inspect` prints what the app is made of:
subsystems, assets, image presets, Crest elements, and routes.

## Layout

| Path | What it holds |
|---|---|
| `db/` | `schema.sql` and `migrations/`, embedded |
| `app/data` | typed SQL over `*sql.DB` |
| `app/quick` | the `@assignee #tag due:fri` parser |
| `app/policy` | session and bearer authentication, board and task permissions |
| `app/api` | the `/api/v1` JSON routes |
| `app/pages` | the `TaskBoard` Live view and its Crest template |
| `app/events`, `app/jobs`, `app/presets` | the topic, the digest, the image presets |
| `app` | wiring (`New`) and tests |
| `public/dist` | built assets, embedded |

## Regenerate

Compile the Crest templates, which also builds the `<f:img>` variants into
`assets/gen`, then rebuild `public/dist` from `assets/`:

```sh
go build -tags fletchbuild -o .fletch/bin/compiler fletch.plugins.go
.fletch/bin/compiler compile --assets assets/gen --asset-prefix /assets ./app/pages
(cd tools/buildassets && go run . ../../assets ../../public/dist)
```

CI runs the compiler and fails when the committed `*_crest.go` or `assets/gen`
differ from its output.

## Test

```sh
go test ./...
```

The suite in `app/taskflow_test.go` runs the whole app on testkit's fakes:
no Docker, no Node, no network.
