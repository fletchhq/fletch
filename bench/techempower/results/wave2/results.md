# TechEmpower run: wave2

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 3 rounds (median shown), 256 connections, 3s warmup, 10s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6
- Commit: 969bab1, with uncommitted changes

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 | nethttp req/s | nethttp p50 | nethttp p99 | chi req/s | chi p50 | chi p99 | fasthttp req/s | fasthttp p50 | fasthttp p99 | gnet req/s | gnet p50 | gnet p99 |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 1,927,893 | 2.08 ms | 2.75 ms | 313,646 | 12.71 ms | 15.34 ms | 306,961 | 12.98 ms | 15.34 ms | 1,980,794 | 2.03 ms | 2.49 ms | 1,920,807 | 2.08 ms | 2.65 ms |
| json | 135,274 | 1.84 ms | 2.39 ms | 123,852 | 2.03 ms | 2.52 ms | 121,582 | 2.06 ms | 2.62 ms | 128,483 | 1.95 ms | 2.46 ms | 122,104 | 2.05 ms | 2.65 ms |
| db | 77,068 | 3.08 ms | 4.19 ms | 76,253 | 2.98 ms | 4.33 ms | 77,113 | 3.01 ms | 4.26 ms | 78,458 | 2.98 ms | 3.93 ms | n/a | n/a | n/a |
| queries | 20,536 | 10.09 ms | 112.20 ms | 4,208 | 52.43 ms | 157.29 ms | 4,209 | 52.43 ms | 157.29 ms | 4,217 | 52.43 ms | 157.29 ms | n/a | n/a | n/a |
| fortunes | 76,931 | 3.08 ms | 4.46 ms | 74,899 | 3.05 ms | 4.72 ms | 74,516 | 3.08 ms | 4.98 ms | 77,550 | 3.01 ms | 4.46 ms | n/a | n/a | n/a |
| updates | 15,656 | 13.76 ms | 115.34 ms | 4,027 | 55.05 ms | 159.38 ms | 4,061 | 54.53 ms | 159.38 ms | 4,077 | 54.53 ms | 159.38 ms | n/a | n/a | n/a |
| cached | 114,501 | 2.20 ms | 2.82 ms | 115,364 | 2.16 ms | 2.88 ms | 117,176 | 2.13 ms | 3.08 ms | 123,571 | 2.03 ms | 2.62 ms | n/a | n/a | n/a |

## Fletch throughput as a percentage of each server

| Workload | vs nethttp | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|
| plaintext | 615% | 628% | 97% | 100% |
| json | 109% | 111% | 105% | 111% |
| db | 101% | 100% | 98% | n/a |
| queries | 488% | 488% | 487% | n/a |
| fortunes | 103% | 103% | 99% | n/a |
| updates | 389% | 385% | 384% | n/a |
| cached | 99% | 98% | 93% | n/a |

## Spread of req/s over rounds (min to max)

| Workload | fletch | nethttp | chi | fasthttp | gnet |
|---|--:|--:|--:|--:|--:|
| plaintext | 1,921,956 to 1,997,501 (3) | 313,128 to 315,671 (3) | 301,796 to 310,759 (3) | 1,978,140 to 1,986,394 (3) | 1,918,470 to 1,932,823 (3) |
| json | 134,044 to 135,755 (3) | 123,417 to 124,416 (3) | 121,342 to 121,901 (3) | 128,241 to 128,670 (3) | 119,133 to 122,661 (3) |
| db | 76,700 to 78,031 (3) | 76,005 to 78,694 (3) | 76,126 to 77,169 (3) | 77,102 to 78,557 (3) | n/a |
| queries | 20,520 to 20,667 (3) | 4,190 to 4,220 (3) | 4,197 to 4,220 (3) | 4,209 to 4,230 (3) | n/a |
| fortunes | 76,710 to 77,265 (3) | 74,181 to 76,121 (3) | 74,168 to 75,439 (3) | 75,238 to 77,825 (3) | n/a |
| updates | 15,260 to 15,789 (3) | 4,025 to 4,034 (3) | 4,031 to 4,109 (3) | 4,043 to 4,100 (3) | n/a |
| cached | 114,445 to 114,504 (3) | 111,593 to 115,619 (3) | 115,976 to 117,187 (3) | 119,854 to 123,951 (3) | n/a |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 19278956 | 0 | 0 | 0 | 50% |
| fletch | json | 1352749 | 0 | 0 | 0 | 49% |
| fletch | db | 770680 | 0 | 0 | 0 | 41% |
| fletch | queries | 205364 | 0 | 0 | 0 | 11% |
| fletch | fortunes | 769312 | 0 | 0 | 0 | 42% |
| fletch | updates | 156565 | 0 | 0 | 0 | 9% |
| fletch | cached | 1145009 | 0 | 0 | 0 | 47% |
| nethttp | plaintext | 3136466 | 0 | 0 | 0 | 38% |
| nethttp | json | 1238524 | 0 | 0 | 0 | 50% |
| nethttp | db | 762539 | 0 | 0 | 0 | 40% |
| nethttp | queries | 42076 | 0 | 0 | 0 | 4% |
| nethttp | fortunes | 748993 | 0 | 0 | 0 | 39% |
| nethttp | updates | 40271 | 0 | 0 | 0 | 3% |
| nethttp | cached | 1153643 | 0 | 0 | 0 | 49% |
| chi | plaintext | 3069622 | 0 | 0 | 0 | 39% |
| chi | json | 1215826 | 0 | 0 | 0 | 49% |
| chi | db | 771137 | 0 | 0 | 0 | 41% |
| chi | queries | 42094 | 0 | 0 | 0 | 4% |
| chi | fortunes | 745163 | 0 | 0 | 0 | 40% |
| chi | updates | 40615 | 0 | 0 | 0 | 4% |
| chi | cached | 1171768 | 0 | 0 | 0 | 48% |
| fasthttp | plaintext | 19807958 | 0 | 0 | 0 | 51% |
| fasthttp | json | 1284828 | 0 | 0 | 0 | 50% |
| fasthttp | db | 784579 | 0 | 0 | 0 | 43% |
| fasthttp | queries | 42171 | 0 | 0 | 0 | 4% |
| fasthttp | fortunes | 775504 | 0 | 0 | 0 | 42% |
| fasthttp | updates | 40771 | 0 | 0 | 0 | 4% |
| fasthttp | cached | 1235715 | 0 | 0 | 0 | 49% |
| gnet | plaintext | 19208107 | 0 | 0 | 0 | 51% |
| gnet | json | 1221038 | 0 | 0 | 0 | 49% |
