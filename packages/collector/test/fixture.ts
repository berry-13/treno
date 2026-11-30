/**
 * Deterministic synthetic treno DB for the trainer/backtest tests and the
 * memory benchmark (bench-memory.ts). Shapes mirror the live tables the
 * nightly steps read: train_runs, train_stop_events (platforms, cancels,
 * actuals), segment_observation, predictions (+ features_json as the
 * pipeline writes it) / prediction_outcomes, source_conflicts.
 *
 * Scale knobs default to a small fixture; the live DB on 2026-11-30 is
 * roughly { days: 78, runsPerDay: 2540, predsPerRun: 31 } (198k runs,
 * 1.0M stop events, 6.1M predictions, 5.0M outcomes, 745k traversals).
 */
import { openDb, withTransaction, type Db } from '#core/db.ts';
import { ensureNormalizedTables } from '#storage/schema.ts';

export interface FixtureOpts {
  now: number;
  days?: number;
  runsPerDay?: number;
  predsPerRun?: number;
  routes?: number;
  seed?: number;
  /** progress callback for big builds */
  onDay?: (day: number) => void;
}

function rng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const DAY = 86400_000;

export function createFixtureDb(path: string, o: FixtureOpts): Db {
  const db = openDb(path);
  ensureNormalizedTables(db);
  fillFixture(db, o);
  return db;
}

