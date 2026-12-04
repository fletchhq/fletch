# TechEmpower run: goroutine

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 2 rounds (median shown), 256 connections, 2s warmup, 5s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6; fletch flags: -reactor=false
- Commit: 0e43f6e, with uncommitted changes

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 |
|---|--:|--:|--:|
| plaintext | 1,910,028 | 2.10 ms | 2.65 ms |
| json | 129,439 | 1.93 ms | 2.36 ms |
| db | 79,492 | 2.92 ms | 3.96 ms |
| queries | 20,267 | 10.22 ms | 112.20 ms |
| fortunes | 76,585 | 2.95 ms | 4.46 ms |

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
| plaintext | 1,910,028 to 1,988,054 (2) |
| json | 129,439 to 130,940 (2) |
| db | 79,492 to 80,054 (2) |
| queries | 20,267 to 20,310 (2) |
| fortunes | 76,585 to 78,428 (2) |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 9550203 | 0 | 0 | 0 | 51% |
| fletch | json | 647201 | 0 | 0 | 0 | 51% |
| fletch | db | 397462 | 0 | 0 | 0 | 42% |
| fletch | queries | 101334 | 0 | 0 | 0 | 11% |
| fletch | fortunes | 382924 | 0 | 0 | 0 | 42% |
