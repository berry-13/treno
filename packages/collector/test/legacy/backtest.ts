// LEGACY ORACLE — verbatim copy of the pre-streaming implementation (git
// 6e66d06), changed only to take db/now as parameters and return instead of
// writing files / exiting. Tests assert the streaming code reproduces it.
/**
 * Offline backtester: replays scored heuristic-v1 predictions against every
 * model file in data/models/ — improvements measurable in seconds, not days.
 *   npm run backtest
 *
 * Also replays the §51 risk notice twice: the recorded-feature single-config
 * replay (the honest-claims gate) and a point-in-time threshold sweep of the
 * parameterized corridor generator (RiskNoticeConfig in heuristic.ts), so
 * conservative thresholds can be picked from real data instead of guesses.
 */
import type { Db } from '#core/db.ts';
import { applyResidual, type ResidualModel } from '../../src/model.ts';
import { extract } from './train.ts';
import {
  DEFAULT_RISK_NOTICE_CONFIG, PERSISTENCE_MAX_GAP_MS,
  aggregateRiskNoticeEvidence, effectiveEvidenceWindowMin, riskNoticeFires, riskNoticeScope,
  type RiskEvidenceTraversal, type RiskNoticeConfig, type RiskNoticeEvidence, type RiskNoticeStop,
} from '../../src/heuristic.ts';

const EDGES = [60, 120, 300, 600, 1800, 3600];

/** The honest-claims gate. A CONSTANT on purpose: tuning the evidence
 *  thresholds (RiskNoticeConfig) is the legitimate lever an operator has;
 *  moving the gate itself is not, so it lives here, not in any config. */
export const MIN_PRECISION_TARGET = 0.7;

export function replayModelsLegacy(db: Db, now: number, models: Array<{ name: string; model: ResidualModel }>): string[] {
  const rows = extract(db, now); // scored heuristic-v1 rows (train.ts owns the mapping)

  // one bucket per horizon edge: heuristic | operator | each model
  const buckets = EDGES.map(() => ({ heur: [] as number[], op: [] as number[], mods: models.map(() => [] as number[]) }));
  const horizonOf = (r: (typeof rows)[number]) =>
    r.features.schedArrEpoch != null ? Math.max(0, (r.features.schedArrEpoch - r.generatedAt) / 1000) : 3600;
  const bucketIdx = (h: number) => {
    const i = EDGES.findIndex((e) => h <= e);
    return i < 0 ? EDGES.length - 1 : i;
  };

  for (const r of rows) {
    const actualSec = r.features.ourP50 + r.label * 1000;
    const b = bucketIdx(horizonOf(r));
    const cell = buckets[b]!;
    cell.heur.push(Math.abs(r.label));
    if (r.operatorErrorSec != null) cell.op.push(Math.abs(r.operatorErrorSec));
    for (let m = 0; m < models.length; m++) {
      const p = applyResidual(models[m]!.model, r.features, r.features.ourP10, r.features.ourP50, r.features.ourP90);
      cell.mods[m]!.push(Math.abs((actualSec - p.p50) / 1000));
    }
  }

  const fmt = (xs: number[]) => (xs.length ? Math.round(xs.reduce((a, b) => a + b, 0) / xs.length) + 's (n=' + xs.length + ')' : '—');
  return ['rows ' + rows.length, ...buckets.map((c) => fmt(c.heur) + ' | ' + fmt(c.op) + ' | ' + c.mods.map(fmt).join(' | '))];
}

interface ReplayRow {
  features: { upstreamStopDelayedCount?: number | null };
  ourP50: number;
  schedArr: number | null;
  actualDelaySec: number; // actual arrival − schedule
}

