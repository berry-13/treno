# Go collector (`collector-go/`)

A drop-in Go port of `packages/collector` (the daemon started by
`npx tsx packages/collector/src/index.ts`). Same env vars, same data dir,
same SQLite schema and row contents, same ClickHouse rows, same CLI. The Node
collector stays the default; switching is one line in the stack (see
[Switching](#switching-and-rolling-back)).

Why: on zimacube the Node collector (image `sha-6e66d06`) sits at ~900 MB RSS
and ~6 % CPU. The measured Go numbers are in [Results](#results).

## 1. What the collector does

### Startup (`index.ts`)

1. `loadConfig()`: env vars below; creates `TRENO_DATA_DIR`.
2. `openTrenoDb()`: `<data>/db/treno.db`, PRAGMAs (WAL, `synchronous=NORMAL`,
   `foreign_keys`, `busy_timeout=5000`, `journal_size_limit=64 MiB`,
   `cache_size=-65536`, `analysis_limit=400`, `optimize=0x10002`), then
   `ensureGtfsTables`, `ensureAtmTables`, `ensureNormalizedTables`.
3. `ensureScheduleLoaded()`: uses `<data>/gtfs/trenord_gtfs.zip`, downloading
   `TRENO_GTFS_URL` if the file is missing or older than 12 h. Reloads the
   `gtfs_*` tables only when the zip's sha256 differs from the last
   `gtfs_feed_versions` row. A failed download or load is fatal (exit 1) only
   when the DB has no timetable yet; otherwise it is logged and the current
   one stays.
4. `--once`: tick, wait 30 s, tick, exit. Otherwise tick every 5 s until
   SIGINT/SIGTERM or `--duration=SEC`. `--watch=N,M` force-tracks numbers.

### Tick (every 5 s; ticks can overlap like `setInterval` + async)

| Step | Cadence / gate | Writes |
|---|---|---|
| Discovery: today's and yesterday's rail trips (GTFS) whose departure is within 90 min and arrival not older than `TRENO_RUN_COOLDOWN_MIN`; capped at `TRENO_MAX_TRACKED`, preferring runs nearest departure | 60 s (or every tick while nothing is tracked) | `train_runs` (INSERT OR IGNORE + enrich + `last_activity_at`) |
| Poll due runs, MIA and ViaggiaTreno independently. Interval: watch 25 s; >60 min to departure 5 min; >30 min 2 min; >10 min 1 min; otherwise 30 s; floor `TRENO_MIN_POLL_SEC`; stop after arrival + cooldown or when the fused status is arrived/cancelled | per run | see *Ingest* |
| A run is never re-queued for a source while its previous poll for that source is still pending | | |
| Source pause: skip a source while `provider_health.paused_until > now` or `consecutive_errors >= 5`; MIA 403/429 sets a 10 min pause | per poll | `provider_health` |
| Weather (Open-Meteo, 3 points) | 30 min, exponential backoff to 6 h, single-flight | memory only (feature) |
| ARPA rain gauges | 10 min, sensor list cached 24 h | memory only (feature) |
| Calendar: holidays (computed), San Siro fixtures (ESPN), strikes (`<data>/calendar/strikes.json`) | 24 h | `calendar_events` |
| Probes: national VT sample / RAPSODIA catalog | 7 d / 30 d (gate = `probe_results`) | `probe_results` (newest 20) |
| Trenord GTFS refresh (Go only): download, swap in one transaction, re-run discovery. A failed, empty or today-less feed keeps the current timetable | 24 h after the last download; 1 h after a failure | `gtfs_*`, `train_runs` (live runs moved to their new trip) |
| Warn when the timetable has no trains today (Go only) | 1 h | log only |
| Prune device watches | 24 h | `device_watches` |
| ATM static GTFS (only if `TRENO_ATM_STOPS` set) | 24 h | `atm_*` |
| Metro status (ATM) | 6 h | `service_alerts` (disrupted lines only) |
| Segment stats refresh (90-day lookback) | 10 min | `segment_stats` |
| ATM stop WaitMessages (only if `TRENO_ATM_STOPS` set) | 60 s | `source_snapshots`, `atm_stop_observations` |
| Summary log | 60 s | — |
| Untrack finished/expired runs | every tick | — |

### HTTP politeness (`providers/http.ts`)

Per-source FIFO gate: at most 2 requests in flight per source, at least
400 ms between admissions (1 s for zip downloads), 15 s timeout until headers,
up to 2 retries with `1000·attempt² + jitter` ms on 5xx or network errors,
4xx treated as final. Headers (undici, in this order, lowercase): `host`,
`connection: keep-alive`, `accept`, `user-agent: $TRENO_USER_AGENT`,
`accept-language: *`, `sec-fetch-mode: cors`, `accept-encoding: gzip, deflate`.

**Request rate.** The Go gate uses the same algorithm and the same 400 ms
spacing, and measured at the replay stub it sends the same number of
requests as the Node collector (30-min side-by-side, ViaggiaTreno backlogged,
no probe due: Node 8,966 VT req/h, Go 8,962; MIA 8,962 vs 8,926). The spacing
is configurable per source so a deployment can go slower without a rebuild:

| Env var (Go only) | Default | Source |
|---|---|---|
| `TRENO_VT_MIN_INTERVAL_MS` | 400 | ViaggiaTreno (andamentoTreno + autocomplete) |
| `TRENO_MIA_MIN_INTERVAL_MS` | 400 | Trenord MIA |

`TRENO_VT_MIN_INTERVAL_MS=470` gives ~15 % fewer ViaggiaTreno requests than
the Node collector (measured: 7,640/h).
ATM keeps 400 ms. Invalid values fall back to the default with a warning.

### Ingest of one poll result (one `BEGIN IMMEDIATE` transaction)

1. `putSnapshot`: sha256 of the body; if it differs from the entity's last
   `source_snapshots` row, write `<data>/raw/<source>/YYYY/MM/DD/<entity>_<fetchedAt>.json.zst`
   (UTC date of the fetch); always insert a `source_snapshots` row.
2. `provider_health` upsert (400/404 count as healthy entity misses).
3. Parse (MIA `mia-v1`, VT `vt-v1`) into the provider-neutral snapshot.
4. Resolve or create the canonical run, map the source key.
5. If the payload changed: quality flags (OUT_OF_ORDER / STALE_SOURCE /
   DELAY_JUMP), `train_observations`, `rail_locations`, source conflicts
   (`source_conflicts`, MIA vs VT > 120 s within 90 s, 5 min dedup).
6. Up to 10 provider alerts into `service_alerts` (content-hash dedup).
7. Stop events (`train_stop_events`, merge by run+stop, actuals never
   regress to NULL, provider stops aliased onto GTFS stops by normalized
   name), prediction outcomes for newly arrived stops, `segment_observation`.
8. Fuse state (trust table §77, status, confidence, quality) and predict:
   heuristic-v1, then the residual model from `<data>/models/residual-v1.json`
   (hot-reloaded on mtime change) when present; persist `train_state`;
   APNs pushes for watched runs; a `predictions` row when the estimate moved
   > 30 s or every 2 min.

Every SQLite insert of the mirrored tables also queues a ClickHouse row
(`train_runs`, `train_observations`, `train_stop_events`, `predictions`,
`prediction_outcomes`, `service_alerts`, `source_snapshots`), flushed per
table every 30 s or at 5000 rows, failed batches re-queued with backoff
(5 s → 5 min), at most 100k queued rows per table.

## 2. The contract (what other parts rely on)

Everything below is reproduced exactly by the Go port and checked by the
equivalence tooling in `collector-go/equiv/`.

* **Env vars:** `TRENO_DATA_DIR`, `TRENO_USER_AGENT` (sent verbatim; must stay
  without `https://` and `@` for the Akamai WAF), `TRENO_MAX_TRACKED`,
  `TRENO_RUN_COOLDOWN_MIN`, `TRENO_MIN_POLL_SEC`, `TRENO_GTFS_URL`,
  `TRENO_CLICKHOUSE_URL` (same URL conventions as `@clickhouse/client`:
  `user:pass@`, `/database`, `?ch_<setting>=`, `?http_header_<h>=`),
  `TRENO_ATM_STOPS`, `TRENO_RISK_NOTICE_CONFIG`, `TRENO_APNS_KEY_PATH`,
  `TRENO_APNS_KEY_ID`, `TRENO_APNS_TEAM_ID`, `TRENO_APNS_TOPIC`,
  `TRENO_APNS_SANDBOX`. Go-only additions: `TRENO_VT_MIN_INTERVAL_MS`,
  `TRENO_MIA_MIN_INTERVAL_MS` (gate spacing, see above). `TZ` and `HOME` are irrelevant to the Go binary
  (Europe/Rome is embedded).
* **CLI:** `--watch=`, `--duration=`, `--once`. Exit 1 with a
  `collector: fatal` log line on startup failure.
* **Data dir layout:** `db/treno.db` (+WAL), `gtfs/trenord_gtfs.zip`,
  `gtfs/atm_gtfs.zip`, `raw/<source>/YYYY/MM/DD/*.json.zst`,
  `models/residual-v1.json` (read), `calendar/strikes.json` (read).
* **SQLite:** identical DDL text (generated from the TS by
  `equiv/gen-schema.mjs`), identical row values and storage classes in every
  table the collector writes, including the JSON text of
  `train_state.state_json` and `predictions.features_json` (key order,
  number formatting), which the API, the trainer and the apps parse.
* **ClickHouse:** same tables, same JSONEachRow rows (DateTime64 values as
  ISO-8601 `Z` strings with `date_time_input_format=best_effort`), same
  per-table insertion order.
* **Health:** `provider_health` semantics (counters, `consecutive_errors`,
  `state` HEALTHY/DEGRADED/PAUSED, `paused_until`) and `probe_results` are what
  `/api/health` shows. The collector itself serves no HTTP and has no Docker
  healthcheck (compose disables it), in both implementations.
* **Logs:** the same one-JSON-object-per-line format and messages
  (`collector: summary`, `collector: state`, ...). The start line carries
  an extra `"impl":"go"` field.

### Deliberate differences

| | Node | Go | Why |
|---|---|---|---|
| raw `.json.zst` bytes | libzstd level 3 | klauspost/compress `SpeedBetterCompression`, no checksum | Pure Go. Decompressed payloads are identical; `source_snapshots.bytes` and file sizes differ: about 4 % smaller on the archived VT payloads, 1.6 % smaller on MIA. |
| Discovery writes | autocommit per statement | one transaction per pass | Same rows, far fewer WAL commits. |
| Probes | a new probe run can start every tick while one is still running | single-flight | The TS gate is the `probe_results` row written at the end of a run, so a slow national probe started duplicate runs (extra VT requests). |
| Shutdown | `process.exit` drops up to 30 s of queued ClickHouse rows | flushes the queue before exit | Only loses less. |
| `gtfs_stops` lookups | one query per stop per fusion | memoized until the timetable is swapped | The table only changes on a GTFS reload. |
| Trenord GTFS reload | only at startup | daily, while running | The feed expires; Node needs a restart to pick up the next one. |
| TLS / HTTP stack | undici | Go: own HTTP/1.1 writer on `net`/`crypto/tls` | Same header set, values, lowercase names **and undici's order** (checked by a raw-socket test and at the replay stub). The TLS fingerprint differs (MIA only). See *Risks*. |
| Gate spacing | 400 ms (hard-coded) | 400 ms by default, configurable per source | Same request rate as Node by default (measured within 0.1 %); see *HTTP politeness*. |

## 3. How equivalence was proven

`collector-go/equiv/` (see its README):

1. **Parsing:** every archived MIA and ViaggiaTreno response (72,277
   payloads from 2026-11-22 and 2026-11-28) parsed by the Node providers and
   by Go; the snapshot JSON and relevant hash are byte-identical.
   291 of them, plus synthetic edge cases, are committed as Node-recorded
   fixtures (`collector-go/testdata/parse-fixtures.jsonl.zst`) and checked by
   `go test`.
2. **GTFS load:** the Go loader builds a `gtfs_*` schema byte-identical to
   the Node loader's (493,392 rows).
3. **Deterministic replay:** a day of archived responses (2026-11-22, both
   sources, 126,943 poll results including synthetic unchanged re-polls,
   HTTP errors and truncated JSON) is fed through the real Node collector
   code (`storeMia`/`storeVt` + discovery + segment refresh, virtual clock)
   and through the Go collector, from the same GTFS database, with and
   without a residual model. The resulting SQLite databases (every table,
   typed values), the ClickHouse row streams and the raw snapshot trees are
   diffed.
4. **Real-time side-by-side:** both daemons run unmodified and concurrently
   against a local stub that serves the archive at a shifted clock, each
   with its own data dir and its own database in a throwaway ClickHouse; we
   compare resources and what each wrote. No traffic leaves the machine.

## 4. Plan / rollout

1. Merge: CI builds the image as before; the default CMD is still the Node
   collector. The image now also contains `/usr/local/bin/treno-collector`,
   and the slim `collector-go` target can be built with
   `docker build --target collector-go`.
2. Owner switches when ready (below). Watch `collector: summary` lines,
   `/api/health` provider states, and ClickHouse row growth for a day.
3. Once the Go collector has run for a while, the Node collector code can be
   deleted (the trainer/backtest scripts in `packages/collector` stay).

### Switching and rolling back

In the stack, change only the collector service's command, keeping image,
volumes, user, env:

```yaml
  collector:
    image: ghcr.io/berry-13/treno:<tag>
    command: ["treno-collector"]          # was: ["npx", "tsx", "packages/collector/src/index.ts"]
```

Roll back by restoring the old command. Both implementations read and write
the same files, so switching back and forth needs no migration. Never run
both against the same data dir at once (as with two Node collectors).

### Risks / things to watch on the first deploy

* **Akamai fingerprinting.** ViaggiaTreno (plain HTTP) receives the same
  request bytes as from undici: same UA, header names, values, case and
  order (verified at the stub), and the same request rate (8,962 vs 8,966
  VT requests/h). MIA is HTTPS and
  Go's TLS ClientHello differs from Node's. Watch for 403s in
  `provider_health` in the first hour; roll back if they appear.
* JS string edge cases the archive never contains (lone UTF-16 surrogates
  in provider JSON, the Turkish dotted İ in a location name) are approximated.

### Runtime environment (what the replay/stub could not see)

The first production switch (image `sha-ce48d6a`, 2026-12-01 16:33) crash-looped
on startup: `Get https://www.dati.lombardia.it/...: tls: failed to verify
certificate`. node:24-slim has no `/etc/ssl/certs` at all; Node never noticed
because it ships its own Mozilla roots, while Go uses the OS store. The
equivalence tooling ran everything against a plain-HTTP local stub, so no real
TLS chain was ever verified. Fixes and the review of the other environment
assumptions:

| Assumption | Status |
|---|---|
| **TLS roots** | The binary embeds `golang.org/x/crypto/x509roots/fallback` (Mozilla roots, used only when the OS has none), imported by the HTTP layer (`internal/providers/roots.go`), so every binary that makes requests has it. The default image now also installs `ca-certificates` (distroless already had them). |
| **Timezone data** | `time/tzdata` is embedded (`internal/core/rometime.go`); Europe/Rome resolves with no `/usr/share/zoneinfo`. `TZ` unset = UTC, the same as the Node containers (matters only for ISO strings without an offset, which `Date.parse` reads as local time). |
| **DNS** | Static `netgo` resolver: reads `/etc/resolv.conf` and `/etc/hosts` that Docker provides; no cgo/NSS needed. |
| **Proxies** | Ignored, like Node's `fetch`. The GTFS download now uses the providers' client too (it used `http.DefaultClient`, which honours `HTTP(S)_PROXY`, and Go's header order). |
| **HTTPS to MIA, GTFS, weather, ESPN, APNs** | All verified offline against the real chains (captured 2026-12-01: GlobalSign R46, ISRG X1, USERTrust, Actalis, DigiCert G3) by the self-check. |
| **User 1000:1000, `HOME=/tmp`** | The binary only writes under `TRENO_DATA_DIR`; SQLite temp files go to `/tmp` (present in both images). |
| **APNs** | Plain `net/http` HTTP/2 to Apple. Uses the same roots (USERTrust chain verified). |

`treno-collector --selfcheck` verifies, inside the image, the captured TLS
chains of every HTTPS host the collector uses, plus the Europe/Rome offsets.
`--selfcheck=online` also does a real DNS + HTTPS GET of `TRENO_GTFS_URL`
with the collector's own client. CI runs it in both images (amd64 and arm64)
as user 1000: as shipped, again with the system CA store hidden
(`SSL_CERT_FILE/SSL_CERT_DIR` pointing nowhere) to prove the embedded roots
carry it, and online. The `docker` workflow runs the online check on the
pushed image before its compose smoke test. **Before switching a stack,
run:**

```sh
docker run --rm ghcr.io/berry-13/treno:<tag> treno-collector --selfcheck=online
```

## Results

Measured on zimacube (12-core i5-1235U), 2026-11-30. All runs offline
against the live collector's archived responses of 2026-11-22 (MIA 7,010 +
ViaggiaTreno 56,684 payloads) and 2026-11-28 (MIA).

### Equivalence

| Check | Scope | Result |
|---|---|---|
| Parsing | 72,277 archived payloads (MIA + VT) | byte-identical snapshot JSON and relevant hashes |
| GTFS load | Trenord feed, 493,392 rows | identical `gtfs_*` tables |
| Deterministic replay, residual GBM model | full day: 126,943 poll results | every SQLite table identical (typed values, incl. `state_json`, `features_json`); 2,302,973 ClickHouse rows identical **in the same order**; 63,707 raw files with identical payloads |
| Deterministic replay, no model | 3,000 poll results | identical |
| Real-time side-by-side, 60 min, `TRENO_MAX_TRACKED=80` | both daemons concurrently | same runs (99.8 %), snapshot versions (97 %), observations (98 %), alerts (99 %), segments (99 %); "latest value" rows (final stop events, `train_state`) differ by which poll landed last before shutdown, as expected for two independent pollers. No errors, identical warnings, no ClickHouse insert failures. |

### Resources (60 min side-by-side, after a 2 min warm-up)

| | Node (tsx) | Go | |
|---|---|---|---|
| CPU, average | 3.33 % | 2.03 % | −39 % |
| CPU, p95 | 5.0 % | 2.8 % | |
| RSS, average / max | 580 / 657 MB | 119 / 128 MB | −80 % |
| Disk writes (`/proc/<pid>/io`) | 1,252 MB | 1,166 MB | −7 % |

Full-day deterministic replay (same work for both, no network): Node 663 s
CPU, Go 407 s CPU (−39 %).

### Behavioural notes from the side-by-side

* **Request rate (corrected).** The first side-by-side suggested Go sent
  ~18 % more ViaggiaTreno requests than Node (8,961 vs 7,614 by
  `provider_health` counts). Counting requests per client at the stub showed
  the cause: the Node collector's gate was running at the full 400 ms too,
  but ~1,300 of its VT slots per hour went to duplicate national-rail probe
  runs (see next point), which `provider_health` does not count. With no
  probe due — the production steady state, probes run weekly — the two are
  equal:

  | 30 min, probe not due | Node | Go (400 ms) |
  |---|---|---|
  | ViaggiaTreno requests (andamento + autocomplete) | 4,483 (8,966/h) | 4,481 (8,962/h) |
  | MIA requests | 4,481 | 4,463 |
  | VT request header order | `host,connection,accept,user-agent,accept-language,sec-fetch-mode,accept-encoding` | identical |

  With probes due (first hour after a fresh start), Node sent 8,976 VT
  requests/h including probe duplicates; Go at 470 ms sent 7,640/h.
* `probe_results`: Node wrote 20 rows in the hour (a new national probe
  started every tick while the previous one was still queued behind the VT
  backlog), Go wrote 2.
* Node's ClickHouse mirror lost its last ~30 s of rows at shutdown
  (`source_snapshots` 16,199 in CH vs 16,325 in SQLite); Go's matched SQLite
  exactly.
