#!/usr/bin/env bash
# Runs the TechEmpower workloads against Fletch and the reference servers on
# this machine, with an ephemeral postgres:17-alpine container, then
# profiles Fletch under each workload. Results land in $OUT.
#
# Settings (environment): ROUNDS DURATION WARMUP CONNS SERVERS WORKLOADS
# SERVER_PROCS LOADGEN_PROCS TFB_POOL PROFILE PROFILE_SECONDS OUT PG_PORT PORT
# FLETCH_FLAGS
set -euo pipefail
cd "$(dirname "$0")"

ROUNDS=${ROUNDS:-3}
DURATION=${DURATION:-10s}
WARMUP=${WARMUP:-3s}
CONNS=${CONNS:-256}
SERVERS=${SERVERS:-"fletch nethttp chi fasthttp gnet"}
WORKLOADS=${WORKLOADS:-"plaintext json db queries fortunes updates cached"}
SERVER_PROCS=${SERVER_PROCS:-8}
LOADGEN_PROCS=${LOADGEN_PROCS:-6}
PROFILE=${PROFILE:-1}
PROFILE_SECONDS=${PROFILE_SECONDS:-8}
PG_PORT=${PG_PORT:-55433}
FLETCH_FLAGS=${FLETCH_FLAGS:-}
OUT=${OUT:-results/$(date +%Y%m%d-%H%M%S)}
export TFB_POOL=${TFB_POOL:-64}

ADDR=127.0.0.1:${PORT:-8080}
PPROF=127.0.0.1:16060
PG_NAME=tfb-pg-$$
BIN=$OUT/bin
dsn() { echo "postgres://benchmarkdbuser:benchmarkdbpass@$1/hello_world?sslmode=disable"; }
export GOWORK=off CGO_ENABLED=0

server_pid=""
cleanup() {
	if [ -n "$server_pid" ]; then kill "$server_pid" 2>/dev/null || true; wait "$server_pid" 2>/dev/null || true; fi
	docker rm -f "$PG_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

mkdir -p "$BIN" "$OUT/profiles"
echo "building into $BIN"
go build -trimpath -o "$BIN/" ./cmd/fletchapp ./cmd/loadgen ./cmd/verify ./cmd/seed ./cmd/report \
	./refapps/nethttp ./refapps/chi ./refapps/fasthttp ./refapps/gnet ./refapps/silverlining
mv "$BIN/fletchapp" "$BIN/fletch"

echo "starting $PG_NAME"
docker run -d --rm --name "$PG_NAME" -p "127.0.0.1:$PG_PORT:5432" \
	-e POSTGRES_USER=benchmarkdbuser -e POSTGRES_PASSWORD=benchmarkdbpass -e POSTGRES_DB=hello_world \
	--tmpfs /var/lib/postgresql/data:rw,size=4g --shm-size=1g \
	postgres:17-alpine \
	-c max_connections=512 -c shared_buffers=1GB -c effective_cache_size=4GB \
	-c synchronous_commit=off -c fsync=off -c full_page_writes=off \
	-c checkpoint_timeout=1h -c max_wal_size=1GB -c min_wal_size=256MB -c wal_level=minimal -c max_wal_senders=0 \
	-c jit=off -c log_min_messages=fatal >/dev/null
for _ in $(seq 60); do
	if docker exec "$PG_NAME" pg_isready -h 127.0.0.1 -U benchmarkdbuser -d hello_world >/dev/null 2>&1; then break; fi
	sleep 1
done
# Prefer the container's own IP where the host can route to it (OrbStack,
# Linux): the published port goes through a userspace forwarder that
# caps the DB workloads well below what Postgres can serve.
pg_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$PG_NAME")
export TFB_DSN
if [ -n "$pg_ip" ] && TFB_DSN="$(dsn "$pg_ip:5432")&connect_timeout=2" "$BIN/seed" 2>/dev/null; then
	TFB_DSN=$(dsn "$pg_ip:5432")
	pg_route="container IP $pg_ip"
else
	TFB_DSN=$(dsn "127.0.0.1:$PG_PORT")
	"$BIN/seed"
	pg_route="published port 127.0.0.1:$PG_PORT"
fi
echo "postgres via $pg_route"

start_server() { # name [extra args]
	local name=$1; shift
	local bin=$name
	if [ "$name" = fletch ]; then set -- $FLETCH_FLAGS "$@"; fi
	if [ "$name" = fletch-prefork ]; then bin=fletch; set -- -prefork "$SERVER_PROCS" $FLETCH_FLAGS "$@"; fi
	if [ "$name" = silverlining-prefork ]; then bin=silverlining; set -- -prefork "$@"; fi
	GOMAXPROCS=$SERVER_PROCS "$BIN/$bin" -addr "$ADDR" "$@" >"$OUT/$name.log" 2>&1 &
	server_pid=$!
	for _ in $(seq 100); do
		if curl -sf -o /dev/null "http://$ADDR/plaintext"; then return; fi
		sleep 0.1
	done
	echo "$name did not start; log:" >&2
	cat "$OUT/$name.log" >&2
	exit 1
}

stop_server() {
	kill "$server_pid"; wait "$server_pid" 2>/dev/null || true
	server_pid=""
	# Prefork children notice the parent's exit within 100ms; wait for the port.
	for _ in $(seq 50); do curl -s -o /dev/null "http://$ADDR/plaintext" || break; sleep 0.1; done
}

pg_alive() {
	if [ "$(docker inspect -f '{{.State.Running}}' "$PG_NAME" 2>/dev/null)" != true ]; then
		echo "postgres container $PG_NAME is gone; aborting" >&2
		exit 1
	fi
}

supports() { # server workload
	[ "$1" != gnet ] || [ "$2" = plaintext ] || [ "$2" = json ]
}

load() { # workload [loadgen args]: run loadgen and print its JSON
	local w=$1; shift
	local path pipeline=1 expect=randomNumber
	case $w in
		plaintext) path=/plaintext; pipeline=16; expect="Hello, World!" ;;
		json) path=/json; expect="Hello, World!" ;;
		db) path=/db ;;
		queries) path="/queries?queries=20" ;;
		updates) path="/updates?queries=20" ;;
		fortunes) path=/fortunes; expect="Additional fortune added at request time." ;;
		cached) path="/cached-worlds?count=100" ;;
	esac
	GOMAXPROCS=$LOADGEN_PROCS "$BIN/loadgen" -url "http://$ADDR$path" -c "$CONNS" -p "$pipeline" \
		-expect "$expect" "$@"
}

