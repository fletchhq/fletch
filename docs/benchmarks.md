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

The baseline in `bench/techempower/results/baseline/` (Apple M5 Pro, 3 rounds, median) has Fletch at 92 to 99% of `net/http` and chi on plaintext, JSON, queries, and updates; 86% on single query and fortunes; and 24% on cached worlds, where every lookup takes the in-memory cache's single mutex. fasthttp and gnet serve pipelined plaintext about 7 times faster than any `net/http` server, which writes each response with its own syscall.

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
