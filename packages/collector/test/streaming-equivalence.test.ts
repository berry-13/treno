/**
 * The streaming trainer/backtest must reproduce the pre-streaming code
 * exactly (same rows in the same order → same models and reports). The
 * oracles in ./legacy are verbatim copies of that code; both run against
 * one seeded fixture DB.
 *
 *   npm test
 */
import { after, before, describe, test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { Db } from '#core/db.ts';
import { romeHourLocale } from '#core/time.ts';
import { createFixtureDb } from './fixture.ts';
import { featureRow, type ResidualModel } from '../src/model.ts';
import { fitGBM, predictGBM } from '../src/gbm.ts';
import {
  applyRouteEncoding, buildStopLevel, forEachTrainRow, loadTrainSet, stopStateRow, trainResidual, trainSince, type TrainRow,
} from '../src/train.ts';
import { collectRows, trainPlatforms, type PlatformsModel } from '../src/train-platforms.ts';
import { replayModels, replayRiskNotices, sweepRiskNoticeThresholds } from '../src/backtest.ts';
import * as legacyGbm from './legacy/gbm.ts';
import * as legacyModel from './legacy/model.ts';
import * as legacyTrain from './legacy/train.ts';
import * as legacyPlatforms from './legacy/train-platforms.ts';
import * as legacyBacktest from './legacy/backtest.ts';

const NOW = Date.UTC(2026, 10, 30, 2, 30);
const json = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

let dir: string;
let db: Db;
let trained: ReturnType<typeof trainResidual> | null = null;
const trainOnce = () => (trained ??= trainResidual(db, NOW));

before(() => {
  dir = mkdtempSync(join(tmpdir(), 'treno-stream-'));
  db = createFixtureDb(join(dir, 'treno.db'), { now: NOW, days: 30, runsPerDay: 110, predsPerRun: 8, seed: 7 });
});
after(() => {
  db.close();
  rmSync(dir, { recursive: true, force: true });
});

describe('romeHourLocale', () => {
  test('equals per-call toLocaleString (DST edges, invalid dates)', () => {
    const old = (d: Date) => d.toLocaleString('en-GB', { timeZone: 'Europe/Rome', hour: 'numeric', hour12: false });
    const start = Date.UTC(2025, 0, 1);
    for (let t = start; t < start + 2 * 366 * 86400_000; t += 17 * 60_000) assert.equal(romeHourLocale(new Date(t)), old(new Date(t)));
    for (const v of [NaN, 0, -1, 8.64e15, 8.64e15 + 1]) assert.equal(romeHourLocale(new Date(v)), old(new Date(v)));
  });
});

describe('gbm on a flat matrix', () => {
  test('fits the same forest as the array-of-rows implementation', () => {
    // > MAX_SPLIT_ROWS (5000) so the subsampled split path runs too
    let a = 1;
    const rnd = () => { a = (a * 48271) % 2147483647; return a / 2147483647; };
    const X: number[][] = [];
    const y: number[] = [];
    for (let i = 0; i < 7000; i++) {
      const row = [1, rnd(), rnd() * 10, Math.round(rnd() * 4), rnd() < 0.1 ? 0 : rnd() - 0.5];
      X.push(row);
      y.push(row[1]! * 3 + (row[3]! > 2 ? 5 : -1) + rnd());
    }
    const legacy = legacyGbm.fitGBM(X, y, 40, 0.1, 3, 20);
    const flat = fitGBM(X, y, 40, 0.1, 3, 20);
    assert.deepEqual(flat, legacy);
    for (let i = 0; i < 50; i++) assert.equal(predictGBM(flat, X[i]!), legacyGbm.predictGBM(legacy, X[i]!));
  });
});

describe('residual trainer (npm run train)', () => {
  test('streams the same rows as the old .all() extract', () => {
    const legacy = legacyTrain.extract(db, NOW);
    const rows: TrainRow[] = [];
    forEachTrainRow(db, trainSince(NOW), (r) => rows.push(r));
    assert.ok(legacy.length > 3000, `fixture too small: ${legacy.length}`);
    assert.deepEqual(rows, legacy);
    // and featureRow (refactored into helpers) is unchanged on them
    for (const r of rows) assert.deepEqual(featureRow(r.features), legacyModel.featureRow(r.features));
  });

  test('stop-level rows are identical', () => {
    const legacy = legacyTrain.buildStopLevel(db, NOW);
    const flat = buildStopLevel(db, trainSince(NOW));
    assert.ok(legacy.X.length > 5000, `fixture too small for the stack: ${legacy.X.length}`);
    assert.equal(flat.n, legacy.X.length);
    assert.deepEqual(Array.from(flat.y), legacy.y);
    for (let i = 0; i < flat.n; i++) assert.deepEqual(Array.from(flat.data.subarray(i * flat.d, (i + 1) * flat.d)), legacy.X[i]);
  });

  test('trains the identical model (incl. route encoding, GBM, stack, conformal)', () => {
    const legacy = legacyTrain.trainLegacy(db, NOW);
    const out = trainOnce();
    assert.equal(out.status, legacy.status);
    assert.ok(out.status !== 'too-few-rows');
    const model = (out as { model: ResidualModel }).model;
    assert.deepEqual(json(model), json(legacy.model));
  });

  test('stop-state rows equal featureRow of the old stopInput', () => {
    // the stack only ships when it wins validation (it does not on this
    // fixture), so pin its input construction directly
    const legacy = legacyTrain.extract(db, NOW);
    const ts = loadTrainSet(db, trainSince(NOW));
    const enc = applyRouteEncoding(ts, Math.floor(ts.n * 0.8));
    assert.equal(ts.n, legacy.length);
    const row = new Float64Array(ts.d);
    for (let g = 0; g < ts.n; g++) {
      const f = { ...legacy[g]!.features };
      f.routeEncSec = f.routeId != null ? enc[f.routeId] ?? 0 : 0;
      assert.deepEqual(Array.from(ts.X.subarray(g * ts.d, (g + 1) * ts.d)), legacyModel.featureRow(f));
      stopStateRow(ts, g, row);
      const stopInput = { ...f, ourP50: f.operatorEtaEpoch ?? f.ourP50, independentP50: f.operatorEtaEpoch ?? f.independentP50 };
      assert.deepEqual(Array.from(row), legacyModel.featureRow(stopInput));
    }
  });
});

describe('platform trainer (npm run train:platforms)', () => {
  test('collects the same rows when the window covers all history', () => {
    const legacy = legacyPlatforms.collectRows(db);
    const rows = collectRows(db, NOW - 90 * 86400_000);
    assert.ok(legacy.length > 2000);
    assert.deepEqual(rows, legacy);
  });

  test('a shorter window keeps exactly the in-window rows, prev platforms intact', () => {
    const since = NOW - 10 * 86400_000;
    const legacy = legacyPlatforms.collectRows(db).filter((r) => r.depEpochMs >= since);
    assert.deepEqual(collectRows(db, since), legacy);
  });

  test('fits the identical candidate model', () => {
    const legacy = legacyPlatforms.trainPlatforms(db, NOW);
    let candidate: PlatformsModel | null = null;
    trainPlatforms({ db, now: NOW, write: false, onCandidate: (m) => { candidate = m; } });
    assert.ok(legacy);
    assert.deepEqual(json(candidate), json(legacy));
  });
});

describe('backtest (npm run backtest)', () => {
  test('model replay buckets match', () => {
    const out = trainOnce();
    assert.ok(out.status !== 'too-few-rows');
    const models = [{ name: 'residual-v1', model: (out as { model: ResidualModel }).model }];
    const legacy = legacyBacktest.replayModelsLegacy(db, NOW, models);
    const { rows, buckets } = replayModels(models, { db, now: NOW });
    const fmt = (xs: { sum: number; n: number }) => (xs.n ? Math.round(xs.sum / xs.n) + 's (n=' + xs.n + ')' : '—');
    assert.deepEqual(['rows ' + rows, ...buckets.map((c) => fmt(c.heur) + ' | ' + fmt(c.op) + ' | ' + c.mods.map(fmt).join(' | '))], legacy);
  });

  test('§51 single-config replay matches', () => {
    const legacy = legacyBacktest.replayRiskNotices(db);
    assert.ok(legacy.rowsWithUpstream > 1000 && legacy.fired > 0);
    assert.deepEqual(replayRiskNotices({ db }), legacy);
  });

  test('§51 threshold sweep matches, whatever the batch size', () => {
    const legacy = json(legacyBacktest.sweepRiskNoticeThresholds({ db }));
    assert.ok(legacy.rowsEvaluated > 1000);
    assert.ok(legacy.grid.some((g) => g.counts.fired > 0), 'fixture should make the generator fire');
    assert.deepEqual(json(sweepRiskNoticeThresholds({ db })), legacy);
    // tiny batches: many run-aligned flushes, prev links and cancels per batch
    assert.deepEqual(json(sweepRiskNoticeThresholds({ db, batchRows: 97 })), legacy);
  });
});
