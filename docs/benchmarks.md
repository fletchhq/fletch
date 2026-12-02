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
