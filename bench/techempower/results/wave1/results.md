# TechEmpower run: wave1

- Host: Apple M5 Pro, 18 CPUs, go1.27.4 darwin/arm64
- Postgres: postgres:17-alpine in Docker 29.8.2, tmpfs data, reached via container IP 192.168.215.2, pool 64 per server
- Load: 3 rounds (median shown), 256 connections, 3s warmup, 10s measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server 8, loadgen 6
- Commit: 85aa612 (the run wrote only its own results directory)

## Throughput and latency

| Workload | fletch req/s | fletch p50 | fletch p99 | nethttp req/s | nethttp p50 | nethttp p99 | chi req/s | chi p50 | chi p99 | fasthttp req/s | fasthttp p50 | fasthttp p99 | gnet req/s | gnet p50 | gnet p99 |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| plaintext | 298,700 | 13.37 ms | 15.99 ms | 305,298 | 13.11 ms | 15.34 ms | 305,233 | 13.11 ms | 15.47 ms | 1,918,101 | 2.10 ms | 2.69 ms | 1,889,682 | 2.10 ms | 2.69 ms |
| json | 120,787 | 2.08 ms | 2.62 ms | 120,203 | 2.10 ms | 2.65 ms | 120,156 | 2.10 ms | 2.59 ms | 123,986 | 2.02 ms | 2.65 ms | 119,602 | 2.08 ms | 2.72 ms |
| db | 76,644 | 2.98 ms | 4.26 ms | 74,167 | 3.08 ms | 4.33 ms | 75,512 | 3.01 ms | 4.33 ms | 77,079 | 3.05 ms | 3.96 ms | n/a | n/a | n/a |
| queries | 30,063 | 7.34 ms | 10.09 ms | 4,163 | 52.95 ms | 157.29 ms | 4,180 | 52.43 ms | 157.29 ms | 4,266 | 51.90 ms | 155.19 ms | n/a | n/a | n/a |
| fortunes | 73,756 | 3.08 ms | 4.72 ms | 73,535 | 3.15 ms | 4.85 ms | 71,829 | 3.15 ms | 5.05 ms | 76,374 | 3.05 ms | 4.52 ms | n/a | n/a | n/a |
| updates | 21,101 | 10.62 ms | 17.30 ms | 3,983 | 55.57 ms | 159.38 ms | 4,012 | 54.53 ms | 159.38 ms | 4,093 | 54.53 ms | 159.38 ms | n/a | n/a | n/a |
| cached | 107,771 | 2.33 ms | 3.83 ms | 112,483 | 2.23 ms | 3.01 ms | 113,168 | 2.20 ms | 3.21 ms | 116,694 | 2.16 ms | 2.79 ms | n/a | n/a | n/a |

## Fletch throughput as a percentage of each server

| Workload | vs nethttp | vs chi | vs fasthttp | vs gnet |
|---|--:|--:|--:|--:|
| plaintext | 98% | 98% | 16% | 16% |
| json | 100% | 101% | 97% | 101% |
| db | 103% | 101% | 99% | n/a |
| queries | 722% | 719% | 705% | n/a |
| fortunes | 100% | 103% | 97% | n/a |
| updates | 530% | 526% | 516% | n/a |
| cached | 96% | 95% | 92% | n/a |

## Spread of req/s over rounds (min to max)

| Workload | fletch | nethttp | chi | fasthttp | gnet |
|---|--:|--:|--:|--:|--:|
| plaintext | 288,404 to 299,379 (3) | 302,319 to 305,727 (3) | 302,923 to 305,472 (3) | 1,634,090 to 1,953,905 (3) | 1,862,884 to 1,901,427 (3) |
| json | 111,559 to 121,603 (3) | 119,866 to 120,462 (3) | 119,960 to 120,463 (3) | 114,430 to 127,553 (3) | 117,849 to 120,759 (3) |
| db | 71,650 to 76,835 (3) | 70,928 to 75,497 (3) | 74,036 to 77,547 (3) | 74,076 to 77,322 (3) | n/a |
| queries | 30,059 to 30,820 (3) | 4,096 to 4,243 (3) | 3,839 to 4,186 (3) | 4,246 to 4,393 (3) | n/a |
| fortunes | 72,944 to 74,818 (3) | 63,473 to 73,796 (3) | 66,525 to 72,118 (3) | 72,529 to 76,692 (3) | n/a |
| updates | 19,428 to 21,881 (3) | 3,965 to 4,053 (3) | 4,002 to 4,033 (3) | 4,080 to 4,132 (3) | n/a |
| cached | 103,324 to 108,483 (3) | 112,304 to 113,428 (3) | 109,715 to 115,443 (3) | 115,695 to 121,179 (3) | n/a |

## Run health (median round)

| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |
|---|---|--:|--:|--:|--:|--:|
| fletch | plaintext | 2987003 | 0 | 0 | 0 | 38% |
| fletch | json | 1207873 | 0 | 0 | 0 | 50% |
| fletch | db | 766444 | 0 | 0 | 0 | 40% |
| fletch | queries | 300636 | 0 | 0 | 0 | 14% |
| fletch | fortunes | 737564 | 0 | 0 | 0 | 41% |
| fletch | updates | 211007 | 0 | 0 | 0 | 12% |
| fletch | cached | 1077707 | 0 | 0 | 0 | 48% |
| nethttp | plaintext | 3052987 | 0 | 0 | 0 | 38% |
| nethttp | json | 1202033 | 0 | 0 | 0 | 49% |
| nethttp | db | 741669 | 0 | 0 | 0 | 40% |
| nethttp | queries | 41628 | 0 | 0 | 0 | 4% |
| nethttp | fortunes | 735356 | 0 | 0 | 0 | 40% |
| nethttp | updates | 39830 | 0 | 0 | 0 | 3% |
| nethttp | cached | 1124834 | 0 | 0 | 0 | 48% |
| chi | plaintext | 3052344 | 0 | 0 | 0 | 38% |
| chi | json | 1201565 | 0 | 0 | 0 | 49% |
| chi | db | 755125 | 0 | 0 | 0 | 40% |
| chi | queries | 41800 | 0 | 0 | 0 | 4% |
| chi | fortunes | 718295 | 0 | 0 | 0 | 38% |
| chi | updates | 40119 | 0 | 0 | 0 | 4% |
| chi | cached | 1131681 | 0 | 0 | 0 | 48% |
| fasthttp | plaintext | 19181024 | 0 | 0 | 0 | 51% |
| fasthttp | json | 1239862 | 0 | 0 | 0 | 50% |
| fasthttp | db | 770793 | 0 | 0 | 0 | 42% |
| fasthttp | queries | 42659 | 0 | 0 | 0 | 4% |
| fasthttp | fortunes | 763742 | 0 | 0 | 0 | 41% |
| fasthttp | updates | 40933 | 0 | 0 | 0 | 4% |
| fasthttp | cached | 1166944 | 0 | 0 | 0 | 48% |
| gnet | plaintext | 18896862 | 0 | 0 | 0 | 51% |
| gnet | json | 1196019 | 0 | 0 | 0 | 49% |