: >"$OUT/raw.jsonl"
# Rounds interleave the servers, so slow drift on the host (thermals, the
# Docker VM) spreads over all of them instead of landing on one.
for round in $(seq "$ROUNDS"); do
	for s in $SERVERS; do
		docker exec "$PG_NAME" psql -q -U benchmarkdbuser -d hello_world -c 'VACUUM ANALYZE world' >/dev/null
		start_server "$s"
		list=""
		for w in $WORKLOADS; do supports "$s" "$w" && list="$list,$w"; done
		if [ "$round" = 1 ]; then
			"$BIN/verify" -url "http://$ADDR" -workloads "${list#,}" | sed "s/^/[$s] /"
		fi
		for w in $WORKLOADS; do
			supports "$s" "$w" || continue
			r=$(load "$w" -d "$DURATION" -w "$WARMUP")
			pg_alive
			echo "{\"round\":$round,\"server\":\"$s\",\"workload\":\"$w\",\"result\":$r}" >>"$OUT/raw.jsonl"
			echo "[round $round] [$s] $w: $r"
		done
		stop_server
	done
done

if [ "$PROFILE" = 1 ] && [[ " $SERVERS " == *" fletch "* ]]; then
	docker exec "$PG_NAME" psql -q -U benchmarkdbuser -d hello_world -c 'VACUUM ANALYZE world' >/dev/null
	start_server fletch -pprof "$PPROF"
	for w in $WORKLOADS; do
		p=$OUT/profiles/$w
		load "$w" -d "$((PROFILE_SECONDS + 2))s" -w "$WARMUP" >"$p.load.json" &
		lg=$!
		sleep "${WARMUP%s}"
		curl -sf -o "$p.cpu.pprof" "http://$PPROF/debug/pprof/profile?seconds=$PROFILE_SECONDS" &
		c1=$!
		curl -sf -o "$p.allocs.pprof" "http://$PPROF/debug/pprof/allocs?seconds=$PROFILE_SECONDS" &
		c2=$!
		wait "$c1" "$c2" "$lg"
		pg_alive
		go tool pprof -top -nodecount=40 "$BIN/fletch" "$p.cpu.pprof" >"$p.cpu.top.txt" 2>/dev/null
		go tool pprof -top -cum -nodecount=60 "$BIN/fletch" "$p.cpu.pprof" >"$p.cpu.cum.txt" 2>/dev/null
		go tool pprof -top -sample_index=alloc_space -nodecount=30 "$BIN/fletch" "$p.allocs.pprof" >"$p.alloc_space.top.txt" 2>/dev/null
		go tool pprof -top -sample_index=alloc_objects -nodecount=30 "$BIN/fletch" "$p.allocs.pprof" >"$p.alloc_objects.top.txt" 2>/dev/null
		echo "[profile] $w: $(cat "$p.load.json")"
	done
	stop_server
fi

header="# TechEmpower run: $(basename "$OUT")

- Host: $(sysctl -n machdep.cpu.brand_string 2>/dev/null || uname -m), $(getconf _NPROCESSORS_ONLN) CPUs, $(go version | cut -d' ' -f3-)
- Postgres: postgres:17-alpine in Docker $(docker version -f '{{.Server.Version}}' 2>/dev/null), tmpfs data, reached via $pg_route, pool $TFB_POOL per server
- Load: $ROUNDS rounds (median shown), $CONNS connections, $WARMUP warmup, $DURATION measured; plaintext pipelined 16 deep; queries=20, updates=20, count=100
- GOMAXPROCS: server $SERVER_PROCS, loadgen $LOADGEN_PROCS${FLETCH_FLAGS:+; fletch flags: $FLETCH_FLAGS}
- Commit: $(git rev-parse --short HEAD)$([ -z "$(git status --porcelain -- . ../.. ':!results')" ] || echo ', with uncommitted changes')"
"$BIN/report" -dir "$OUT" -header "$header"
echo "results: $OUT"