export function fillFixture(db: Db, o: FixtureOpts): void {
  const days = o.days ?? 30;
  const runsPerDay = o.runsPerDay ?? 80;
  const predsPerRun = o.predsPerRun ?? 12;
  const nRoutes = o.routes ?? 6;
  const r = rng(o.seed ?? 42);
  const pick = <T>(xs: T[]): T => xs[Math.floor(r() * xs.length)]!;
  const int = (lo: number, hi: number): number => lo + Math.floor(r() * (hi - lo + 1));

  // lines: each a sequence of 4–7 stations; stations shared across lines so
  // corridor segments and next-stop cancellations overlap between runs
  const stations = Array.from({ length: nRoutes * 3 + 4 }, (_, i) => 'S' + String(100 + i));
  const routes = Array.from({ length: nRoutes }, (_, k) => {
    const len = 4 + (k % 4);
    const start = (k * 2) % (stations.length - len);
    return { id: 'R' + k, stops: stations.slice(start, start + len) };
  });
  // habitual platform per (station, route)
  const habit = new Map<string, number>();
  for (const rt of routes) for (const s of rt.stops) habit.set(s + '|' + rt.id, int(1, 9));

  const insRun = db.prepare(`INSERT INTO train_runs(id, run_key, operator, service_date, train_number, origin_stop_id, destination_stop_id, sched_dep_epoch, sched_arr_epoch, route_id, created_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?)`);
  const insEv = db.prepare(`INSERT INTO train_stop_events(run_id, stop_id, stop_sequence, sched_arr_epoch, sched_dep_epoch, actual_arr_epoch, actual_dep_epoch, arr_delay_sec, dep_delay_sec, platform_actual, cancelled, source, updated_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`);
  const insSeg = db.prepare(`INSERT INTO segment_observation(segment_id, run_id, service_date, from_stop_id, to_stop_id, entered_at, left_at, runtime_sec, entry_delay_sec, exit_delay_sec, delay_delta_sec, source, created_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`);
  const insPred = db.prepare(`INSERT INTO predictions(id, model_version, run_id, stop_id, generated_at, sched_arr_epoch, operator_eta_epoch, our_p10, our_p50, our_p90, confidence, features_json)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`);
  const insOut = db.prepare('INSERT INTO prediction_outcomes(prediction_id, actual_arr_epoch, operator_error_sec, our_error_sec, recorded_at) VALUES(?,?,?,?,?)');
  const insConf = db.prepare(`INSERT INTO source_conflicts(run_id, ts, field, value_a, value_b, source_a, source_b, spread_seconds)
    VALUES(?,?,?,?,?,?,?,?)`);

  const t0 = o.now - days * DAY;
  const baseFrom = o.now - 17 * DAY; // corrected rows record baseP* from here on
  const featuresFrom = t0 + 5 * DAY; // §51 upstream features appear later than the first rows
  let runId = 0;
  let predId = 0;
  for (let day = 0; day < days; day++) {
    const dayStart = t0 + day * DAY;
    const serviceDate = new Date(dayStart).toISOString().slice(0, 10);
    withTransaction(db, () => {
      for (let k = 0; k < runsPerDay; k++) {
        runId++;
        const rt = pick(routes);
        const dep0 = dayStart + Math.floor(r() * DAY * 0.85) + 5 * 3600_000 * r() * 0.1;
        const hop = int(4, 12) * 60_000;
        const late = r() < 0.3 ? int(0, 900) : int(-60, 180); // delay that builds along the line
        const nStops = rt.stops.length;
        const schedArr = dep0 + hop * (nStops - 1);
        insRun.run(runId, 'run-' + runId, 'TN', serviceDate, String(10000 + (runId % 5000)), rt.stops[0]!, rt.stops[nStops - 1]!,
          dep0, schedArr, r() < 0.05 ? null : rt.id, dayStart);
        let prevDep: number | null = null;
        let prevDelay = 0;
        const done = schedArr + 3600_000 < o.now;
        for (let s = 0; s < nStops; s++) {
          const stop = rt.stops[s]!;
          const sched = dep0 + hop * s;
          const delay = Math.round(late * (s + 1) / nStops + (r() - 0.5) * 60);
          const cancelled = r() < 0.02 ? 1 : 0;
          const hasActual = done && !cancelled && r() > 0.03;
          const actArr = hasActual && s > 0 ? sched + delay * 1000 : null;
          const actDep = hasActual && s < nStops - 1 ? sched + delay * 1000 + 30_000 : null;
          const habitual = habit.get(stop + '|' + rt.id)!;
          const plat = r() < 0.25 ? null : r() < 0.12 ? String(int(1, 12)) : r() < 0.01 ? habitual + 'A' : String(habitual);
          const noSched = r() < 0.01;
          insEv.run(runId, stop, r() < 0.005 ? null : s + 1,
            s > 0 && !noSched ? sched : null, s < nStops - 1 && !noSched ? sched : null,
            actArr, actDep, actArr != null ? delay : null, actDep != null ? delay + 30 : null,
            plat, cancelled, 'mia', sched);
          if (s > 0 && prevDep != null && actArr != null) {
            insSeg.run(rt.stops[s - 1]! + '>' + stop, runId, serviceDate, rt.stops[s - 1]!, stop, prevDep, actArr,
              Math.round((actArr - prevDep) / 1000), prevDelay, delay, delay - prevDelay, 'mia', actArr);
          }
          prevDep = actDep;
          prevDelay = delay;
        }
        if (r() < 0.3) {
          const nC = int(1, 3);
          for (let c = 0; c < nC; c++) insConf.run(runId, dep0 + int(0, 60) * 60_000, r() < 0.8 ? 'delay_seconds' : 'platform', 0, 0, 'mia', 'viaggiatreno', int(30, 900));
        }
        // predictions for the destination, refreshed during the last ~90 min
        const finalDelay = late + Math.round((r() - 0.5) * 120);
        for (let p = 0; p < predsPerRun; p++) {
          predId++;
          const gen = schedArr - int(-5, 90) * 60_000 + int(0, 59) * 1000;
          // operator ETA tracks the final delay closely, our heuristic less so
          // (that gap is what the stacked stop-state model exploits)
          const opDelay = finalDelay + int(-20, 20);
          const opEta = r() < 0.1 ? null : schedArr + opDelay * 1000;
          const base50 = schedArr + Math.round(finalDelay * (0.4 + r() * 0.7)) * 1000;
          const base10 = base50 - int(60, 300) * 1000;
          const base90 = base50 + int(60, 600) * 1000;
          const corrected = gen > t0 + 10 * DAY && r() < 0.9;
          const withBase = corrected && gen >= baseFrom;
          const corr = corrected ? int(-90, 90) * 1000 : 0;
          const f: Record<string, unknown> = {
            anchorKind: pick(['actual_dep', 'actual_arr', 'operator_eta', null]),
            remainingSegments: int(1, 6),
            statsCoverage: Math.round(r() * 100) / 100,
            corridorAdjustSec: int(-120, 240),
            operatorWeight: Math.round((0.4 + r() * 0.5) * 100) / 100,
            independentP50: r() < 0.2 ? null : base50 + int(-120, 120) * 1000,
            originDepDelaySec: r() < 0.3 ? null : int(-60, 600),
            trainHistoryDelaySec: r() < 0.5 ? null : int(-60, 600),
            networkDelaySec: int(0, 400),
            operatorEtaDriftSec: r() < 0.4 ? null : int(-300, 300),
            alertsRun24h: int(0, 3),
            alertsRoute24h: int(0, 12),
            precipMm: Math.round(r() * 30) / 10,
            strikeActive: 0,
            eventHoursToStart: r() < 0.9 ? null : int(0, 24),
            holiday: 0,
            routeId: rt.id,
            etaAccelSec: r() < 0.5 ? null : int(-200, 200),
            corridorEvidenceTrains: int(0, 6),
            corridorSevereTrains: int(0, 2),
            corridorCancelledTrains: 0,
            corridorMedianDeltaSec: r() < 0.3 ? null : int(-30, 300),
            corridorEvidencePersisted: r() < 0.5,
          };
          if (gen >= featuresFrom && r() < 0.8) {
            f.upstreamStopMaxDelaySec = int(0, 1200);
            f.upstreamStopDelayedCount = int(0, 5);
          }
          if (r() < 0.5) f.delaySourceSpreadSec = int(0, 600); // else the trainer looks it up
          if (withBase) { f.baseP10 = base10; f.baseP50 = base50; f.baseP90 = base90; f.correctionSec = corr / 1000; }
          // partial rows the trainer skips. (No malformed JSON: the §51 sweep's
          // json_extract() has always thrown on it, before and after streaming.)
          if (r() < 0.003) delete f.remainingSegments;
          const json = JSON.stringify(f);
          const p50 = base50 + corr;
          insPred.run(predId, corrected ? 'heuristic-v1+residual-v1' : 'heuristic-v1', runId, rt.stops[nStops - 1]!, gen, schedArr, opEta,
            base10 + corr, p50, base90 + corr, 0.7, json);
          if (done && r() < 0.85) {
            const actual = schedArr + finalDelay * 1000 + (r() < 0.002 ? 4000 * 1000 : 0);
            insOut.run(predId, actual, opEta != null ? Math.round((actual - opEta) / 1000) : null, Math.round((actual - p50) / 1000), actual);
          }
        }
      }
    });
    o.onDay?.(day);
  }
}