/** Notice rule replayed on scored rows. Mirrors the API's riskNotice trigger. */
export function replayRiskNotices(db: Db): { rowsWithUpstream: number; fired: number; corroborated: number; actuallyLate: number; caught: number } {
  const rows = db.prepare(
    `SELECT p.our_p50, p.sched_arr_epoch, p.features_json, o.our_error_sec
     FROM predictions p JOIN prediction_outcomes o ON o.prediction_id = p.id
     WHERE p.features_json IS NOT NULL AND p.our_p50 IS NOT NULL AND o.our_error_sec IS NOT NULL
       AND p.sched_arr_epoch IS NOT NULL`,
  ).all() as Array<{ our_p50: number; sched_arr_epoch: number; features_json: string; our_error_sec: number }>;
  let rowsWithUpstream = 0, fired = 0, corroborated = 0, actuallyLate = 0, caught = 0;
  for (const r of rows) {
    let f: { upstreamStopDelayedCount?: number | null };
    try { f = JSON.parse(r.features_json) as { upstreamStopDelayedCount?: number | null }; } catch { continue; }
    if (f.upstreamStopDelayedCount == null) continue;
    rowsWithUpstream++;
    const actualDelaySec = Math.round((r.our_p50 + r.our_error_sec * 1000 - r.sched_arr_epoch) / 1000);
    const ourDelaySec = Math.round((r.our_p50 - r.sched_arr_epoch) / 1000);
    const wouldFire = f.upstreamStopDelayedCount >= 2 && ourDelaySec >= 60;
    if (actualDelaySec >= 120) {
      actuallyLate++;
      if (wouldFire) caught++;
    }
    if (wouldFire) {
      fired++;
      if (actualDelaySec >= 60) corroborated++;
    }
  }
  return { rowsWithUpstream, fired, corroborated, actuallyLate, caught };
}

// MARK: - §51 corridor-generator replay + threshold sweep

/** Widest window any swept config can ask for (90m grid peak-adaptive 1.5x). */
const MAX_EVIDENCE_WINDOW_MIN = 150;

export interface RiskReplayCounts {
  rows: number;
  fired: number;
  corroborated: number;
  actuallyLate: number;
  caught: number;
}

export interface SweepRowCtx {
  runId: number;
  asOf: number;
  ourP50DelaySec: number;
  actualDelaySec: number;
  scope: { segmentIds: string[]; nextStopId: string | null };
  /** traversals on the scope segments, entered_at within MAX window and at
   *  or before asOf (point-in-time: nothing after the prediction instant) */
  traversals: RiskEvidenceTraversal[];
  /** sched_dep epochs of cancelled trains at the next stop, ≤ asOf */
  cancelledDeps: number[];
  /** previous prediction of the same run within the persistence gap */
  prev: SweepRowCtx | null;
  /** per-window evidence cache (aggregate is config-free) */
  evidenceByWindow: Map<number, RiskNoticeEvidence>;
}

interface StopEventRow {
  run_id: number;
  stop_id: string;
  stop_sequence: number | null;
  sched_arr_epoch: number | null;
  sched_dep_epoch: number | null;
  actual_arr_epoch: number | null;
  actual_dep_epoch: number | null;
  cancelled: number | null;
}

function chunk<T>(xs: T[], n: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < xs.length; i += n) out.push(xs.slice(i, i + n));
  return out;
}

/**
 * Build the point-in-time evaluation set: every scored prediction row (or,
 * when §51 features exist, exactly the featured rows the single-config
 * replay uses — so both replays are directly comparable), with corridor
 * evidence reconstructed from segment_observation / train_stop_events as of
 * each row's generated_at. Stop events hold final actuals by backtest time;
 * "not yet served at t" is rebuilt by comparing final actuals to t, which
 * matches what the live rule saw as long as actuals are recorded once.
 */
