# Benchmarks

Fletch keeps a repeatable benchmark suite in the standalone `bench` module (`github.com/fletchhq/fletch/bench`). It is pure Go (`CGO_ENABLED=0`), needs no Node, and builds with `GOWORK=off`. Three budgets are also enforced as guards that run on every `go test ./...` in `bench/`.

## Reproduce

```sh
cd bench

# guards (fast, deterministic)
GOWORK=off CGO_ENABLED=0 go test -v -count=1 ./...
GOWORK=off CGO_ENABLED=1 go test -race -count=1 ./...

# benchmarks
GOWORK=off CGO_ENABLED=0 go test -bench=. -benchmem -run='^$' -count=3 ./...

# release binary size as a test with a budget (builds examples/taskflow, takes seconds)
FLETCH_BENCH_BINSIZE=1 GOWORK=off CGO_ENABLED=0 go test -run=TestTaskFlowReleaseBinarySize -v -count=1 ./...
```

`BenchmarkTaskFlowReleaseBinarySize` builds `examples/taskflow/cmd/taskflow` with `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"` and reports its size in MiB.

## Environment of the numbers below

| | |
|---|---|
| Hardware | Apple M5 Pro (18 logical CPUs), arm64 |
| OS | macOS 27.0 |
| Go | go1.27.4 darwin/arm64 |
| Base commit | `7158ecf` (feat/v1.0-phase3), with the in-progress router/quiver observability changes of the same branch in the working tree |
| Runs | `-count=3`; the table shows the median run |

## Results against the v1.0 targets

| Metric | Measured | v1.0 target | Result |
|---|---|---|---|
| Router match, `/tasks/{id}/comments/{cid}` | 71.4 ns/op, 0 B/op, **0 allocs/op** | 0 allocs/op | met |
| Typed JSON route (`router.GetJSON`) | 248.5 ns/op, 240 B/op, 5 allocs/op | allocs above `net/http` | met: 5 allocs/op, +0 over `net/http` |
| `net/http` JSON baseline (`ServeMux` + `json.Encoder`) | 292.9 ns/op, 192 B/op, 5 allocs/op | baseline | — |
| Live single boolean toggle diff | **75.1 bytes/diff**; 46.96 µs/op end to end over loopback SSE+POST | ≤ 100 B | met |
| Idle Live session memory | **11,867 bytes/session** (heap 9,376 + goroutine stack); `Handler.Stats().MemoryBytes` estimate 13,951 bytes/session | ≤ 24 KiB (24,576 B) | met |
| Crest generate, 50 views | **28.1 ms/op** (20.9 MB/op, 306,209 allocs/op) | ≤ 200 ms | met |
| TaskFlow release binary | **15.56 MiB** (16,311,122 bytes) | ≤ 25 MiB | met |
| Live client runtime, minified + brotli | 4,032 bytes (`live/client/runtime.size`) | ≤ 12 KiB (12,288 B) | met |

### How each number is measured

- **Router match** drives `Router.ServeHTTP` with a prebuilt request and a discarding `ResponseWriter` against a six-route table, so only matching and dispatch are counted.
- **Typed JSON vs `net/http`** serve the same route and the same 4-field struct. The typed route is `router.GetJSON` with an input type implementing `Bind`.
- **Toggle diff** mounts a Live view (a counter and a keyed list of three rows), joins over SSE+POST, toggles a row's boolean, and measures the length of the diff frame. SSE carries exactly the WebSocket frames, without a client. Example frame: `{"d":{"1":{"k":{"1":{"0":"done"}},"kc":3}},"ref":1,"seq":2,"t":"diff"}`.
- **Idle session memory** performs 1,000 dead renders on one handler. Each mounts a session and its goroutine. It forces two GCs before and after and divides the delta of `runtime.MemStats` `HeapAlloc` (heap only) and `HeapAlloc + StackInuse` (`bytes/session`) by 1,000. `stats-bytes/session` is `Handler.Stats().MemoryBytes / 1,000`.
- **Crest generate** runs `compiler.Generate` over 50 `.crest` views of about 30 lines each (keyed list, conditionals, signals, form, typed actions) in one package, in a temp directory.
- **Binary size** is the on-disk size of the stripped release binary.

