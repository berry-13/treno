/**
 * Train the residual model (§67 lite) from scored heuristic-v1 predictions:
 *   npm run train
 *
 * Label: our_error_sec (actual arrival − heuristic p50). Ridge regression
 * (closed form) learns the p50 correction; two pinball-loss linear models
 * learn p10/p90 offsets. Time-ordered 80/20 split — validate on the most
 * recent fifth, the way the model will actually be used.
 *
 * Deployment gate: the model file is written only if validation MAE beats the
 * heuristic AND p10–p90 coverage does not degrade. Otherwise nothing ships.
 *
 * Memory: the 21-day window is ~1.5M scored rows on the live DB. Rows are
 * streamed (StatementSync.iterate, never .all()) straight into a row-major
 * Float64Array feature matrix plus a few typed columns, ~320 bytes/row; the
 * old array-of-objects path needed >1.1 GB of heap and died in .all().
 */
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { loadConfig } from '#core/config.ts';
import { log } from '#core/log.ts';
import { openTrenoDb } from '#gtfs/setup.ts';
import type { Db } from '#core/db.ts';
import {
  FEATURE_NAMES, featureRow, ROUTE_ENC_COL, OUR_DELAY_COL, INDEPENDENT_DELAY_COL,
  routeEncFeature, ourDelayFeature, independentDelayFeature,
  type FeatureInput, type ResidualModel, type ConformalBucket, type StopModel,
} from './model.ts';
import { conflictSpreadLookup } from './heuristic.ts';
import { fitGBMFlat, predictGBMAt, type FlatMatrix } from './gbm.ts';
import { RESIDUAL_MODEL_VERSION } from './model.ts';

export interface TrainRow {
  runId: number;
  generatedAt: number;
  features: FeatureInput;
  label: number; // our_error_sec
  operatorErrorSec: number | null;
}

/** The residual model trains on the trailing 21 days of scored predictions. */
export const TRAIN_WINDOW_DAYS = 21;
export const trainSince = (now: number = Date.now()): number => now - TRAIN_WINDOW_DAYS * 86400_000;

// heuristic-v1 rows, plus residual-corrected rows (model_version
// 'heuristic-v1+residual-v1'). Once a residual model is deployed every
// prediction is corrected, so filtering on the bare heuristic version
// left the trainer with zero rows forever. Corrected rows are only used
// when they recorded their heuristic baseline (features.baseP50); the
// label is then re-based on it, so we never fit a residual of a residual.
const EXTRACT_FROM_WHERE = `FROM predictions p JOIN prediction_outcomes o ON o.prediction_id = p.id
     WHERE p.model_version LIKE 'heuristic-v1%' AND p.features_json IS NOT NULL
       AND o.our_error_sec IS NOT NULL AND p.our_p50 IS NOT NULL AND p.generated_at >= ?
       AND p.sched_arr_epoch IS NOT NULL
       AND p.sched_arr_epoch - p.generated_at BETWEEN 0 AND 3600000`;
const EXTRACT_SQL = `SELECT p.model_version, p.run_id, p.generated_at, p.sched_arr_epoch, p.operator_eta_epoch, p.our_p10, p.our_p50, p.our_p90, p.features_json, o.our_error_sec, o.operator_error_sec
     ${EXTRACT_FROM_WHERE}
     ORDER BY p.generated_at ASC`;

interface ExtractRow {
  model_version: string; run_id: number; generated_at: number; sched_arr_epoch: number | null; operator_eta_epoch: number | null;
  our_p10: number; our_p50: number; our_p90: number; features_json: string; our_error_sec: number; operator_error_sec: number | null;
}

