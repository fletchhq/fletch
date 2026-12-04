# TechEmpower run: handoff

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 2 rounds (median shown), 256 connections, 2s warmup, 5s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6
- Commit: 0e43f6e, with uncommitted changes

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 |
|---|--:|--:|--:|
| plaintext | 1,993,517 | 2.00 ms | 2.69 ms |
| json | 132,133 | 1.88 ms | 2.49 ms |
| db | 76,997 | 3.11 ms | 4.16 ms |
| queries | 19,534 | 10.75 ms | 112.20 ms |
| fortunes | 76,454 | 3.11 ms | 4.26 ms |

## Fletch throughput as a percentage of each server

| Workload |
|---|
| plaintext |
| json |
| db |
| queries |
| fortunes |

## Spread of req/s over rounds (min to max)

| Workload | fletch |
|---|--:|
| plaintext | 1,993,517 to 1,994,872 (2) |
| json | 132,133 to 132,385 (2) |
| db | 76,997 to 78,010 (2) |
| queries | 19,534 to 20,425 (2) |
| fortunes | 76,454 to 77,477 (2) |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 9967600 | 0 | 0 | 0 | 50% |
| fletch | json | 660668 | 0 | 0 | 0 | 48% |
| fletch | db | 384985 | 0 | 0 | 0 | 41% |
| fletch | queries | 97672 | 0 | 0 | 0 | 10% |
| fletch | fortunes | 382274 | 0 | 0 | 0 | 41% |