## Guards

`bench/guards_test.go` fails the build when a hard budget is crossed:

| Guard | Asserts |
|---|---|
| `TestGuardRouterMatchZeroAllocs` | `testing.AllocsPerRun` of a parameterized route match is 0 |
| `TestGuardToggleDiffPayloadUnder100B` | the wire frame of a single toggle diff is ≤ 100 bytes |
| `TestGuardClientRuntimeBrotliUnder12KiB` | `live/client/runtime.size` matches `runtime.js` and records ≤ 12,288 bytes |

## Reading the numbers

- Timings vary by machine and load; compare runs on the same hardware. The allocation counts and the byte sizes are deterministic.
- The idle-session figure is a floor: it counts a view with a three-row list. A view that holds more state costs more, which `Handler.Stats().MemoryBytes` reports for a running app.

## TechEmpower suite

`bench/techempower` is a separate module that runs the seven TechEmpower Framework Benchmarks workloads (plaintext with 16-deep pipelining, JSON, single query, 20 queries, fortunes, 20 updates, 100 cached worlds) against a Fletch app and against `net/http`, chi, fasthttp, and gnet on the same machine and the same ephemeral `postgres:17-alpine`, then profiles Fletch under each workload. See [its README](../bench/techempower/README.md) to run it.

Three runs so far, on one Apple M5 Pro with the same settings (3 interleaved rounds, medians; 256 connections; plaintext pipelined 16 deep). Each has its tables, raw results, and profile tops under `bench/techempower/results/`:

- **Baseline** (`baseline/`): Fletch on `net/http` before any tuning.
- **Wave 1** (`wave1/`, see its `comparison.md`): the handler stack: one default middleware with a single per-request allocation, request IDs without `crypto/rand`, a sharded memory cache, pooled JSON and HTML buffers, and pipelined Nock batches.
- **Wave 2** (`wave2/`, see its `comparison.md`): the server: `fletch.WithFastServer()` and httpengine.

| Workload | Baseline req/s | Wave 1 req/s | Wave 2 req/s | Wave 2 p50 / p99 | Wave 2 vs net/http | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 285,689 | 298,700 | **1,927,893** | 2.08 / 2.75 ms | 615% | 628% | 97% | 100% |
| json | 121,301 | 120,787 | **135,274** | 1.84 / 2.39 ms | 109% | 111% | 105% | 111% |
| db | 67,072 | 76,644 | **77,068** | 3.08 / 4.19 ms | 101% | 100% | 98% | n/a |
| queries | 3,959 | 30,063 ¹ | **20,536** | 10.09 / 112.20 ms | 488% | 488% | 487% | n/a |
| fortunes | 65,032 | 73,756 | **76,931** | 3.08 / 4.46 ms | 103% | 103% | 99% | n/a |
| updates | 3,844 | 21,101 ¹ | **15,656** | 13.76 / 115.34 ms | 389% | 385% | 384% | n/a |
| cached | 28,935 | 107,771 | **114,501** | 2.20 / 2.82 ms | 99% | 98% | 93% | n/a |

¹ Measured before the Wave 1 QA correction that gave each of the 20 `SELECT`s its own Sync, as TFB requires. With the correction, Wave 1 Fletch (still on `net/http`) measured in the Wave 2 session 20,008 and 14,573 req/s, with the same ~112 ms p99; Wave 2 is 3% and 7% above. Fletch sends those `SELECT`s as one pipelined batch where the reference servers make 20 round trips, so the ratio columns of these two rows compare approaches, not servers.

On macOS the database sits in Docker's VM, whose network caps `/db` and `/fortunes` near 77k req/s for every server. `/json` and `/cached-worlds` keep one request in flight per connection, so latency, not CPU, bounds them.

### The server: httpengine

`httpengine` (`github.com/fletchhq/fletch/httpengine`) is a standalone module with no Fletch dependencies, only `golang.org/x/net/http2/hpack` and `golang.org/x/sys`, and builds with `CGO_ENABLED=0`.

