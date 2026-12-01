#!/usr/bin/env bash
# Real-time side-by-side: the unmodified Node collector and the Go collector
# run concurrently against replay-upstream.mjs (archived responses served at
# a virtual time), each with its own data dir and its own database in a
# throwaway local ClickHouse. Then: resource summary + semantic diff +
# ClickHouse row counts. No traffic leaves the machine.
#
#   collector-go/equiv/side-by-side.sh <workDir> <minutes> <virtualStartEpochMs> <miaDir> <vtDir>
#
# <workDir>/base: data dir with the GTFS schedule loaded (see run-replay-equiv.sh).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd); repo=$(cd "$here/../.." && pwd)
work=$(cd "$1" && pwd); minutes=$2; start=$3; mia=$4; vt=$5
port=${PORT:-18080}; chport=${CHPORT:-18123}; ch=treno-goequiv-ch
bin="$work/treno-collector"
(cd "$repo/collector-go" && CGO_ENABLED=1 go build -trimpath -o "$bin" ./cmd/treno-collector)
for side in node go; do
  rm -rf "$work/$side"; mkdir -p "$work/$side"; cp -r "$work/base" "$work/$side/data"
  rm -f "$work/$side/data/db/treno.db-wal" "$work/$side/data/db/treno.db-shm"
  touch "$work/$side/data/gtfs/trenord_gtfs.zip"   # fresh: no download at startup
  if [ -n "${NO_PROBES:-}" ]; then   # probes not due (prod steady state: they run weekly/monthly)
    sqlite3 "$work/$side/data/db/treno.db" "CREATE TABLE IF NOT EXISTS probe_results(kind TEXT NOT NULL, payload_json TEXT NOT NULL, created_at INTEGER NOT NULL); INSERT INTO probe_results VALUES('national-rail','{}',$start),('rapsodia-catalog','{}',$start);"
  fi
done
# throwaway ClickHouse (NOT the treno stack's), two databases
docker rm -f $ch >/dev/null 2>&1 || true
docker run -d --name $ch -p 127.0.0.1:$chport:8123 clickhouse/clickhouse-server:24-alpine >/dev/null
for i in $(seq 1 60); do curl -fs "http://127.0.0.1:$chport/ping" >/dev/null 2>&1 && break; sleep 1; done
for db in node go; do
  curl -fs "http://127.0.0.1:$chport/" --data-binary "CREATE DATABASE IF NOT EXISTS $db" >/dev/null
  docker exec -i $ch clickhouse-client --database $db --multiquery < "$repo/deploy/clickhouse-init/01_tables.sql"
done
node "$here/replay-upstream.mjs" --port $port --start "$start" --mia "$mia" --vt "$vt" --log "$work/upstream.log" --counts "$work/requests.json" & up=$!
sleep 2
secs=$((minutes * 60))
common=(TZ=UTC TRENO_MAX_TRACKED=${TRENO_MAX_TRACKED:-80} TRENO_REPLAY_CLOCK_START=$start TRENO_REPLAY_UPSTREAM=http://127.0.0.1:$port)
( cd "$repo" && env "${common[@]}" TRENO_USER_AGENT=treno-equiv-node TRENO_DATA_DIR="$work/node/data" TRENO_CLICKHOUSE_URL="http://127.0.0.1:$chport/node" \
    NODE_OPTIONS="--import=$here/node-replay-preload.mjs" npx tsx packages/collector/src/index.ts --duration=$secs > "$work/node/collector.log" 2>&1 ) & np=$!
( env "${common[@]}" TRENO_USER_AGENT=treno-equiv-go TRENO_DATA_DIR="$work/go/data" TRENO_CLICKHOUSE_URL="http://127.0.0.1:$chport/go" "$bin" --duration=$secs > "$work/go/collector.log" 2>&1 ) & gp=$!
node "$here/sample.mjs" "$work/resources.csv" node=$np go=$gp > "$work/resources.txt" & sp=$!
wait $np $gp || true
wait $sp || true
kill $up 2>/dev/null || true; sleep 1
echo "=== upstream requests per collector (stub counts, whole run)"
node -e 'const c=require(process.argv[1]);const h=(process.argv[2]/60);for(const [ua,e] of Object.entries(c)){console.log(`  ${ua.padEnd(18)} vt(andamento)=${e.vt} (${(e.vt/h).toFixed(0)}/h) autocomplete=${e.ac} probe(vt+ac)=${(e.probeVt??0)+(e.probeAc??0)} ALL-VT=${e.vt+e.ac+(e.probeVt??0)+(e.probeAc??0)} (${((e.vt+e.ac+(e.probeVt??0)+(e.probeAc??0))/h).toFixed(0)}/h) mia=${e.mia} (${(e.mia/h).toFixed(0)}/h) other=${e.other}`);console.log(`  ${"".padEnd(18)} VT header order: ${e.headerOrder}`)}' "$work/requests.json" "$minutes"
echo "=== resources (after 2 min warm-up)"; cat "$work/resources.txt"
echo "=== semantic diff"; node "$here/semantic-diff.mjs" "$work/node/data/db/treno.db" "$work/go/data/db/treno.db"
echo "=== ClickHouse rows per table (node | go)"
for t in train_runs train_observations train_stop_events predictions prediction_outcomes service_alerts source_snapshots; do
  n=$(curl -fs "http://127.0.0.1:$chport/?database=node" --data-binary "SELECT count() FROM $t"); g=$(curl -fs "http://127.0.0.1:$chport/?database=go" --data-binary "SELECT count() FROM $t")
  printf '  %-22s %8s | %8s\n' "$t" "$n" "$g"
done
echo "=== ClickHouse insert errors (system.query_log)"
curl -fs "http://127.0.0.1:$chport/" --data-binary "SYSTEM FLUSH LOGS" >/dev/null || true
curl -fs "http://127.0.0.1:$chport/" --data-binary "SELECT current_database, count() FROM system.query_log WHERE query_kind='Insert' AND type IN ('ExceptionBeforeStart','ExceptionWhileProcessing') GROUP BY 1" || true; echo '(no rows = no failed inserts)'
docker rm -f $ch >/dev/null
