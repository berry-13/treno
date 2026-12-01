# Node ↔ Go equivalence tooling

Nothing here ships in an image. Everything runs offline: inputs are the raw
responses the live collector archived (`<data>/raw/<source>/YYYY/MM/DD/*.json.zst`).
Run from the repo root after `npm ci`; Go ≥ 1.24 with a C compiler.

| Script | What it proves |
|---|---|
| `gen-schema.mjs` | Regenerates `internal/store/schema_gen.go` from the TypeScript `ensure*Tables` functions (DDL text byte-identical). CI fails if it drifts. |
| `node-parse-corpus.ts` + `treno-equiv parse` | Every archived payload parses to the same snapshot JSON + relevant hash. `cmp` the two outputs. |
| `make-parse-fixtures.ts` | Records the Node parser's output for a sample of payloads + edge cases → `testdata/parse-fixtures.jsonl.zst` (used by `go test`). |
| `gen-core-cases.ts` | Records JS reference values (Number→string, Rome DST conversions, `Math.round`, JSON escaping) → `testdata/core-cases.json`. |
| `treno-equiv loadgtfs` + `dump-db.mjs` (`FULL=1`) | The Go GTFS loader produces the same `gtfs_*` tables as `packages/gtfs`. |
| `make-trace.mjs`, `node-replay.ts`, `treno-equiv replay`, `compare.mjs`, `run-replay-equiv.sh` | **Deterministic replay**: a trace of archived poll results (plus synthetic unchanged re-polls, 404/503 and truncated JSON) is fed through the real post-fetch code of both collectors under a virtual clock; SQLite (all tables, typed values), ClickHouse rows (content and order) and raw files are diffed. `synthetic-model.mjs` adds a residual model so the GBM/stack/conformal path is covered. |
| `replay-upstream.mjs`, `node-replay-preload.mjs`, `sample.mjs`, `semantic-diff.mjs`, `side-by-side.sh` | **Real-time side-by-side**: both unmodified daemons run concurrently against a local stub serving the archive at a shifted clock (`TRENO_REPLAY_CLOCK_START`, `TRENO_REPLAY_UPSTREAM`; Node gets the same via `--import` preload), each with its own data dir and ClickHouse database (throwaway container). Reports CPU, RSS, disk writes and a semantic diff. |

```sh
# base data dir with the schedule
TRENO_DATA_DIR=$PWD/collector-go/.work/base npx tsx packages/gtfs/src/cli.ts
# deterministic replay of a whole archived day, with a residual model
node collector-go/equiv/make-trace.mjs --mia <miaDir> --vt <vtDir> > collector-go/.work/trace.jsonl
node collector-go/equiv/synthetic-model.mjs > collector-go/.work/model.json
collector-go/equiv/run-replay-equiv.sh collector-go/.work collector-go/.work/trace.jsonl collector-go/.work/model.json
# real-time side by side for 60 min at 2026-11-22 07:00 Rome
collector-go/equiv/side-by-side.sh collector-go/.work/sbs 60 1795327200000 <miaDir> <vtDir>
```

`TRENO_REPLAY_CLOCK_START` and `TRENO_REPLAY_UPSTREAM` are test hooks of the
Go binary; unset (production) they do nothing.
