# TechEmpower run: wave3

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.5, pool 64 per server
- Load: 3 rounds (median shown), 256 connections, 2s warmup, 5s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6
- Commit: bc80c8b

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 | fletch-prefork req/s | fletch-prefork p50 | fletch-prefork p99 | fasthttp req/s | fasthttp p50 | fasthttp p99 | nethttp req/s | nethttp p50 | nethttp p99 | silverlining req/s | silverlining p50 | silverlining p99 | silverlining-prefork req/s | silverlining-prefork p50 | silverlining-prefork p99 |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 2,193,866 | 1.80 ms | 2.42 ms | 2,194,510 | 1.80 ms | 2.39 ms | 1,946,621 | 2.08 ms | 2.52 ms | 314,164 | 12.71 ms | 14.94 ms | 2,038,038 | 1.98 ms | 2.42 ms | 2,365,413 | 1.70 ms | 2.42 ms |
| json | 152,819 | 1.62 ms | 2.20 ms | 151,897 | 1.64 ms | 2.10 ms | 129,917 | 1.93 ms | 2.46 ms | 121,578 | 2.06 ms | 2.59 ms | 131,270 | 1.92 ms | 2.29 ms | 180,391 | 1.39 ms | 1.93 ms |
| db | 78,206 | 2.98 ms | 4.33 ms | 76,847 | 3.08 ms | 4.19 ms | 78,621 | 2.95 ms | 4.03 ms | 77,187 | 2.95 ms | 4.00 ms | 78,617 | 2.92 ms | 3.70 ms | 13,985 | 18.09 ms | 21.50 ms |
| queries | 20,074 | 10.49 ms | 112.20 ms | 19,837 | 10.62 ms | 112.20 ms | 4,148 | 53.48 ms | 157.29 ms | 4,183 | 52.43 ms | 157.29 ms | 4,154 | 52.95 ms | 157.29 ms | 768 | 314.57 ms | 348.13 ms |
| fortunes | 76,327 | 3.11 ms | 4.52 ms | 75,404 | 3.11 ms | 4.85 ms | 76,841 | 2.98 ms | 4.65 ms | 75,252 | 3.01 ms | 4.78 ms | 77,722 | 2.98 ms | 4.33 ms | 12,715 | 19.40 ms | 27.26 ms |
| updates | 14,992 | 14.42 ms | 116.39 ms | 15,199 | 14.16 ms | 116.39 ms | 4,000 | 55.57 ms | 159.38 ms | 3,998 | 55.05 ms | 159.38 ms | 3,986 | 55.05 ms | 159.38 ms | 717 | 352.32 ms | 390.07 ms |
| cached | 117,063 | 2.13 ms | 2.85 ms | 117,809 | 2.10 ms | 2.92 ms | 124,185 | 2.02 ms | 2.59 ms | 117,286 | 2.13 ms | 2.75 ms | 124,490 | 2.00 ms | 2.72 ms | 86,032 | 2.75 ms | 6.68 ms |

## Fletch throughput as a percentage of each server

| Workload | vs fletch-prefork | vs fasthttp | vs nethttp | vs silverlining | vs silverlining-prefork |
|---|--:|--:|--:|--:|--:|
| plaintext | 100% | 113% | 698% | 108% | 93% |
| json | 101% | 118% | 126% | 116% | 85% |
| db | 102% | 99% | 101% | 99% | 559% |
| queries | 101% | 484% | 480% | 483% | 2614% |
| fortunes | 101% | 99% | 101% | 98% | 600% |
| updates | 99% | 375% | 375% | 376% | 2092% |
| cached | 99% | 94% | 100% | 94% | 136% |

## Spread of req/s over rounds (min to max)