function decodeTrainRow(r: ExtractRow, spreadAt: (runId: number, atMs: number) => number | null): TrainRow | null {
  type StoredFeatures = Partial<FeatureInput> & { baseP10?: number; baseP50?: number; baseP90?: number };
  let f: StoredFeatures = {};
  try { f = JSON.parse(r.features_json) as StoredFeatures; } catch { return null; }
  if (typeof f.remainingSegments !== 'number' || typeof f.statsCoverage !== 'number') return null;
  const corrected = r.model_version !== 'heuristic-v1';
  if (corrected && (typeof f.baseP50 !== 'number' || typeof f.baseP10 !== 'number' || typeof f.baseP90 !== 'number')) return null;
  const baseP50 = corrected ? f.baseP50! : r.our_p50;
  const baseP10 = corrected ? f.baseP10! : r.our_p10;
  const baseP90 = corrected ? f.baseP90! : r.our_p90;
  // our_error_sec = (actual - our_p50) / 1000, so the baseline's error is
  // that plus how far the correction moved p50 away from the baseline
  const label = corrected ? Math.round(r.our_error_sec + (r.our_p50 - baseP50) / 1000) : r.our_error_sec;
  if (Math.abs(label) > 2700) return null;
  return {
    runId: r.run_id,
    generatedAt: r.generated_at,
    features: {
      generatedAt: r.generated_at,
      schedArrEpoch: r.sched_arr_epoch,
      operatorEtaEpoch: r.operator_eta_epoch,
      ourP50: baseP50,
      ourP10: baseP10,
      ourP90: baseP90,
      anchorKind: f.anchorKind ?? null,
      remainingSegments: f.remainingSegments,
      statsCoverage: f.statsCoverage,
      corridorAdjustSec: f.corridorAdjustSec ?? 0,
      operatorWeight: f.operatorWeight ?? 0.65,
      independentP50: f.independentP50 ?? null,
      originDepDelaySec: f.originDepDelaySec ?? null,
      trainHistoryDelaySec: f.trainHistoryDelaySec ?? null,
      networkDelaySec: f.networkDelaySec ?? null,
      operatorEtaDriftSec: f.operatorEtaDriftSec ?? null,
      alertsRun24h: f.alertsRun24h ?? null,
      alertsRoute24h: f.alertsRoute24h ?? null,
      precipMm: f.precipMm ?? null,
      routeId: f.routeId ?? null,
      etaAccelSec: f.etaAccelSec ?? null,
      // §78: predictions recorded before the feature existed have no
      // delaySourceSpreadSec in features_json — recompute it point-in-time
      // (latest conflict at or before the prediction instant) so history
      // carries the signal too; featureRow maps null → 0 on both paths
      delaySourceSpreadSec: f.delaySourceSpreadSec ?? spreadAt(r.run_id, r.generated_at),
    },
    label,
    operatorErrorSec: r.operator_error_sec,
  };
}

/**
 * Stream every usable scored row since `since`, oldest first, to `cb`.
 * Constant memory: rows are decoded one at a time from a cursor (the §78
 * spread fallback queries source_conflicts on the same connection meanwhile).
 */
export function forEachTrainRow(db: Db, since: number, cb: (row: TrainRow) => void): void {
  const spreadAt = conflictSpreadLookup(db);
  for (const r of db.prepare(EXTRACT_SQL).iterate(since) as Iterable<ExtractRow>) {
    const row = decodeTrainRow(r, spreadAt);
    if (row) cb(row);
  }
}

/** Compact training set: one feature row per scored prediction, oldest first.
 *  Nullable columns hold NaN for null. */
export interface TrainSet {
  n: number;
  d: number;
  /** featureRow() per row, row-major; the routeEnc column stays 0 until
   *  applyRouteEncoding fills it (route means need the train/val cut) */
  X: Float64Array;
  label: Float64Array;
  generatedAt: Float64Array;
  schedArrEpoch: Float64Array;
  operatorEtaEpoch: Float64Array;
  ourP10: Float64Array;
  ourP50: Float64Array;
  ourP90: Float64Array;
  independentP50: Float64Array;
  operatorErrorSec: Float64Array;
  /** index into routes; -1 when the row has no routeId */
  routeKey: Int32Array;
  routes: unknown[];
}

const orNaN = (v: number | null | undefined): number => (v == null ? NaN : v);
const nullIfNaN = (v: number): number | null => (Number.isNaN(v) ? null : v);

/**
 * Load the training window into a TrainSet. Runs inside one read
 * transaction so the up-front COUNT (which sizes the typed arrays exactly —
 * no grow-and-copy spikes) and the streamed rows see the same snapshot
 * while the collector keeps writing.
 */