function loadSweepRows(db: Db): { rows: SweepRowCtx[]; featuredRowsOnly: boolean; skippedNoStops: number; totalScored: number } {
  const featured = (getRowCount(db, `FROM predictions p JOIN prediction_outcomes o ON o.prediction_id = p.id
     WHERE p.features_json IS NOT NULL AND json_extract(p.features_json, '$.upstreamStopDelayedCount') IS NOT NULL
       AND p.our_p50 IS NOT NULL AND p.sched_arr_epoch IS NOT NULL AND o.our_error_sec IS NOT NULL`));
  const totalScored = getRowCount(db, `FROM predictions p JOIN prediction_outcomes o ON o.prediction_id = p.id
     WHERE p.our_p50 IS NOT NULL AND p.sched_arr_epoch IS NOT NULL AND o.our_error_sec IS NOT NULL`);
  const featuredRowsOnly = featured > 0;
  const raw = db.prepare(
    `SELECT p.run_id, p.generated_at, p.our_p50, p.sched_arr_epoch, o.our_error_sec
     FROM predictions p JOIN prediction_outcomes o ON o.prediction_id = p.id
     WHERE p.our_p50 IS NOT NULL AND p.sched_arr_epoch IS NOT NULL AND o.our_error_sec IS NOT NULL
       ${featuredRowsOnly ? "AND p.features_json IS NOT NULL AND json_extract(p.features_json, '$.upstreamStopDelayedCount') IS NOT NULL" : ''}
     ORDER BY p.run_id, p.generated_at`,
  ).all() as Array<{ run_id: number; generated_at: number; our_p50: number; sched_arr_epoch: number; our_error_sec: number }>;

  const runIds = [...new Set(raw.map((r) => r.run_id))];
  const stopsByRun = new Map<number, StopEventRow[]>();
  for (const part of chunk(runIds, 400)) {
    const ph = part.map(() => '?').join(',');
    const evs = db.prepare(
      `SELECT run_id, stop_id, stop_sequence, sched_arr_epoch, sched_dep_epoch, actual_arr_epoch, actual_dep_epoch, cancelled
       FROM train_stop_events WHERE run_id IN (${ph})`,
    ).all(...part) as unknown as StopEventRow[];
    for (const e of evs) {
      const list = stopsByRun.get(e.run_id) ?? [];
      list.push(e);
      stopsByRun.set(e.run_id, list);
    }
  }
  for (const [, list] of stopsByRun) {
    list.sort((a, b) => (a.stop_sequence ?? 0) - (b.stop_sequence ?? 0) || (a.sched_arr_epoch ?? 0) - (b.sched_arr_epoch ?? 0));
  }

  // per-run corridor traversals, fetched once over the run's own time span
  const rows: SweepRowCtx[] = [];
  let skippedNoStops = 0;
  let i = 0;
  while (i < raw.length) {
    const runId = raw[i]!.run_id;
    let j = i;
    while (j < raw.length && raw[j]!.run_id === runId) j++;
    const runRows = raw.slice(i, j);
    i = j;
    const stops = stopsByRun.get(runId);
    if (!stops || stops.length === 0) { skippedNoStops += runRows.length; continue; }
    const scopeStops: RiskNoticeStop[] = stops;
    const scopes = runRows.map((r) => riskNoticeScope(scopeStops, r.generated_at));
    const segIds = [...new Set(scopes.flatMap((s) => s.segmentIds))];
    const minAsOf = runRows.reduce((m, r) => Math.min(m, r.generated_at), Infinity);
    const maxAsOf = runRows.reduce((m, r) => Math.max(m, r.generated_at), -Infinity);
    const traversals = segIds.length > 0
      ? (db.prepare(
          `SELECT segment_id, entered_at, delay_delta_sec, entry_delay_sec, exit_delay_sec
           FROM segment_observation WHERE segment_id IN (${segIds.map(() => '?').join(',')})
           AND entered_at >= ? AND entered_at <= ? AND delay_delta_sec IS NOT NULL`,
        ).all(...segIds, minAsOf - MAX_EVIDENCE_WINDOW_MIN * 60_000, maxAsOf) as unknown as RiskEvidenceTraversal[])
      : [];
    for (let k = 0; k < runRows.length; k++) {
      const r = runRows[k]!;
      const scope = scopes[k]!;
      const since = r.generated_at - MAX_EVIDENCE_WINDOW_MIN * 60_000;
      const own = traversals.filter((t) => t.entered_at >= since && t.entered_at <= r.generated_at);
      rows.push({
        runId,
        asOf: r.generated_at,
        ourP50DelaySec: Math.round((r.our_p50 - r.sched_arr_epoch) / 1000),
        actualDelaySec: Math.round((r.our_p50 + r.our_error_sec * 1000 - r.sched_arr_epoch) / 1000),
        scope,
        traversals: own.filter((t) => scope.segmentIds.includes(t.segment_id)),
        cancelledDeps: [],
        prev: null,
        evidenceByWindow: new Map(),
      });
    }
  }

  // cancelled preceding trains at each row's next stop (global fetch, per-row filter)
  const nextStops = [...new Set(rows.map((r) => r.scope.nextStopId).filter((s): s is string => s != null))];
  if (nextStops.length > 0) {
    // reduce, not Math.min(...spread): 190k+ rows exceed the call-stack arg
    // limit and threw RangeError in the nightly sweep on the live DB
    const minAsOf = rows.reduce((m, r) => Math.min(m, r.asOf), Infinity);
    const maxAsOf = rows.reduce((m, r) => Math.max(m, r.asOf), -Infinity);
    const cancelled = new Map<string, number[]>();
    for (const part of chunk(nextStops, 400)) {
      const ph = part.map(() => '?').join(',');
      const cs = db.prepare(
        `SELECT stop_id, sched_dep_epoch FROM train_stop_events
         WHERE stop_id IN (${ph}) AND cancelled=1 AND actual_dep_epoch IS NULL
           AND sched_dep_epoch >= ? AND sched_dep_epoch <= ?`,
      ).all(...part, minAsOf - MAX_EVIDENCE_WINDOW_MIN * 60_000, maxAsOf) as Array<{ stop_id: string; sched_dep_epoch: number | null }>;
      for (const c of cs) {
        if (c.sched_dep_epoch == null) continue;
        const list = cancelled.get(c.stop_id) ?? [];
        list.push(c.sched_dep_epoch);
        cancelled.set(c.stop_id, list);
      }
    }
    for (const row of rows) {
      if (row.scope.nextStopId == null) continue;
      row.cancelledDeps = (cancelled.get(row.scope.nextStopId) ?? []).filter((d) => d <= row.asOf);
    }
  }

  // consecutive-refresh linkage for the persistence candidate
  for (let k = 1; k < rows.length; k++) {
    const prev = rows[k - 1]!;
    const cur = rows[k]!;
    if (prev.runId === cur.runId && cur.asOf > prev.asOf && cur.asOf - prev.asOf <= PERSISTENCE_MAX_GAP_MS) cur.prev = prev;
  }
  return { rows, featuredRowsOnly, skippedNoStops, totalScored };
}

