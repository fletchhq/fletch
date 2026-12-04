# Baseline to Wave 1 to Wave 2

Baseline: `results/baseline` (Fletch at 0aa34ec). Wave 1: `results/wave1` (85aa612). Wave 2: `results/wave2`, built from 969bab1 (the run header says "with uncommitted changes": the README and the submission files, which do not reach the binary). Same machine (Apple M5 Pro), same harness settings, 3 interleaved rounds each, medians. Every server passed `cmd/verify` on all its workloads, and no run had an error, a non-200, or a bad body.

Wave 2 serves Fletch with `fletch.WithFastServer()`: httpengine instead of net/http's server, with all seven routes on `App.ServeFast` (no `*http.Request`), on kqueue event loops that hand each busy connection to a goroutine.

## Throughput and latency

| Workload | Baseline req/s | Wave 1 req/s | Wave 2 req/s | Wave 2 vs Wave 1 | p50 B → W1 → W2 | p99 B → W1 → W2 | vs net/http | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 285,689 | 298,700 | **1,927,893** | +545% | 13.89 ms → 13.37 ms → 2.08 ms | 16.65 ms → 15.99 ms → 2.75 ms | 615% | 628% | 97% | 100% |
| json | 121,301 | 120,787 | **135,274** | +12% | 2.06 ms → 2.08 ms → 1.84 ms | 2.59 ms → 2.62 ms → 2.39 ms | 109% | 111% | 105% | 111% |
| db | 67,072 | 76,644 | **77,068** | +1% | 1.33 ms → 2.98 ms → 3.08 ms | 8.52 ms → 4.26 ms → 4.19 ms | 101% | 100% | 98% | n/a |
| queries | 3,959 | 30,063 ¹ | **20,536** | +3% ¹ | 61.87 ms → 7.34 ms → 10.09 ms | 222.30 ms → 10.09 ms → 112.20 ms | 488% | 488% | 487% | n/a |
| fortunes | 65,032 | 73,756 | **76,931** | +4% | 1.43 ms → 3.08 ms → 3.08 ms | 8.91 ms → 4.72 ms → 4.46 ms | 103% | 103% | 99% | n/a |
| updates | 3,844 | 21,101 ¹ | **15,656** | +7% ¹ | 61.87 ms → 10.62 ms → 13.76 ms | 224.40 ms → 17.30 ms → 115.34 ms | 389% | 385% | 384% | n/a |
| cached | 28,935 | 107,771 | **114,501** | +6% | 8.19 ms → 2.33 ms → 2.20 ms | 22.28 ms → 3.83 ms → 2.82 ms | 99% | 98% | 93% | n/a |

The ratio columns compare Wave 2 Fletch with the reference servers of the same run (`results.md`).

¹ The Wave 1 `queries` and `updates` rows were measured before the QA correction described in `wave1/comparison.md`: their 20 `SELECT`s then shared one transaction, which TFB forbids. Fletch at 7d3192b (Wave 1 code with the correction, on net/http's server), run the same way in the Wave 2 session (1 round, 10 s), measured `queries` at 20,008 req/s (p50 10.35 ms, p99 112.20 ms) and `updates` at 14,573 req/s (p50 14.68 ms, p99 117.44 ms). Wave 2 is 3% and 7% above those, and the 112 ms p99 comes from the Sync-per-statement batch path, not from the server: it is there on net/http and on every httpengine driver below. Against the reference servers these two rows still compare Fletch's pipelined batch with 20 sequential round trips.

`/db`, `/fortunes`, and their references sit at the same ~77k req/s, the network path of the Docker VM on macOS. `/json` and `/cached-worlds` are closed-loop at 256 connections with one request in flight each, so their throughput is bounded by round-trip latency: Wave 2 takes 0.2 ms off the median there.

## Dispatch: event-loop handoff, inline, or a goroutine per connection

`FLETCH_FLAGS` runs of the Fletch binary alone, 2 rounds of 5 s each, both rounds shown (`dispatch/<mode>/`).

| Mode | plaintext | json | db | queries | fortunes |
|---|--:|--:|--:|--:|--:|
| event loops, handoff (default) | 1,993,517 / 1,994,872 | 132,133 / 132,385 | 76,997 / 78,010 | 19,534 / 20,425 | 76,454 / 77,477 |
| event loops, inline (`-inline`) | 2,192,222 / 2,257,164 | 143,699 / 152,771 | 37,097 / 37,247 | 8,854 / 9,013 | 35,185 / 36,495 |
| goroutine per connection (`-reactor=false`) | 1,910,028 / 1,988,054 | 129,439 / 130,940 | 79,492 / 80,054 | 20,267 / 20,310 | 76,585 / 78,428 |

Inline dispatch is 10 to 15% faster where handlers never block, and halves the database workloads: one handler waiting on Postgres stalls every connection of its loop (db p99 15.7 ms against 4.2 ms). Handoff keeps database requests from blocking each other and costs about 10% on plaintext and json, so it is the default; `httpengine.WithInlineDispatch(true)` is for apps whose fast routes never wait on I/O. The goroutine driver, which every platform has and which serves TLS and HTTP/2, is within run-to-run spread of handoff.

## Where the CPU and allocations go in Wave 2

From `profiles/<workload>.cpu.pprof` and `.allocs.pprof` (8 s under load), cumulative shares. *Socket write* is httpengine's `write(2)` of each batch; *loop wait* is `kevent`; *handler* is everything under `App.ServeFast`: Fletch, the router, the app, and the driver.

| Workload | socket write | loop wait | handler | of which pgx | scheduler | allocs/request, Wave 1 → Wave 2 |
|---|--:|--:|--:|--:|--:|--:|
| plaintext | 48.3% | 12.0% | 0.6% | 0.0% | 8.1% | 22.1 → 2.1 |
| json | 37.9% | 14.6% | 0.6% | 0.0% | 11.6% | 24.0 → 4.3 |
| db | 22.8% | 7.4% | 37.8% | 36.5% | 10.2% | 62.7 → 38.7 |
| queries | 8.3% | below cutoff | 53.5% | 38.3% | 21.1% | 687.8 → 689.3 |
| fortunes | 26.5% | 6.1% | 38.7% | 36.9% | 8.0% | 111.4 → 86.2 |
| updates | below cutoff | below cutoff | 56.8% | 32.4% | 24.5% | 704.0 → 723.6 |
| cached | 57.1% | 9.0% | 9.6% | 0.0% | 2.9% | 29.3 → 6.9 |

Wave 1's 72.9% of plaintext CPU in per-response `write(2)` calls is now one write per pipelined batch; the remaining socket time is the kernel copying 16 responses per call. net/http's own share (77.7% of plaintext CPU in Wave 1) has no counterpart left: on plaintext, request parsing is 0.85% of CPU, and everything between a read and its write, handler and response framing included (`conn.reactorServe`), is 1.8%.

Allocations left per plaintext request: the copy of the path and query out of the read buffer (`Context.splitTarget`, kept so strings a handler holds stay valid) and the request context with its ID (`fastScope.Enter`). On json and cached, also `encoding/json` boxing the typed result and the goroutine started for each read batch.

What is left:

- The handoff goroutine per batch (about 1 allocation per p=1 request) could come from a pool.
- `/queries`, `/updates`, `/fortunes`: Nock builder and scan allocations per row, as in Wave 1, and pgx's pipeline bookkeeping.
- The p99 of `/queries` and `/updates` (above).
