#!/usr/bin/env bash
# Deterministic Node-vs-Go replay equivalence.
#
#   collector-go/equiv/run-replay-equiv.sh <workDir> <trace.jsonl> [modelFile]
#
# <workDir>/base must hold a data dir with the GTFS schedule loaded
# (npx tsx packages/gtfs/src/cli.ts with TRENO_DATA_DIR=<workDir>/base).
# Both sides start from a copy of it; outputs land in <workDir>/{node,go}.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=$(cd "$1" && pwd); trace=$(cd "$(dirname "$2")" && pwd)/$(basename "$2"); model=${3:-}
equiv_bin=${EQUIV_BIN:-$work/treno-equiv}
(cd "$repo/collector-go" && go build -o "$equiv_bin" ./cmd/treno-equiv)
for side in node go; do
  rm -rf "$work/$side"; mkdir -p "$work/$side"
  cp -r "$work/base" "$work/$side/data"
  rm -f "$work/$side/data/db/treno.db-wal" "$work/$side/data/db/treno.db-shm"
  if [ -n "$model" ]; then mkdir -p "$work/$side/data/models"; cp "$model" "$work/$side/data/models/residual-v1.json"; touch -d '2026-01-01' "$work/$side/data/models/residual-v1.json"; fi
done
export TZ=UTC
echo "--- node replay"; ( cd "$repo" && TRENO_DATA_DIR="$work/node/data" node "$here/measure.mjs" node npx tsx collector-go/equiv/node-replay.ts "$trace" "$work/node" )
echo "--- go replay";   ( TRENO_DATA_DIR="$work/go/data" node "$here/measure.mjs" go "$equiv_bin" replay "$trace" "$work/go" )
for side in node go; do node "$here/dump-db.mjs" "$work/$side/data/db/treno.db" > "$work/$side/db.tsv"; done
node "$here/compare.mjs" "$work/node" "$work/go"