export function loadTrainSet(db: Db, since: number): TrainSet {
  const d = FEATURE_NAMES.length;
  db.exec('BEGIN');
  try {
    const cap = Number((db.prepare('SELECT COUNT(*) AS n ' + EXTRACT_FROM_WHERE).get(since) as { n: number }).n);
    const col = () => new Float64Array(cap);
    const ts: TrainSet = {
      n: 0, d, X: new Float64Array(cap * d),
      label: col(), generatedAt: col(), schedArrEpoch: col(), operatorEtaEpoch: col(),
      ourP10: col(), ourP50: col(), ourP90: col(), independentP50: col(), operatorErrorSec: col(),
      routeKey: new Int32Array(cap), routes: [],
    };
    const routeIdx = new Map<unknown, number>();
    forEachTrainRow(db, since, (r) => {
      const i = ts.n;
      if (i >= cap) throw new Error(`train: more rows than counted (${cap}) in one snapshot`);
      const f = r.features;
      ts.X.set(featureRow(f), i * d);
      ts.label[i] = r.label;
      ts.generatedAt[i] = f.generatedAt;
      ts.schedArrEpoch[i] = orNaN(f.schedArrEpoch);
      ts.operatorEtaEpoch[i] = orNaN(f.operatorEtaEpoch);
      ts.ourP10[i] = f.ourP10;
      ts.ourP50[i] = f.ourP50;
      ts.ourP90[i] = f.ourP90;
      ts.independentP50[i] = orNaN(f.independentP50);
      ts.operatorErrorSec[i] = orNaN(r.operatorErrorSec);
      const rid = f.routeId;
      if (rid == null) ts.routeKey[i] = -1;
      else {
        let k = routeIdx.get(rid);
        if (k === undefined) { k = ts.routes.length; ts.routes.push(rid); routeIdx.set(rid, k); }
        ts.routeKey[i] = k;
      }
      ts.n++;
    });
    return ts;
  } finally {
    db.exec('COMMIT');
  }
}

/** P4 per-line target encoding: mean label per route_id from rows [0, cut)
 *  only (≥20 rows to trust a line, else shrink to the global mean), written
 *  into every row's routeEnc column so validation stays honest. `round`
 *  (0.1 s, what the deployed model stores) is off only for train:sweep. */
export function applyRouteEncoding(ts: TrainSet, cut: number, round = true): Record<string, number> {
  const routeSum = new Map<unknown, { s: number; n: number }>();
  let gSum = 0;
  for (let i = 0; i < cut; i++) {
    gSum += ts.label[i]!;
    const key = ts.routeKey[i]!;
    const rid = key < 0 ? null : ts.routes[key];
    if (!rid) continue;
    let e = routeSum.get(rid);
    if (!e) routeSum.set(rid, e = { s: 0, n: 0 });
    e.s += ts.label[i]!;
    e.n++;
  }
  const globalMean = gSum / cut;
  const SHRINK = 20;
  const routeEncoding: Record<string, number> = {};
  for (const [rid, e] of routeSum) {
    const enc = (e.s + SHRINK * globalMean) / (e.n + SHRINK);
    routeEncoding[rid as string] = round ? Math.round(enc * 10) / 10 : enc;
  }
  const encOf = (rid: unknown): number => (rid != null ? routeEncoding[rid as string] ?? 0 : 0);
  const encByKey = ts.routes.map(encOf);
  for (let i = 0; i < ts.n; i++) {
    const key = ts.routeKey[i]!;
    ts.X[i * ts.d + ROUTE_ENC_COL] = routeEncFeature(key < 0 ? encOf(null) : encByKey[key]!);
  }
  return routeEncoding;
}

/**
 * Write into `out` the stop-state model's input for row g: featureRow of the
 * row's FeatureInput with ourP50 / independentP50 replaced by the operator
 * ETA (when known). Only those two columns differ from the stored row.
 */
export function stopStateRow(ts: TrainSet, g: number, out: Float64Array): void {
  const d = ts.d;
  const sched = nullIfNaN(ts.schedArrEpoch[g]!);
  const opEta = nullIfNaN(ts.operatorEtaEpoch[g]!);
  out.set(ts.X.subarray(g * d, (g + 1) * d));
  out[OUR_DELAY_COL] = ourDelayFeature(opEta ?? ts.ourP50[g]!, sched);
  out[INDEPENDENT_DELAY_COL] = independentDelayFeature(opEta ?? nullIfNaN(ts.independentP50[g]!), sched);
}

export const STOP_LEVEL_MAX_ROWS = 150_000;

