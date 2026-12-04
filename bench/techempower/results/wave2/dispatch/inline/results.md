# TechEmpower run: inline

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 2 rounds (median shown), 256 connections, 2s warmup, 5s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6; fletch flags: -inline
- Commit: 0e43f6e, with uncommitted changes

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 |
|---|--:|--:|--:|
| plaintext | 2,192,222 | 1.80 ms | 2.46 ms |
| json | 143,699 | 1.74 ms | 2.46 ms |
| db | 37,097 | 6.42 ms | 15.73 ms |
| queries | 8,854 | 21.50 ms | 77.59 ms |
| fortunes | 35,185 | 4.33 ms | 17.30 ms |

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
| plaintext | 2,192,222 to 2,257,164 (2) |
| json | 143,699 to 152,771 (2) |
| db | 37,097 to 37,247 (2) |
| queries | 8,854 to 9,013 (2) |
| fortunes | 35,185 to 36,495 (2) |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 10961136 | 0 | 0 | 0 | 51% |
| fletch | json | 718504 | 0 | 0 | 0 | 49% |
| fletch | db | 185485 | 0 | 0 | 0 | 16% |
| fletch | queries | 44272 | 0 | 0 | 0 | 5% |
| fletch | fortunes | 175930 | 0 | 0 | 0 | 13% |