| Workload | fletch | fletch-prefork | fasthttp | nethttp | silverlining | silverlining-prefork |
|---|--:|--:|--:|--:|--:|--:|
| plaintext | 2,183,591 to 2,227,154 (3) | 2,167,473 to 2,194,714 (3) | 1,934,535 to 1,960,353 (3) | 309,210 to 315,440 (3) | 2,036,937 to 2,038,872 (3) | 2,363,104 to 2,379,930 (3) |
| json | 150,615 to 155,471 (3) | 150,317 to 154,051 (3) | 127,305 to 130,038 (3) | 120,312 to 123,770 (3) | 130,170 to 131,556 (3) | 180,378 to 180,605 (3) |
| db | 77,958 to 79,193 (3) | 76,832 to 76,957 (3) | 78,244 to 78,816 (3) | 75,522 to 77,324 (3) | 77,701 to 78,639 (3) | 13,913 to 14,045 (3) |
| queries | 19,375 to 20,281 (3) | 19,820 to 19,854 (3) | 4,145 to 4,149 (3) | 4,170 to 4,196 (3) | 4,153 to 4,171 (3) | 768 to 768 (3) |
| fortunes | 76,046 to 76,967 (3) | 75,163 to 75,794 (3) | 74,137 to 76,863 (3) | 74,360 to 75,415 (3) | 77,365 to 77,976 (3) | 12,477 to 12,868 (3) |
| updates | 14,790 to 15,209 (3) | 15,002 to 15,435 (3) | 3,927 to 4,004 (3) | 3,919 to 4,011 (3) | 3,966 to 3,995 (3) | 717 to 768 (3) |
| cached | 115,561 to 119,062 (3) | 116,953 to 119,497 (3) | 123,326 to 124,489 (3) | 117,231 to 118,576 (3) | 122,463 to 124,917 (3) | 85,407 to 86,362 (3) |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 10969366 | 0 | 0 | 0 | 51% |
| fletch | json | 764095 | 0 | 0 | 0 | 48% |
| fletch | db | 391030 | 0 | 0 | 0 | 39% |
| fletch | queries | 100373 | 0 | 0 | 0 | 9% |
| fletch | fortunes | 381636 | 0 | 0 | 0 | 41% |
| fletch | updates | 74962 | 0 | 0 | 0 | 8% |
| fletch | cached | 585317 | 0 | 0 | 0 | 47% |
| fletch-prefork | plaintext | 10972576 | 0 | 0 | 0 | 51% |
| fletch-prefork | json | 759491 | 0 | 0 | 0 | 48% |
| fletch-prefork | db | 384237 | 0 | 0 | 0 | 40% |
| fletch-prefork | queries | 99184 | 0 | 0 | 0 | 9% |
| fletch-prefork | fortunes | 377019 | 0 | 0 | 0 | 41% |
| fletch-prefork | updates | 75994 | 0 | 0 | 0 | 8% |
| fletch-prefork | cached | 589053 | 0 | 0 | 0 | 47% |
| fasthttp | plaintext | 9733136 | 0 | 0 | 0 | 51% |
| fasthttp | json | 649588 | 0 | 0 | 0 | 50% |
| fasthttp | db | 393106 | 0 | 0 | 0 | 41% |
| fasthttp | queries | 20739 | 0 | 0 | 0 | 4% |
| fasthttp | fortunes | 384204 | 0 | 0 | 0 | 41% |
| fasthttp | updates | 20002 | 0 | 0 | 0 | 4% |
| fasthttp | cached | 620929 | 0 | 0 | 0 | 49% |
| nethttp | plaintext | 1570827 | 0 | 0 | 0 | 38% |
| nethttp | json | 607890 | 0 | 0 | 0 | 50% |
| nethttp | db | 385936 | 0 | 0 | 0 | 39% |
| nethttp | queries | 20915 | 0 | 0 | 0 | 3% |
| nethttp | fortunes | 376269 | 0 | 0 | 0 | 38% |
| nethttp | updates | 19989 | 0 | 0 | 0 | 3% |
| nethttp | cached | 586434 | 0 | 0 | 0 | 49% |
| silverlining | plaintext | 10190240 | 0 | 0 | 0 | 52% |
| silverlining | json | 656349 | 0 | 0 | 0 | 50% |
| silverlining | db | 393089 | 0 | 0 | 0 | 41% |
| silverlining | queries | 20769 | 0 | 0 | 0 | 4% |
| silverlining | fortunes | 388610 | 0 | 0 | 0 | 41% |
| silverlining | updates | 19932 | 0 | 0 | 0 | 3% |
| silverlining | cached | 622452 | 0 | 0 | 0 | 48% |
| silverlining-prefork | plaintext | 11827088 | 0 | 0 | 0 | 36% |
| silverlining-prefork | json | 901963 | 0 | 0 | 0 | 46% |
| silverlining-prefork | db | 69926 | 0 | 0 | 0 | 5% |
| silverlining-prefork | queries | 3840 | 0 | 0 | 0 | 0% |
| silverlining-prefork | fortunes | 63577 | 0 | 0 | 0 | 5% |
| silverlining-prefork | updates | 3584 | 0 | 0 | 0 | 0% |
| silverlining-prefork | cached | 430161 | 0 | 0 | 0 | 14% |