- **HTTP/1.1.** A strict parser works on the connection's read buffer without allocating. Every complete request in a read is served in order and the responses leave in one `write(2)`, flushed early past 64 KiB. The `Date` line is rebuilt once a second and copied. Requests that smuggling relies on are refused before a handler runs: `Content-Length` with `Transfer-Encoding`, differing lengths, obs-fold, bare CR or LF, control bytes, bad field names, bad chunk framing. Header, body, read, header-read, write, and idle limits apply; keep-alive, HTTP/1.0, `HEAD`, `Expect: 100-continue`, chunked bodies both ways, and graceful `Shutdown` work as in `net/http`.
- **Two paths in.** A `FastHandler` sees each request first on a pooled `Context` (method, path, query, headers, body, and a buffered response) and serves it, or returns false. The request then goes to the `http.Handler` through an adapter with `Flusher`, `Hijacker`, and `ResponseController` deadlines, so SSE and WebSockets work. A fast handler can also ask its `Context` for an `*http.Request` and a `ResponseWriter`, built on demand.
- **Event loops.** On Linux (epoll, one `SO_REUSEPORT` socket per loop) and macOS (kqueue, one shared socket), event loops read and write the connections whose requests the `FastHandler` finishes without blocking, handing each busy connection to a goroutine for the batch so a slow handler holds up nothing else. A connection that needs blocking I/O (a large or chunked body, 100-continue, an upgrade, HTTP/2, Flush, Hijack, or the `http.Handler`) leaves its loop for a goroutine of its own through `net.FileConn`. Elsewhere, and for TLS, a goroutine per connection serves everything.
- **HTTP/2.** RFC 9113 frames, HPACK, connection and stream flow control, SETTINGS, PING, RST_STREAM, GOAWAY, and CONTINUATION; over TLS by ALPN and in cleartext by prior knowledge or `Upgrade: h2c`. HTTP/2 requests take the `http.Handler`.

### WithFastServer

```go
app := fletch.New(
	fletch.WithFastServer(httpengine.WithServerName("my-app")),
	fletch.WithRoutes(routes),
)
fletch.Run(app)
```

`ListenAndServe`, `Run`, and `Serve` then use httpengine; without the option they use `net/http` as before. `App.ServeFast` is the app's `FastHandler`: a typed route (`router.GetJSON`, `GetText`, `GetHTML`, and the rest) whose only middleware is the app's default runs through `router.ServeFast` without an `*http.Request`, with the request ID, panic recovery, and request context done by Fletch around it. Everything else, such as Live pages and sockets, SSE, forms, sessions, CSRF, mounts, the health endpoints, or a route with middleware added by `Use`, takes the adapter unchanged. Middleware added with `router.UseFastBypass` keeps a route on the fast path; use it only for middleware whose effect the fast path reproduces. Dev mode serves every request through the adapter, so the request log and dashboard see all of them.

