# Baseline to Wave 1

Baseline: `results/baseline` (Fletch at 0aa34ec). Wave 1: `results/wave1` (85aa612). Same machine, same harness settings, 3 interleaved rounds each, medians.

## Microbenchmarks

`GOWORK=off go test -run '^$' -bench . -benchmem -count 6 .`, compared with benchstat (n=6, p=0.002 for every row). Raw output: `micro-baseline.txt`, `micro-wave1.txt`.

| Benchmark | ns/op | B/op | allocs/op |
|---|--:|--:|--:|
| Plaintext | 985.0 → 339.9 (-65%) | 2328 → 864 (-63%) | 26 → 5 (-81%) |
| JSON | 1080.5 → 414.6 (-62%) | 2377 → 880 (-63%) | 28 → 6 (-79%) |
| FortunesCrest | 3048 → 2440 (-20%) | 7762 → 1465 (-81%) | 51 → 20 (-61%) |
| CachedWorlds100 | 16020 → 10790 (-33%) | 14043 → 4763 (-66%) | 332 → 10 (-97%) |

## Throughput and latency

| Workload | Baseline req/s | Wave 1 req/s | Gain | p50 | p99 | vs net/http | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 285,689 | 298,700 | +5% | 13.89 ms → 13.37 ms | 16.65 ms → 15.99 ms | 93% → 98% | 92% → 98% | 14% → 16% | 15% → 16% |
| json | 121,301 | 120,787 | -0% | 2.06 ms → 2.08 ms | 2.59 ms → 2.62 ms | 98% → 100% | 99% → 101% | 93% → 97% | 99% → 101% |
| db | 67,072 | 76,644 | +14% | 1.33 ms → 2.98 ms | 8.52 ms → 4.26 ms | 86% → 103% | 86% → 101% | 86% → 99% | n/a |
| queries | 3,959 | 30,063 | +659% | 61.87 ms → 7.34 ms | 222.30 ms → 10.09 ms | 93% → 722% | 94% → 719% | 94% → 705% | n/a |
| fortunes | 65,032 | 73,756 | +13% | 1.43 ms → 3.08 ms | 8.91 ms → 4.72 ms | 86% → 100% | 86% → 103% | 84% → 97% | n/a |
| updates | 3,844 | 21,101 | +449% | 61.87 ms → 10.62 ms | 224.40 ms → 17.30 ms | 95% → 530% | 96% → 526% | 95% → 516% | n/a |
| cached | 28,935 | 107,771 | +272% | 8.19 ms → 2.33 ms | 22.28 ms → 3.83 ms | 25% → 96% | 24% → 95% | 23% → 92% | n/a |

`/queries` and `/updates` now send their 20 world SELECTs as one pipelined `nock.SendBatch`; the reference servers still make 20 sequential round trips, so those two rows compare Fletch's batch API with plain sequential pgx. Every other row is like for like.

**Correction after QA.** The `/queries` and `/updates` rows above were measured with `RunBatch` on a plain `pgx.Batch`, which ends the batch with a single Sync, so the 20 `SELECT`s shared one implicit transaction. TFB general requirement 7 forbids that. `RunBatch` now sends a Sync after each statement, still in one round trip. A 1-round sanity run on the same machine afterwards (5 s, Fletch and net/http only, noisy) measured `/queries` at 19,703 req/s (p50 10.49 ms, 463% of net/http) and `/updates` at 14,806 req/s (p50 14.42 ms, 367% of net/http), about 30% below the rows above. The other five workloads were within run-to-run spread of the rows above: plaintext 285,189, json 122,372, db 78,042, fortunes 76,503, cached 106,767 req/s. Re-run the full 3-round suite before quoting any of these.

Baseline `/db` and `/fortunes` were bimodal (low p50, 8.5 ms p99): database/sql kept 2 idle connections, so most requests reopened a pool connection and paid a reset round trip. With 256 closed-loop connections the mean latency is 256 ÷ throughput, so the tighter distribution shows as a higher p50 and a halved p99 at 14% more throughput.

The database workloads go through the Docker VM's network on macOS; `/db`, `/fortunes` and the references sit at the same ~75k req/s ceiling, which is that path, not the servers.

## Where the CPU and allocations go in Wave 1

From `profiles/<workload>.cpu.pprof` and `.allocs.pprof` (8 s under load). *net/http own* is `net/http.(*conn).serve` minus the handler: request parsing, header writing, and the socket writes. *Handler* is everything under `serverHandler.ServeHTTP`: Fletch, the app, and the driver. `Header.Clone` is net/http copying the handler's header map at `WriteHeader`; it is counted inside the handler.

| Workload | CPU: net/http own | of which socket write | CPU: handler | of which pgx | CPU: scheduler | Allocs: net/http own | Allocs: Header.Clone | Allocs: handler |
|---|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 77.7% | 72.9% | 0.4% | 0.0% | 14.2% | 60.1% | 12.5% | 35.5% |
| json | 68.1% | 37.3% | 0.4% | 0.0% | 27.5% | 53.6% | 12.7% | 42.3% |
| db | 41.3% | 22.5% | 29.3% | 27.8% | 16.3% | 22.5% | 5.1% | 75.8% |
| queries | 27.1% | 17.9% | 32.9% | 18.3% | 15.7% | 2.2% | 0.5% | 97.7% |
| fortunes | 43.6% | 24.8% | 29.8% | 27.8% | 14.8% | 12.9% | 2.6% | 86.1% |
| updates | 16.6% | 10.1% | 43.4% | 16.4% | 21.4% | 1.9% | 0.5% | 97.9% |
| cached | 75.7% | 58.7% | 7.3% | 0.0% | 12.2% | 42.2% | 10.8% | 53.7% |

Baseline, for contrast: the handler stack took 7.7% of `/plaintext` CPU (6.6% in `crypto/rand.Text`) and 70.7% of `/cached-worlds` CPU (67% in the cache's mutex).

Allocations per request under load (alloc objects ÷ requests in the profile window):

| Workload | Baseline | Wave 1 |
|---|--:|--:|
| plaintext | 49.3 | 22.1 |
| json | 51.5 | 24.0 |
| db | 112.3 | 62.7 |
| fortunes | 179.5 | 111.4 |
| cached | 258.0 | 29.3 |
| queries | 1065.0 | 687.8 |
| updates | 1137.7 | 704.0 |

What is left for Wave 2:

- `/plaintext`, `/json`, `/cached-worlds`: net/http itself. One `write` system call per response (72.9% of plaintext CPU: net/http flushes after every pipelined response), per-request `readMIMEHeader`, `context.WithCancel`, `startBackgroundRead`, and `Header.Clone`. Fletch's handler stack is 0.4% of CPU on both.
- Fletch's own per-request allocations: `requestState`, two `Request.WithContext` copies (the default middleware's and the router's), and the router's `*Ctx` context value.
- `/queries`, `/updates`: builder and scan allocations per row (`Col.cmp`, `AllColumns`, `Select`, `ToSQL`, `ScanRow`'s `[]any`, `rowScanner.Columns`) and pgx's pipeline bookkeeping.
- `/fortunes`: Crest boxes each loop value into `Text(any)` because the compiler only knows the types of the view's own fields, and `ScanRow`/`nock.All` allocate per row.