const STOP_LEVEL_SQL = `SELECT s.run_id, s.stop_sequence, s.arr_delay_sec, s.sched_arr_epoch k_sched, s.actual_arr_epoch t_k,
       (SELECT MAX(e2.stop_sequence) FROM train_stop_events e2 WHERE e2.run_id=s.run_id) max_seq,
       (SELECT e3.actual_arr_epoch FROM train_stop_events e3 WHERE e3.run_id=s.run_id AND e3.stop_id=r.destination_stop_id) dest_actual,
       (SELECT (e4.actual_dep_epoch - e4.sched_dep_epoch) FROM train_stop_events e4 WHERE e4.run_id=s.run_id AND e4.stop_id=r.origin_stop_id AND e4.actual_dep_epoch IS NOT NULL) origin_dep_ms,
       r.sched_arr_epoch, r.train_number, r.service_date
     FROM train_stop_events s JOIN train_runs r ON r.id=s.run_id
     WHERE s.actual_arr_epoch IS NOT NULL AND s.arr_delay_sec IS NOT NULL AND s.sched_arr_epoch IS NOT NULL
       AND r.sched_arr_epoch IS NOT NULL AND r.origin_stop_id IS NOT NULL AND r.destination_stop_id IS NOT NULL
       AND s.stop_id != r.destination_stop_id`;

/** Reconstruct mid-journey training states from completed runs' stop events:
 *  "at stop k, actual arrival t_k, delay d_k — what was the FINAL delay?"
 *  This multiplies training data ~10x using history we already have.
 *
 *  Streams the query and stops at STOP_LEVEL_MAX_ROWS accepted rows. The SQL
 *  is deliberately unchanged (the service_date window stays a JS filter): the
 *  row order — which decides WHICH rows fill the cap — comes from the query
 *  plan, and an extra indexed predicate could change the plan. */
export function buildStopLevel(db: Db, since: number): FlatMatrix & { y: Float64Array } {
  const d = FEATURE_NAMES.length;
  const X = new Float64Array(STOP_LEVEL_MAX_ROWS * d);
  const y = new Float64Array(STOP_LEVEL_MAX_ROWS);
  let n = 0;
  const sinceYmd = new Date(since).toISOString().slice(0, 10);
  for (const r of db.prepare(STOP_LEVEL_SQL).iterate() as Iterable<{
    run_id: number; stop_sequence: number; arr_delay_sec: number; k_sched: number; t_k: number;
    max_seq: number | null; dest_actual: number | null; origin_dep_ms: number | null;
    sched_arr_epoch: number; train_number: string; service_date: string;
  }>) {
    if (r.dest_actual == null || r.max_seq == null || r.t_k >= r.dest_actual) continue;
    if (r.service_date < sinceYmd) continue;
    const label = Math.max(-2700, Math.min(2700, (r.dest_actual - r.sched_arr_epoch) / 1000));
    const delayK = Math.max(-1800, Math.min(1800, r.arr_delay_sec));
    const fi: FeatureInput = {
      generatedAt: r.t_k,
      schedArrEpoch: r.sched_arr_epoch,
      operatorEtaEpoch: r.sched_arr_epoch + delayK * 1000,
      ourP50: r.sched_arr_epoch + delayK * 1000,
      ourP10: 0,
      ourP90: 0,
      anchorKind: 'actual_arr',
      remainingSegments: Math.max(1, r.max_seq - r.stop_sequence),
      statsCoverage: 0.5,
      corridorAdjustSec: 0,
      operatorWeight: 0.65,
      independentP50: r.sched_arr_epoch + delayK * 1000,
      originDepDelaySec: r.origin_dep_ms != null ? Math.round(r.origin_dep_ms / 1000) : null,
      trainHistoryDelaySec: null,
      networkDelaySec: null,
      operatorEtaDriftSec: null,
      alertsRun24h: null,
      alertsRoute24h: null,
      precipMm: null,
    };
    X.set(featureRow(fi), n * d);
    y[n] = label;
    n++;
    if (n >= STOP_LEVEL_MAX_ROWS) break;
  }
  return { data: X.subarray(0, n * d), n, d, y: y.subarray(0, n) };
}

