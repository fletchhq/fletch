# TechEmpower baseline

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 3 rounds (median shown), 256 connections, 3s warmup, 10s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6
- Commit: Fletch at 0aa34ec; this harness as committed with these results (uncommitted at run time)

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 | nethttp req/s | nethttp p50 | nethttp p99 | chi req/s | chi p50 | chi p99 | fasthttp req/s | fasthttp p50 | fasthttp p99 | gnet req/s | gnet p50 | gnet p99 |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 285,689 | 13.89 ms | 16.65 ms | 307,603 | 12.85 ms | 15.99 ms | 310,231 | 12.71 ms | 15.99 ms | 1,995,624 | 2.02 ms | 2.52 ms | 1,909,610 | 2.10 ms | 2.72 ms |
| json | 121,301 | 2.06 ms | 2.59 ms | 123,659 | 2.03 ms | 2.59 ms | 122,160 | 2.05 ms | 2.72 ms | 130,684 | 1.93 ms | 2.39 ms | 123,145 | 2.03 ms | 2.69 ms |
| db | 67,072 | 1.33 ms | 8.52 ms | 78,009 | 2.98 ms | 4.00 ms | 78,425 | 2.98 ms | 4.03 ms | 77,836 | 2.98 ms | 3.93 ms | n/a | n/a | n/a |
| queries | 3,959 | 61.87 ms | 222.30 ms | 4,235 | 51.90 ms | 155.19 ms | 4,220 | 51.90 ms | 155.19 ms | 4,229 | 52.43 ms | 157.29 ms | n/a | n/a | n/a |
| fortunes | 65,032 | 1.43 ms | 8.91 ms | 75,872 | 3.05 ms | 4.78 ms | 75,604 | 3.05 ms | 4.98 ms | 77,055 | 3.01 ms | 4.39 ms | n/a | n/a | n/a |
| updates | 3,844 | 61.87 ms | 224.40 ms | 4,051 | 54.53 ms | 159.38 ms | 4,014 | 55.05 ms | 159.38 ms | 4,057 | 54.53 ms | 159.38 ms | n/a | n/a | n/a |
| cached | 28,935 | 8.19 ms | 22.28 ms | 116,915 | 2.13 ms | 2.92 ms | 118,551 | 2.10 ms | 3.05 ms | 124,825 | 2.00 ms | 2.69 ms | n/a | n/a | n/a |

## Fletch throughput as a percentage of each server

| Workload | vs nethttp | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|
| plaintext | 93% | 92% | 14% | 15% |
| json | 98% | 99% | 93% | 99% |
| db | 86% | 86% | 86% | n/a |
| queries | 93% | 94% | 94% | n/a |
| fortunes | 86% | 86% | 84% | n/a |
| updates | 95% | 96% | 95% | n/a |
| cached | 25% | 24% | 23% | n/a |

## Spread of req/s over rounds (min to max)

| Workload | fletch | nethttp | chi | fasthttp | gnet |
|---|--:|--:|--:|--:|--:|
| plaintext | 274,406 to 288,041 (3) | 306,483 to 315,541 (3) | 300,598 to 311,475 (3) | 1,971,261 to 2,009,987 (3) | 1,902,214 to 1,916,192 (3) |
| json | 114,024 to 121,943 (3) | 120,275 to 123,730 (3) | 121,871 to 123,678 (3) | 129,870 to 130,814 (3) | 122,142 to 123,220 (3) |
| db | 65,010 to 67,948 (3) | 77,320 to 78,189 (3) | 76,274 to 79,058 (3) | 76,255 to 79,436 (3) | n/a |
| queries | 3,954 to 3,999 (3) | 4,222 to 4,249 (3) | 4,184 to 4,251 (3) | 4,107 to 4,279 (3) | n/a |
| fortunes | 59,667 to 65,231 (3) | 74,397 to 76,760 (3) | 73,838 to 76,446 (3) | 76,437 to 78,458 (3) | n/a |
| updates | 3,790 to 3,858 (3) | 4,014 to 4,073 (3) | 3,989 to 4,041 (3) | 4,043 to 4,084 (3) | n/a |
| cached | 28,608 to 30,668 (3) | 116,714 to 118,561 (3) | 118,259 to 120,545 (3) | 121,343 to 126,358 (3) | n/a |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 2856899 | 0 | 0 | 0 | 40% |
| fletch | json | 1213017 | 0 | 0 | 0 | 50% |
| fletch | db | 670720 | 0 | 0 | 0 | 36% |
| fletch | queries | 39594 | 0 | 0 | 0 | 3% |
| fletch | fortunes | 650324 | 0 | 0 | 0 | 35% |
| fletch | updates | 38442 | 0 | 0 | 0 | 3% |
| fletch | cached | 289352 | 0 | 0 | 0 | 13% |
| nethttp | plaintext | 3076035 | 0 | 0 | 0 | 39% |
| nethttp | json | 1236595 | 0 | 0 | 0 | 50% |
| nethttp | db | 780096 | 0 | 0 | 0 | 42% |
| nethttp | queries | 42354 | 0 | 0 | 0 | 4% |
| nethttp | fortunes | 758719 | 0 | 0 | 0 | 41% |
| nethttp | updates | 40509 | 0 | 0 | 0 | 4% |
| nethttp | cached | 1169164 | 0 | 0 | 0 | 49% |
| chi | plaintext | 3102320 | 0 | 0 | 0 | 39% |
| chi | json | 1221602 | 0 | 0 | 0 | 50% |
| chi | db | 784248 | 0 | 0 | 0 | 43% |
| chi | queries | 42204 | 0 | 0 | 0 | 4% |
| chi | fortunes | 756044 | 0 | 0 | 0 | 40% |
| chi | updates | 40142 | 0 | 0 | 0 | 4% |
| chi | cached | 1185510 | 0 | 0 | 0 | 49% |
| fasthttp | plaintext | 19956304 | 0 | 0 | 0 | 52% |
| fasthttp | json | 1306837 | 0 | 0 | 0 | 51% |
| fasthttp | db | 778361 | 0 | 0 | 0 | 43% |
| fasthttp | queries | 42292 | 0 | 0 | 0 | 4% |
| fasthttp | fortunes | 770560 | 0 | 0 | 0 | 42% |
| fasthttp | updates | 40573 | 0 | 0 | 0 | 4% |
| fasthttp | cached | 1248256 | 0 | 0 | 0 | 49% |
| gnet | plaintext | 19096112 | 0 | 0 | 0 | 52% |
| gnet | json | 1231450 | 0 | 0 | 0 | 50% |