Differences from `net/http` to know about: a fast-path request context ends when the handler returns but is not canceled when the client disconnects mid-request (the adapter's context is, on the goroutine driver), and HTTP/2 has no fast path.

### Wave 3: the fast path

Wave 3 cut what each fast-path request costs, without changing how routes are written:

- **Inline routes.** Typed routes registered on `r.Inline()` run on httpengine's event loop instead of being handed to a goroutine (`httpengine.InlineHandler`, `WithInlineDispatch(true)` to force every route inline). Database routes stay off the loop.
- **Pooled handoff goroutines.** A batch handed off by a loop goes to a parked goroutine when one is free instead of a new one; idle goroutines expire and stop at `Shutdown`.
- **Request context on demand.** The request ID header is still set on every response, but the request context is built only when the handler calls `c.Context()` (`router.LazyFastScope`).
- **Generated JSON.** `fletch gen` writes `AppendJSON` for types marked `//fletch:json`, and JSON routes use it instead of `encoding/json` (`router.JSONAppender`). Output is byte-for-byte that of `json.Marshal`, checked by differential and fuzz tests.
- **Bodies written in place.** Typed routes append the body straight into the connection's output buffer (`Context.StartBody` / `EndBody`) and the `Content-Length` is filled in after.
- **Prefork (opt-in).** `httpengine.Prefork(ctx, n)` re-runs the program as `n` workers with `GOMAXPROCS=1`, sharing the port through `SO_REUSEPORT`, and stops them with SIGTERM when its context ends (a signal context, in `fletchapp`); a worker whose parent dies stops too. Only Linux spreads connections across processes that way; on macOS it logs a warning and serves in one process. `bench/techempower/cmd/fletchapp` takes `-prefork N`.

Microbenchmarks on the same Apple M5 Pro (`benchstat`, 6 runs each; the `Wire*` benchmarks drive the real `fletchapp` over loopback through httpengine, 16 requests pipelined where named):

| Benchmark | Before ns/op | After ns/op | Before B / allocs | After B / allocs |
|---|--:|--:|--:|--:|
| `WirePlaintextPipelined` | 2,041 | 1,595 (−22%) | 177 / 2 | 16 / 1 |
| `WireJSONPipelined` | 2,117 | 1,642 (−22%) | 199 / 4 | 21 / 2 |
| `WireCachedWorldsPipelined` | 13,220 | 9,341 (−29%) | 1,161 / 7 | 1,131 / 6 |
| `WireLoadPlaintext` (parallel) | 504.8 | 446.6 (−12%) | 179 / 2 | 17 / 1 |
| `WireLoadJSON` (parallel) | 516.6 | 445.1 (−14%) | 200 / 4 | 22 / 2 |
| `EngineClosedLoop` (httpengine) | 7,648 | 8,259 (n.s.) | 29 / 1 | 4 / 0 |

`router`'s `ServeFastJSON` microbenchmark, which calls the route without a connection, is 5.6% slower (132.8 to 140.2 ns): it now pays the inline and appender checks without the buffer copies they save on a real connection.

Full TechEmpower suite run on the same Apple M5 Pro (`bench/techempower/results/wave3/results.md`; `postgres:17-alpine` on tmpfs via container IP, 3-round median, 256 connections, 2s warmup, 5s measured, `GOMAXPROCS` server=8 / loadgen=6; 0 errors, 0 non-200, 0 bad bodies across all 126 runs):

| Workload | Fletch Wave 3 | Fletch Wave 2 | fletch-prefork | fasthttp | silverlining | silverlining-prefork (18 procs) | net/http |
|---|--:|--:|--:|--:|--:|--:|--:|
| Plaintext (p=16) | 2,193,866 (+13.8%) | 1,927,893 | 2,194,510 | 1,946,621 (113%) | 2,038,038 (108%) | 2,365,413 (93%) | 314,164 (698%) |
| JSON | 152,819 (+13.0%) | 135,274 | 151,897 | 129,917 (118%) | 131,270 (116%) | 180,391 (85%) | 121,578 (126%) |
| DB | 78,206 | 77,068 | 76,847 | 78,621 (99%) | 78,617 (99%) | 13,985 (559%) | 77,187 (101%) |
| Queries (20) | 20,074 | 20,536 | 19,837 | 4,148 (484%) | 4,154 (483%) | 768 (2614%) | 4,183 (480%) |
| Fortunes | 76,327 | 76,931 | 75,404 | 76,841 (99%) | 77,722 (98%) | 12,715 (600%) | 75,252 (101%) |
| Updates (20) | 14,992 | 15,656 | 15,199 | 4,000 (375%) | 3,986 (376%) | 717 (2092%) | 3,998 (375%) |
| Cached (100) | 117,063 (+2.2%) | 114,501 | 117,809 | 124,185 (94%) | 124,490 (94%) | 86,032 (136%) | 117,286 (100%) |

Percentages in competitor columns show Fletch Wave 3 throughput relative to that server. On macOS, `fletch-prefork` matches single-process `fletch` because `httpengine.Prefork` falls back to one process on darwin (macOS kqueue does not spread `SO_REUSEPORT` accepts across processes the way Linux does; Linux distribution is tested in Docker). `silverlining-prefork` spawns one process per CPU (18 on M5 Pro), which speeds up stateless Plaintext and JSON but drops sharply on DB-backed workloads once the shared database pool is split across 18 processes.

## Tier 3 TinyGo islands (Phase 4 spike)

Measured by compiling `examples/taskflow/islands/quickparse` for real with the pinned TinyGo. The island shares `examples/taskflow/app/quick` with the server and talks to the page through `live/wasm` and the host glue in `live/client/runtime.js`.

| | |
|---|---|
| TinyGo | 0.45.0 (linux/arm64, go1.27.4, LLVM 22.1.4), image `tinygo/tinygo:0.45.0@sha256:55310a4043437608fe15e75b8dfbd4df2681664e9d563b38d3e9d60f138a1353` |
| Host | Apple M5 Pro, Docker 29.8.2 (Linux VM), image already pulled |
| Flags | `-target=wasm-unknown -no-debug -opt=z -panic=trap -gc=conservative` |
| Reproduce | `FLETCH_TEST_TINYGO=1 GOWORK=off go test ./cmd/fletch -run TestBuildQuickParse -v` |

| Build | Raw `.wasm` | Brotli (quality 11) | Build time |
|---|---|---|---|
| `quickparse`, release (`-opt=z`) | **29,146 B** | **11,407 B** (11.1 KiB) | 1.28 s cold container, 0.73 s warm (3 runs: 0.73, 0.76, 0.73) |
| `quickparse`, dev (`-opt=1`) | 38,592 B | 13,223 B | 1.13 s |
| Island that only declares one signal (SDK floor) | 12,365 B | 5,320 B | not timed |
| `quickparse`, release, `-gc=leaking` (TinyGo's `wasm-unknown` default) | 22,657 B | 8,802 B | 0.65 s warm |

Build times include starting the container and mounting the repository; "cold" is a fresh container and an empty Go and TinyGo cache volume, "warm" reuses the volume. The release build is byte-for-byte reproducible (same SHA-256 on the cold and the warm runs). The JS host glue added 973 bytes to the Live runtime: 4,032 B to 5,005 B brotli, against the 12,288 B budget.

### Risk R10: island size

Budget: target ≤ 64 KiB (65,536 B), warning above 100 KiB (102,400 B), failure above 200 KiB (204,800 B), brotli-compressed. `fletch island build` reports W0502 (warning) and W0503 (error) at those lines.

**Verdict: R10 does not trigger for a leaf-logic island.** `quickparse` is 11,407 B brotli, 17% of the 64 KiB target and far below the 150 KiB line that would keep Tier 3 experimental. What this does not show:

- It is one small island. A parser with real dependencies (the 192 KB anchor in the blueprint) was not built. The SDK floor is 5.3 KB brotli and the parser adds about 6.1 KB; how the cost grows with a larger parser is untested.
- Each island is its own module instance with its own runtime, so N islands cost about N times the floor.
- Tier 3 can leave "experimental" for leaf-logic islands under the budget; keep the W0501 guard and the size check in CI.

### Decision: GC mode (the spike's open question)

`-gc=conservative`, not TinyGo's `wasm-unknown` default. That target defaults to `-gc=leaking`, and the island then never frees a byte: with the real host glue, 20,000 `draft` writes grew linear memory from 128 KiB to 16 MiB (about 832 B per write). With `-gc=conservative` the same run stayed at 128 KiB. It costs 6,489 B raw and 2,605 B brotli.

### Findings that changed the design

- `wasm-unknown` builds a reactor: `main` is not run, and imports reachable only from `main` are dropped. `live/wasm` exports `fletch_start` (a `//go:linkname` to `main.main`), and the host calls `_initialize` and then `fletch_start`.
- Build time is about a second, not the 3 minutes in R12, for one small package; the 5 s dev-rebuild limit in R12 holds with margin. A large island was not measured.
- TinyGo 0.45.0 builds against go1.27.4 without a `go` directive change; `examples/taskflow/go.mod` stays at `go 1.27`.