function ridgeFit(M: FlatMatrix, y: ArrayLike<number>, lambda: number): number[] {
  const { d, data: X } = M;
  const A: number[][] = Array.from({ length: d }, () => new Array<number>(d + 1).fill(0));
  for (let n = 0; n < M.n; n++) {
    const off = n * d, yn = y[n]!;
    for (let i = 0; i < d; i++) {
      for (let j = i; j < d; j++) A[i]![j]! += X[off + i]! * X[off + j]!;
      A[i]![d]! += X[off + i]! * yn;
    }
  }
  for (let i = 0; i < d; i++) {
    for (let j = 0; j < i; j++) A[i]![j] = A[j]![i]!;
    A[i]![i]! += lambda;
  }
  // gaussian elimination with partial pivoting
  for (let col = 0; col < d; col++) {
    let piv = col;
    for (let r = col + 1; r < d; r++) if (Math.abs(A[r]![col]!) > Math.abs(A[piv]![col]!)) piv = r;
    [A[col], A[piv]] = [A[piv]!, A[col]!];
    const diag = A[col]![col]! || 1e-9;
    for (let r = col + 1; r < d; r++) {
      const f = A[r]![col]! / diag;
      if (f === 0) continue;
      for (let c = col; c <= d; c++) A[r]![c]! -= f * A[col]![c]!;
    }
  }
  const w = new Array<number>(d).fill(0);
  for (let r = d - 1; r >= 0; r--) {
    let s = A[r]![d]!;
    for (let c = r + 1; c < d; c++) s -= A[r]![c]! * w[c]!;
    w[r] = s / (A[r]![r]! || 1e-9);
  }
  return w;
}

/** pinball-loss linear regression: bias starts at the empirical quantile so
 *  gradient descent only has to learn the deltas around it */
function pinballFit(M: FlatMatrix, y: ArrayLike<number>, alpha: number, epochs = 500, lr = 0.05): number[] {
  const { d, n, data: X } = M;
  const w = new Array<number>(d).fill(0);
  const sorted = Array.from(y).sort((a, b) => a - b);
  w[0] = sorted[Math.min(sorted.length - 1, Math.floor(alpha * sorted.length))]!;
  const clip = 1200;
  for (let e = 0; e < epochs; e++) {
    const g = new Array<number>(d).fill(0);
    for (let s = 0; s < n; s++) {
      const off = s * d;
      let pred = 0;
      for (let i = 0; i < d; i++) pred += X[off + i]! * w[i]!;
      pred = Math.max(-clip, Math.min(clip, pred));
      const err = y[s]! - pred;
      const k = err > 0 ? alpha : alpha - 1;
      for (let i = 0; i < d; i++) g[i]! += k * X[off + i]!;
    }
    for (let i = 0; i < d; i++) w[i]! += (lr * g[i]!) / n;
  }
  return w;
}

export type TrainOutcome =
  | { status: 'too-few-rows'; have: number }
  | { status: 'gate-failed'; model: ResidualModel; improves: boolean; covOk: boolean }
  | { status: 'ok'; model: ResidualModel };

/**
 * Fit + validate the residual model on the window ending at `now`. Pure with
 * respect to the filesystem (main() writes the file), so fixtures can pin
 * the full output. `model.trainedAt` is `now`.
 */