function getRowCount(db: Db, fromWhere: string): number {
  return Number((db.prepare('SELECT COUNT(*) AS n ' + fromWhere).get() as { n: number }).n);
}

/** Evidence for a row at a window width (cached — the aggregate carries no config). */
function evidenceAt(row: SweepRowCtx, windowMin: number): RiskNoticeEvidence {
  let ev = row.evidenceByWindow.get(windowMin);
  if (!ev) {
    const since = row.asOf - windowMin * 60_000;
    const travs = row.traversals.filter((t) => t.entered_at >= since);
    const canc = row.cancelledDeps.filter((d) => d >= since).length;
    ev = aggregateRiskNoticeEvidence(travs, canc, windowMin);
    row.evidenceByWindow.set(windowMin, ev);
  }
  return ev;
}

/** Would the parameterized generator have fired this row? */
export function sweepRowFires(row: SweepRowCtx, cfg: RiskNoticeConfig): boolean {
  const evidence = evidenceAt(row, effectiveEvidenceWindowMin(cfg, row.asOf));
  let persisted: boolean | null = null;
  if (cfg.requirePersistence && row.prev != null) {
    const prevEv = evidenceAt(row.prev, effectiveEvidenceWindowMin(cfg, row.prev.asOf));
    persisted = prevEv.medianRuntimeDeltaSec != null && prevEv.medianRuntimeDeltaSec >= cfg.minMedianRuntimeDeltaSec;
  }
  return riskNoticeFires(evidence, row.ourP50DelaySec, cfg, persisted);
}

/** Replay counts for one config over the evaluation set. */
export function replayEvidence(rows: SweepRowCtx[], cfg: RiskNoticeConfig): RiskReplayCounts {
  let fired = 0, corroborated = 0, actuallyLate = 0, caught = 0;
  for (const row of rows) {
    const wouldFire = sweepRowFires(row, cfg);
    if (row.actualDelaySec >= 120) {
      actuallyLate++;
      if (wouldFire) caught++;
    }
    if (wouldFire) {
      fired++;
      if (row.actualDelaySec >= 60) corroborated++;
    }
  }
  return { rows: rows.length, fired, corroborated, actuallyLate, caught };
}

/** One config replayed over a db's evaluation set (fixture / ad-hoc use). */
export function replayRiskNoticeEvidenceOnDb(db: Db, cfg: RiskNoticeConfig): RiskReplayCounts {
  return replayEvidence(loadSweepRows(db).rows, cfg);
}

export interface SweepConfigResult {
  config: RiskNoticeConfig;
  label: string;
  counts: RiskReplayCounts;
}

export interface SweepOutcome {
  rowsEvaluated: number;
  /** true: only §51-featured rows (comparable with the single-config replay);
   *  false: no featured rows yet — machinery smoke on all scored rows */
  featuredRowsOnly: boolean;
  skippedNoStops: number;
  totalScored: number;
  defaultConfig: RiskNoticeConfig;
  defaultCounts: RiskReplayCounts;
  grid: SweepConfigResult[];
  toggles: SweepConfigResult[];
  firingFloor: number;
  chosen: { config: RiskNoticeConfig; label: string; reason: string } | null;
  closest: SweepConfigResult | null;
}

function labelFor(cfg: RiskNoticeConfig, suffix = ''): string {
  return `trains≥${cfg.minPrecedingTrains} · win ${cfg.evidenceWindowMin}m · Δmed≥${cfg.minMedianRuntimeDeltaSec}s${suffix}`;
}

