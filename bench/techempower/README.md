# TechEmpower Framework Benchmarks suite

The seven [TFB](https://github.com/TechEmpower/FrameworkBenchmarks/wiki/Project-Information-Framework-Tests-Overview) workloads, served by Fletch and by four reference servers on the same machine and the same Postgres, measured with a pipelining load generator, with CPU and allocation profiles of Fletch per workload.

This is its own module (`github.com/fletchhq/fletch/bench/techempower`) so that chi, fasthttp, gnet, and the rest stay out of Fletch's modules, `go.work`, and the module graph tests. Run every Go command here with `GOWORK=off`.

## Run

```sh
cd bench/techempower
./run.sh                                  # 3 rounds x 5 servers x 7 workloads, then a profiling pass
ROUNDS=1 DURATION=5s SERVERS="fletch nethttp" ./run.sh
```

Needs Go, Docker with `postgres:17-alpine`, and curl. `run.sh` builds every binary with `CGO_ENABLED=0`, starts an ephemeral Postgres container (removed on exit, also on Ctrl-C), seeds it, checks each server against the spec with `cmd/verify`, runs the load, profiles Fletch, and writes to `results/<timestamp>/`:

| File | What |
|---|---|
| `results.md`, `results.json` | median round per server and workload: req/s, p50, p99; Fletch as a % of each server; spread over rounds; run health |
| `raw.jsonl` | every loadgen result |
| `profiles/<workload>.cpu.pprof`, `.allocs.pprof` | Fletch under load: CPU, and allocations during the same window (delta profile). Git ignores them; the `.txt` tops below are committed |
| `profiles/<workload>.*.txt` | `go tool pprof -top` of each: flat CPU, cumulative CPU, `alloc_space`, `alloc_objects` |

Settings are environment variables: `PORT` (8080; TFB requires a 4-digit port), `ROUNDS` (3), `DURATION` (10s), `WARMUP` (3s), `CONNS` (256), `SERVERS`, `WORKLOADS`, `SERVER_PROCS` (GOMAXPROCS of the server, 8), `LOADGEN_PROCS` (6), `TFB_POOL` (Postgres pool size of every server, 64), `PROFILE` (1), `PROFILE_SECONDS` (8), `OUT`, `FLETCH_FLAGS` (extra flags for the Fletch binary: `-inline` runs every handler on the event loops, not only `/plaintext` and `/json`, which are `Inline` routes; `-reactor=false` uses a goroutine per connection; `-prefork N` serves with N processes of `GOMAXPROCS=1` sharing the port, on Linux only, each with its share of `TFB_POOL` and its own cache).

## TechEmpower submission

`config.toml` declares the seven tests in TFB's format, and `Dockerfile` builds the Fletch binary with `CGO_ENABLED=0` into a `scratch` image that listens on 8080 and reaches Postgres at `tfb-database`. The suite builds against this checkout's modules, so build it from the repository root:

```sh
docker build -f bench/techempower/Dockerfile -t fletch-tfb .
```

In a TFB checkout the two files go in `frameworks/Go/fletch/`, the Dockerfile renamed `fletch.dockerfile`, with `go.mod` pointing at released Fletch modules instead of `../..`.

Microbenchmarks of the Fletch handler stack, without sockets or a database:

```sh
GOWORK=off go test -run '^$' -bench . -benchmem .
```

## Layout

| Path | What |
|---|---|
| `tfb/` | schema, seed rows (10,000 rows each in `world` and `cached_world`, the 12 official fortunes), types, the `queries`/`count` parsing rule |
| `fletchapp/` | the Fletch app: `fletch.New` with its default middleware and `WithFastServer`, typed routes (`router.GetText`, `GetJSON`, `GetHTML`) that all run on httpengine's fast path, `/plaintext` and `/json` on its event loops (`Router.Inline`), JSON encoded by `AppendJSON` that `fletch gen` writes for the `//fletch:json` types of `tfb/`, Nock queries (`fletchapp/db`), a Crest template (`fletchapp/views`), and the app's cache |
| `cmd/fletchapp` | the Fletch server binary (`nock/postgres`, httpengine) |
| `config.toml`, `Dockerfile` | the TFB submission files |
| `refapps/{nethttp,chi,fasthttp}` | references with pgx/v5 (pool) and html/template |
| `refapps/gnet` | event-loop ceiling: `/plaintext` and `/json` only |
| `cmd/loadgen` | load generator: raw `net.Conn`, prebuilt pipelined request batch, buffered reads, Content-Length and chunked framing, body check, HDR-style latency histogram, own CPU use |
| `cmd/verify` | spec checks per workload, including that `/updates` persisted and that `/cached-worlds` matches `cached_world` |
| `cmd/seed`, `cmd/report` | seeding, and the tables |
| `micro_test.go` | `ns/op`, `B/op`, `allocs/op` of `/plaintext`, `/json`, `/fortunes`, `/cached-worlds?count=100` through `app.Handler()` |

Generated code: `fletchapp/app_bind.go` and `fletchapp/views/fortunes_crest.go` come from `fletch gen fletchapp` and `fletch gen fletchapp/views`. `fletchapp/db/schema_gen.go` comes from `fletch gen`, which looks for schemas under `modules/`. To regenerate it, copy `fletchapp/db/schema.go` to `modules/db/` of an empty module, run `fletch gen` there, and copy `schema_gen.go` back.

## Rules each server follows

- Same Postgres, same pool size, same statements in spirit: one `SELECT` per world, `SELECT id, message FROM fortune`, and one `UPDATE ... FROM (VALUES ...)` per `/updates` request with distinct ids sorted ascending, so concurrent batches cannot deadlock.
- Fletch sends the 1 to 500 world `SELECT`s of `/queries` and `/updates` as one pipelined `nock.SendBatch`: one round trip, one prepared statement per row, and a Sync after each, so every `SELECT` is its own implicit transaction, as TFB general requirement 7 demands ("each query must be separated by a Sync message"). A plain `pgx.Batch` does not qualify: it ends the whole batch with one Sync, so all its statements share one transaction (`txid_current()` is the same for each); `nock/postgres`'s `TestBatchStatementsRunAsIfSentAlone` checks the difference. The reference servers run the `SELECT`s one round trip at a time, so on those two workloads the comparison is Fletch's batch API against plain sequential pgx, not like for like.
- `/updates` gives every row a new random number in 1..10000 that differs from its old one and from every other row's new one (`tfb.NewRandomNumbers`), per the spec's "each updated row must receive a unique new randomNumber value". `cmd/verify` checks it on 500 rows.
- `queries` and `count` are clamped to 1..500; a missing or non-numeric value is 1.
- `/cached-worlds` serves from memory loaded at startup from `cached_world`, a table of its own as the spec asks, so `/updates` never changes what it serves: for Fletch the app's `cache.Cache` (`cache.Memory`: sharded, size-bounded, with expiry and eviction, so a cache library and not a bare map, as TFB's caching rule asks), holding each World's two fields, which are decoded and serialized to JSON on every request; for the references a slice. No server caches JSON.
- Every response carries `Server` and `Date`, and the Content-Type of the spec.

## Reading the numbers

- Server and load generator share the machine; `GOMAXPROCS` splits the cores, and the Docker VM gets the rest. Check `Loadgen CPU` in the run health table: well under 100% means the generator kept up.
- On macOS the database sits in the Docker VM. `run.sh` connects to the container's IP when the host can route to it (OrbStack, Linux) and falls back to the published port. Either way the VM's network path, not the servers, bounds the database workloads, and its occasional multi-second stalls show up as the 10 s timeouts counted in `Errors`, for every server alike.
- Compare runs from the same machine only. The spread table shows how much a workload moves between rounds.