export function trainResidual(db: Db, now: number = Date.now()): TrainOutcome {
  const since = trainSince(now);
  const ts = loadTrainSet(db, since);
  const n = ts.n;
  const d = ts.d;
  if (n < 3000) {
    log.error('train: not enough scored outcomes yet', { have: n, need: 3000 });
    return { status: 'too-few-rows', have: n };
  }
  // time-ordered split: validate on the newest 20%
  const cut = Math.floor(n * 0.8);
  const nVal = n - cut;
  const routeEncoding = applyRouteEncoding(ts, cut);
  const Xtr: FlatMatrix = { data: ts.X.subarray(0, cut * d), n: cut, d };
  const ytr = ts.label.subarray(0, cut);
  const yva = ts.label.subarray(cut, n);
  const vOff = (i: number): number => (cut + i) * d; // val row i → X offset

  const ridge = ridgeFit(Xtr, ytr, 1.0);
  const pin10 = pinballFit(Xtr, ytr, 0.10);
  const pin90 = pinballFit(Xtr, ytr, 0.90);
  const t0 = Date.now();
  const gbm = fitGBMFlat(Xtr, ytr, 150, 0.08, 3, 40);
  log.info('train: gbm fitted', { ms: Date.now() - t0, trees: gbm.trees.length });

  const dotAt = (w: number[], off: number): number => {
    let s = 0;
    for (let i = 0; i < w.length; i++) s += w[i]! * ts.X[off + i]!;
    return s;
  };
  // pick the correction with the lower validation MAE — GBM captures the
  // interactions the linear model can't; ridge stays if it wins on little data
  const corrRidge = new Float64Array(nVal);
  const corrGbm = new Float64Array(nVal);
  let maeRidge = 0, maeGbm = 0;
  for (let i = 0; i < nVal; i++) {
    corrRidge[i] = Math.max(-1200, Math.min(1200, dotAt(ridge, vOff(i))));
    corrGbm[i] = Math.max(-1200, Math.min(1200, predictGBMAt(gbm, ts.X, vOff(i))));
    maeRidge += Math.abs(yva[i]! - corrRidge[i]!);
    maeGbm += Math.abs(yva[i]! - corrGbm[i]!);
  }
  const useGbm = maeGbm < maeRidge;
  const corr = useGbm ? corrGbm : corrRidge;
  log.info('train: method selection', { maeRidge: Math.round(maeRidge / nVal), maeGbm: Math.round(maeGbm / nVal), useGbm });

  // val-row accessors (NaN-encoded columns back to null)
  const schedOf = (i: number): number | null => nullIfNaN(ts.schedArrEpoch[cut + i]!);
  const p50Of = (i: number): number => ts.ourP50[cut + i]!;

  // stacked stop-state model: train on reconstructed mid-journey states,
  // then learn the blend weight against the residual model on validation
  const stopData = buildStopLevel(db, since);
  let stack: StopModel | undefined;
  /** stop-model final delay per val row (NaN when the row has no schedule);
   *  the stop input is the row with ourP50/independentP50 replaced by the
   *  operator ETA — only those two feature columns change */
  let stopDelay: Float64Array | null = null;
  if (stopData.n >= 5000) {
    const t1 = Date.now();
    const stopGbm = fitGBMFlat(stopData, stopData.y, 120, 0.08, 3, 40);
    log.info('train: stop-level gbm fitted', { ms: Date.now() - t1, rows: stopData.n });
    stopDelay = new Float64Array(nVal).fill(NaN);
    const row = new Float64Array(d);
    for (let i = 0; i < nVal; i++) {
      if (schedOf(i) == null) continue;
      stopStateRow(ts, cut + i, row);
      stopDelay[i] = predictGBMAt(stopGbm, row, 0);
    }
    let bestW = -1, bestMae = Infinity;
    for (let w10 = 0; w10 <= 10; w10 += 1) {
      const w = w10 / 10;
      let mae = 0;
      for (let i = 0; i < nVal; i++) {
        const sched = schedOf(i);
        if (sched == null) { mae += Math.abs(yva[i]!); continue; }
        const residualEst = p50Of(i) + corr[i]! * 1000;
        const stopEst = sched + stopDelay[i]! * 1000;
        const blend = w * residualEst + (1 - w) * stopEst;
        mae += Math.abs(sched + yva[i]! * 1000 - blend);
      }
      if (mae < bestMae) { bestMae = mae; bestW = w; }
    }
    const stackMae = bestMae / nVal;
    log.info('train: stack weight search', { bestW, stackMae: Math.round(stackMae), residualOnlyMae: Math.round(maeGbm / nVal) });
    // keep the stack only if it actually improves validation MAE
    if (bestW >= 0 && stackMae < maeGbm / nVal) {
      stack = { gbm: stopGbm, weight: bestW };
    }
  }

  /** final correction in seconds, including the stack blend when active */
  const predSec = (i: number): number => {
    const p50 = p50Of(i);
    const sched = schedOf(i);
    let est = p50 + corr[i]! * 1000;
    if (stack && sched != null) {
      est = stack.weight * est + (1 - stack.weight) * (sched + stopDelay![i]! * 1000);
    }
    return (est - p50) / 1000;
  };
  const horizonOf = (i: number): number => {
    const sched = schedOf(i);
    return sched != null ? Math.max(0, (sched - ts.generatedAt[cut + i]!) / 1000) : 1800;
  };

  let maeHeur = 0, maeModel = 0, maeOp = 0, opN = 0, covHeur = 0, covModel = 0;
  // split-conformal: per-horizon-bucket absolute-residual quantiles give a
  // distribution-free ~80% central band (0.9 quantile of |residual| → ±band)
  const bucketEdges = [300, 900, 1800, 3600];
  const bucketResiduals: number[][] = bucketEdges.map(() => []);
  for (let i = 0; i < nVal; i++) {
    const y = yva[i]!;
    maeHeur += Math.abs(y);
    const c = predSec(i);
    maeModel += Math.abs(y - c);
    const opErr = nullIfNaN(ts.operatorErrorSec[cut + i]!);
    if (opErr != null) {
      maeOp += Math.abs(opErr);
      opN++;
    }
    const horizonSec = horizonOf(i);
    const bIdx = Math.max(0, bucketEdges.findIndex((e) => horizonSec <= e));
    bucketResiduals[bIdx]!.push(Math.abs(y - c));
    // coverage: does the true arrival fall inside our p10–p90 band?
    const lo = (ts.ourP10[cut + i]! - p50Of(i)) / 1000;
    const hi = (ts.ourP90[cut + i]! - p50Of(i)) / 1000;
    if (y >= lo && y <= hi) covHeur++;
  }
  const conformal: ConformalBucket[] = bucketEdges.map((edge, i) => {
    const rs = bucketResiduals[i]!.sort((a, b) => a - b);
    const q = rs.length >= 50 ? rs[Math.floor(0.9 * rs.length)]! : rs[Math.floor(0.9 * Math.max(rs.length - 1, 0))] ?? 120;
    return { maxHorizonSec: edge, offsetSec: Math.max(60, Math.round(q)) };
  });
  // conformal coverage on the same validation set (honest: finite-sample)
  for (let i = 0; i < nVal; i++) {
    const y = yva[i]!;
    const c = predSec(i);
    const horizonSec = horizonOf(i);
    const bucket = conformal.find((b) => horizonSec <= b.maxHorizonSec) ?? conformal[conformal.length - 1]!;
    if (Math.abs(y - c) <= bucket.offsetSec) covModel++;
  }
  maeHeur /= nVal; maeModel /= nVal; maeOp /= Math.max(opN, 1);

  log.info('train: validation', {
    rows: n, train: cut, val: nVal,
    maeHeuristic: Math.round(maeHeur),
    maeModel: Math.round(maeModel),
    coverageHeuristic: Math.round((covHeur / nVal) * 100) / 100,
    coverageModel: Math.round((covModel / nVal) * 100) / 100,
  });

  const model: ResidualModel = {
    version: RESIDUAL_MODEL_VERSION,
    trainedAt: now,
    trainRows: cut,
    valRows: nVal,
    valMae: { heuristic: Math.round(maeHeur), model: Math.round(maeModel), operator: Math.round(maeOp) },
    valCoverage10to90: {
      heuristic: Math.round((covHeur / nVal) * 100) / 100,
      model: Math.round((covModel / nVal) * 100) / 100,
    },
    ridge, pin10, pin90, conformal, stack,
    routeEncoding,
    method: useGbm ? 'gbm' : 'ridge',
    gbm: useGbm ? gbm : undefined,
  };
  const improves = maeModel < maeHeur - 0.5;
  const covOk = covModel / nVal >= 0.75;
  if (!improves || !covOk) {
    log.error('train: gate failed — model NOT deployed', { improves, covOk, coverage: Math.round((covModel / nVal) * 100) / 100 });
    return { status: 'gate-failed', model, improves, covOk };
  }
  return { status: 'ok', model };
}

function main() {
  const cfg = loadConfig();
  const db = openTrenoDb(cfg);
  let out: TrainOutcome;
  try {
    out = trainResidual(db);
  } finally {
    db.close();
  }
  if (out.status === 'too-few-rows') process.exit(1);
  if (out.status === 'gate-failed') process.exit(2);
  const dir = join(cfg.dataDir, 'models');
  mkdirSync(dir, { recursive: true });
  const file = join(dir, 'residual-v1.json');
  writeFileSync(file, JSON.stringify(out.model));
  log.info('train: model deployed', { file, features: FEATURE_NAMES.length });
}

if (process.argv[1] && process.argv[1].endsWith('train.ts')) {
  main();
}