/**
 * The sweep: a small grid over the three causal thresholds (count of
 * preceding trains, evidence window, median corridor runtime delta), plus
 * the candidate toggles at default thresholds, plus a chosen default picked
 * by a stated rule — never by relaxing the gate.
 */
export function sweepRiskNoticeThresholds(opts: { db: Db }): SweepOutcome {
  const ownDb = opts.db;
  try {
    const loaded = loadSweepRows(ownDb);
    const defaultConfig = { ...DEFAULT_RISK_NOTICE_CONFIG };
    const defaultCounts = replayEvidence(loaded.rows, defaultConfig);

    const grid: SweepConfigResult[] = [];
    for (const minPrecedingTrains of [2, 3, 4]) {
      for (const evidenceWindowMin of [20, 45, 90]) {
        for (const minMedianRuntimeDeltaSec of [60, 90, 120]) {
          const config: RiskNoticeConfig = { ...defaultConfig, minPrecedingTrains, evidenceWindowMin, minMedianRuntimeDeltaSec };
          grid.push({ config, label: labelFor(config), counts: replayEvidence(loaded.rows, config) });
        }
      }
    }
    const toggle = (name: string, patch: Partial<RiskNoticeConfig>): SweepConfigResult => {
      const config: RiskNoticeConfig = { ...defaultConfig, ...patch };
      return { config, label: labelFor(config, ' · ' + name), counts: replayEvidence(loaded.rows, config) };
    };
    const toggles = [
      toggle('persistence', { requirePersistence: true }),
      toggle('severe-weighting', { weightSevereEvidence: true }),
      toggle('adaptive-window', { adaptiveWindow: true }),
      toggle('all-candidates', { requirePersistence: true, weightSevereEvidence: true, adaptiveWindow: true }),
    ];

    const firingFloor = Math.max(1, Math.min(50, Math.round(loaded.rows.length * 0.01)));
    const precision = (r: SweepConfigResult): number | null => (r.counts.fired > 0 ? r.counts.corroborated / r.counts.fired : null);
    const eligible = grid.filter((r) => r.counts.fired >= firingFloor && (precision(r) ?? 0) >= MIN_PRECISION_TARGET);
    let chosen: SweepOutcome['chosen'] = null;
    if (eligible.length > 0) {
      // among gate-passing configs with enough firings: max recall, then the
      // most conservative thresholds (higher delta gate, higher train count,
      // shorter window) so ties resolve toward fewer, better notices
      const best = eligible.reduce((a, b) => {
        const ra = a.counts.actuallyLate > 0 ? a.counts.caught / a.counts.actuallyLate : 0;
        const rb = b.counts.actuallyLate > 0 ? b.counts.caught / b.counts.actuallyLate : 0;
        if (rb > ra) return b;
        if (rb < ra) return a;
        const da = a.config.minMedianRuntimeDeltaSec, dbv = b.config.minMedianRuntimeDeltaSec;
        if (dbv > da) return b;
        if (dbv < da) return a;
        if (b.config.minPrecedingTrains !== a.config.minPrecedingTrains) return b.config.minPrecedingTrains > a.config.minPrecedingTrains ? b : a;
        return b.config.evidenceWindowMin < a.config.evidenceWindowMin ? b : a;
      });
      chosen = {
        config: best.config,
        label: best.label,
        reason: `precision ${Math.round((precision(best) ?? 0) * 100)}% ≥ ${Math.round(MIN_PRECISION_TARGET * 100)}% gate at ${best.counts.fired} firings (floor ${firingFloor}), best recall ${best.counts.actuallyLate > 0 ? Math.round((best.counts.caught / best.counts.actuallyLate) * 100) + '%' : '—'} among gate-passing configs`,
      };
    }
    const closest = grid.filter((r) => r.counts.fired >= firingFloor).reduce<SweepConfigResult | null>((a, b) => {
      if (!a) return b;
      const pa = precision(a) ?? 0, pb = precision(b) ?? 0;
      if (pb > pa) return b;
      if (pb < pa) return a;
      return (precision(b) ?? 0) > (precision(a) ?? 0) ? b : a;
    }, null);

    return {
      rowsEvaluated: loaded.rows.length,
      featuredRowsOnly: loaded.featuredRowsOnly,
      skippedNoStops: loaded.skippedNoStops,
      totalScored: loaded.totalScored,
      defaultConfig,
      defaultCounts,
      grid,
      toggles,
      firingFloor,
      chosen,
      closest,
    };
  } finally {
    if (!opts.db) ownDb.close();
  }
}

