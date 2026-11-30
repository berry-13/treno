/**
 * Residual model on top of heuristic-v1 (§67 lite): a regularized linear
 * correction of our p50 plus pinball-learned p10/p90 offsets. Shared feature
 * extraction lives here so training (train.ts) and serving (pipeline) can
 * never skew apart.
 *
 * The model only drives predictions if train.ts validated that it beats the
 * heuristic on held-out data — the file simply isn't written otherwise.
 */
import { existsSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';
import { loadConfig } from '#core/config.ts';
import { log } from '#core/log.ts';
import { predictGBM, type GBMForest } from './gbm.ts';
import { romeHourLocale } from '#core/time.ts';

export const RESIDUAL_MODEL_VERSION = 'heuristic-v1+residual-v1';

/** Raw inputs available at both train time and serving time. */
export interface FeatureInput {
  generatedAt: number;
  schedArrEpoch: number | null;
  operatorEtaEpoch: number | null;
  ourP50: number;
  ourP10: number;
  ourP90: number;
  anchorKind: string | null;
  remainingSegments: number;
  statsCoverage: number;
  corridorAdjustSec: number;
  operatorWeight: number;
  independentP50: number | null;
  originDepDelaySec: number | null;
  trainHistoryDelaySec: number | null;
  networkDelaySec: number | null;
  operatorEtaDriftSec: number | null;
  alertsRun24h: number | null;
  alertsRoute24h: number | null;
  precipMm: number | null;
  // added 2026-09-18 — optional so pre-event features_json rows still decode;
  // featureRow treats absent as "no event / no queue"
  strikeActive?: number | null;
  eventHoursToStart?: number | null;
  holiday?: number | null;
  upstreamStopMaxDelaySec?: number | null;
  upstreamStopDelayedCount?: number | null;
  // added 2026-09-19 (P4): per-line target encoding value (mean residual sec,
  // out-of-fold at train time) and 2nd-order operator-ETA acceleration
  routeId?: string | null;
  routeEncSec?: number | null;
  etaAccelSec?: number | null;
  // added 2026-09-23 (§78): latest materialized MIA-vs-ViaggiaTreno delay
  // disagreement (source_conflicts.spread_seconds) at or before the
  // prediction instant — 0 when the sources agree; featureRow treats absent
  // (pre-feature rows) as 0 too
  delaySourceSpreadSec?: number | null;
}

export const FEATURE_NAMES = [
  'bias',
  'logHorizon',
  'operatorDelay',
  'ourDelay',
  'independentDelay',
  'operatorWeight',
  'statsCoverage',
  'logSegments',
  'corridorAdjust',
  'anchorActual',
  'anchorNone',
  'hourSin',
  'hourCos',
  'peak',
  'originDepDelay',
  'trainHistoryDelay',
  'networkDelay',
  'etaDrift',
  'alertsRun',
  'alertsRoute',
  'precip',
  // appended 2026-09-18 (append-only: older model files keep working — dot()
  // iterates the stored coefficient length and GBM trees reference stored indices)
  'strikeActive',
  'eventHours',
  'holiday',
  'upstreamMaxDelay',
  'upstreamDelayed',
  'routeEnc',
  'etaAccel',
  // appended 2026-09-23 (§78) — same append-only contract
  'sourceSpread',
] as const;

const cap = (v: number, lim: number): number => Math.max(-lim, Math.min(lim, v));

/** Column of FEATURE_NAMES that featureRow fills from routeEncSec. The
 *  trainer builds rows before the per-line encoding is known and patches
 *  this column afterwards with routeEncFeature (same expression). */
export const ROUTE_ENC_COL = FEATURE_NAMES.indexOf('routeEnc');
/** Columns that depend on ourP50 / independentP50 (the stop-state model
 *  re-derives them from a row; see ourDelayFeature / independentDelayFeature). */
export const OUR_DELAY_COL = FEATURE_NAMES.indexOf('ourDelay');
export const INDEPENDENT_DELAY_COL = FEATURE_NAMES.indexOf('independentDelay');

export function routeEncFeature(routeEncSec: number | null | undefined): number {
  return cap(routeEncSec ?? 0, 600) / 300;
}

export function ourDelayFeature(ourP50: number, schedArrEpoch: number | null): number {
  const ourDelay = schedArrEpoch != null ? cap((ourP50 - schedArrEpoch) / 1000, 1800) : 0;
  return ourDelay / 600;
}

export function independentDelayFeature(independentP50: number | null, schedArrEpoch: number | null): number {
  const indepDelay = independentP50 != null && schedArrEpoch != null ? cap((independentP50 - schedArrEpoch) / 1000, 1800) : 0;
  return indepDelay / 600;
}

export function featureRow(x: FeatureInput): number[] {
  const horizonSec = x.schedArrEpoch != null ? Math.max(0, (x.schedArrEpoch - x.generatedAt) / 1000) : 1800;
  const opDelay = x.operatorEtaEpoch != null && x.schedArrEpoch != null ? cap((x.operatorEtaEpoch - x.schedArrEpoch) / 1000, 1800) : 0;
  const hourRome = romeHourLocale(new Date(x.generatedAt));
  const hour = Number(hourRome) || 12;
  const peak = (hour >= 7 && hour < 9) || (hour >= 16 && hour < 19) ? 1 : 0;
  return [
    1,
    Math.log1p(horizonSec) / 8,
    opDelay / 600,
    ourDelayFeature(x.ourP50, x.schedArrEpoch),
    independentDelayFeature(x.independentP50, x.schedArrEpoch),
    x.operatorWeight,
    x.statsCoverage,
    Math.log1p(x.remainingSegments) / 3,
    cap(x.corridorAdjustSec, 600) / 300,
    x.anchorKind === 'actual_dep' || x.anchorKind === 'actual_arr' ? 1 : 0,
    x.anchorKind == null ? 1 : 0,
    Math.sin((2 * Math.PI * hour) / 24),
    Math.cos((2 * Math.PI * hour) / 24),
    peak,
    cap(x.originDepDelaySec ?? 0, 1800) / 600,
    cap(x.trainHistoryDelaySec ?? 0, 1800) / 600,
    cap(x.networkDelaySec ?? 0, 900) / 300,
    cap(x.operatorEtaDriftSec ?? 0, 600) / 300,
    Math.min(x.alertsRun24h ?? 0, 10) / 5,
    Math.min(x.alertsRoute24h ?? 0, 10) / 5,
    Math.min(x.precipMm ?? 0, 10) / 5,
    // no nearby event encodes as the cap (24h) — same side as "far away"
    x.strikeActive ?? 0,
    cap(x.eventHoursToStart ?? 24, 24) / 24,
    x.holiday ?? 0,
    cap(x.upstreamStopMaxDelaySec ?? 0, 1800) / 600,
    Math.min(x.upstreamStopDelayedCount ?? 0, 10) / 5,
    routeEncFeature(x.routeEncSec),
    cap(x.etaAccelSec ?? 0, 1200) / 600,
    cap(x.delaySourceSpreadSec ?? 0, 1800) / 600,
  ];
}

export interface ConformalBucket {
  /** predictions with horizonSec <= maxHorizonSec use this band half-width */
  maxHorizonSec: number;
  offsetSec: number;
}

export interface StopModel {
  /** boosted trees predicting FINAL arrival delay (sec) from a mid-journey
   *  state — trained on reconstructed stop-level history */
  gbm: GBMForest;
  /** blend: w·residualEstimate + (1−w)·stopModelEstimate, learned on val */
  weight: number;
}

export interface ResidualModel {
  version: string;
  trainedAt: number;
  trainRows: number;
  valRows: number;
  valMae: { heuristic: number; model: number; operator: number };
  valCoverage10to90: { heuristic: number; model: number };
  ridge: number[];
  pin10: number[];
  pin90: number[];
  /** split-conformal band half-widths per horizon bucket (80% central) */
  conformal?: ConformalBucket[];
  /** 'gbm' when the boosted trees beat the ridge on validation */
  method?: 'ridge' | 'gbm';
  gbm?: GBMForest;
  stack?: StopModel;
  /** P4 per-line target encoding: mean residual (sec) per route_id from the
   *  TRAIN window — serving looks the run's route up here (0 = unknown) */
  routeEncoding?: Record<string, number>;
}

let cached: { file: string; mtime: number; model: ResidualModel | null } | null = null;

/** Lazily loads data/models/residual-v1.json, refreshing on mtime change so a
 *  retrain is picked up by the running collector within minutes. */
export function getResidualModel(): ResidualModel | null {
  const file = join(loadConfig().dataDir, 'models', 'residual-v1.json');
  try {
    const mtime = statSync(file).mtimeMs;
    if (cached && cached.file === file && cached.mtime === mtime) return cached.model;
    const model = JSON.parse(readFileSync(file, 'utf8')) as ResidualModel;
    cached = { file, mtime, model };
    log.info('residual model loaded', { version: model.version, valMae: model.valMae });
    return model;
  } catch {
    if (!existsSync(join(loadConfig().dataDir, 'models'))) return null;
    cached = { file, mtime: 0, model: null };
    return null;
  }
}

const dot = (a: number[], b: number[]): number => {
  let s = 0;
  for (let i = 0; i < a.length; i++) s += a[i]! * b[i]!;
  return s;
};

/** Serving-side lookup of the per-line encoding baked into a trained model. */
export function routeEncodingFor(model: ResidualModel, routeId: string | null): number {
  if (!routeId || !model.routeEncoding) return 0;
  return model.routeEncoding[routeId] ?? 0;
}

export interface CorrectedPrediction {
  p10: number;
  p50: number;
  p90: number;
  modelVersion: string;
  correctionSec: number;
}

/** Applies the learned correction to a heuristic-v1 prediction. */
export function applyResidual(model: ResidualModel, x: FeatureInput, p10: number, p50: number, p90: number): CorrectedPrediction {
  const row = featureRow(x);
  const corrSec = model.method === 'gbm' && model.gbm
    ? predictGBM(model.gbm, row)
    : dot(model.ridge, row);
  let newP50 = p50 + corrSec * 1000;
  // stacked stop-state model: what a mid-journey GBM says the final delay
  // will be, blended with the residual estimate by the learned weight
  if (model.stack && x.schedArrEpoch != null) {
    // same construction as training rows: state delay carried through as the
    // "current estimate" (operator delay at that moment)
    const stopInput: FeatureInput = {
      ...x,
      ourP50: x.operatorEtaEpoch ?? x.ourP50,
      independentP50: x.operatorEtaEpoch ?? x.independentP50,
    };
    const stopRow = featureRow(stopInput);
    const finalDelay = predictGBM(model.stack.gbm, stopRow);
    const stopEstimate = x.schedArrEpoch + finalDelay * 1000;
    newP50 = model.stack.weight * newP50 + (1 - model.stack.weight) * stopEstimate;
  }
  // conformal bands when available (distribution-free ~80% coverage),
  // pinball offsets as fallback
  let off10: number;
  let off90: number;
  if (model.conformal && model.conformal.length > 0) {
    const horizonSec = x.schedArrEpoch != null ? Math.max(0, (x.schedArrEpoch - x.generatedAt) / 1000) : 1800;
    const bucket = model.conformal.find((b) => horizonSec <= b.maxHorizonSec) ?? model.conformal[model.conformal.length - 1]!;
    off10 = -bucket.offsetSec * 1000;
    off90 = bucket.offsetSec * 1000;
  } else {
    off10 = dot(model.pin10, row) * 1000;
    off90 = dot(model.pin90, row) * 1000;
  }
  return {
    p10: newP50 + Math.min(off10, -30_000),
    p90: newP50 + Math.max(off90, 30_000),
    p50: newP50,
    modelVersion: RESIDUAL_MODEL_VERSION,
    correctionSec: Math.round((newP50 - p50) / 1000),
  };
}
