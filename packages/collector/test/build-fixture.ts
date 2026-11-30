/**
 * Build a synthetic treno DB for memory benchmarks (never point this at a
 * real data dir — it writes <dataDir>/db/treno.db):
 *
 *   npx tsx packages/collector/test/build-fixture.ts <dataDir> [days] [runsPerDay] [predsPerRun] [nowIso]
 *
 * Live scale on 2026-11-30: 78 2540 31 (198k runs, 1.0M stop events,
 * 6.1M predictions, 5.0M outcomes).
 */
import { existsSync, mkdirSync } from 'node:fs';
import { join } from 'node:path';
import { createFixtureDb } from './fixture.ts';

const [dataDir, days = '78', runsPerDay = '2540', predsPerRun = '31', nowIso] = process.argv.slice(2);
if (!dataDir) {
  console.error('usage: build-fixture.ts <dataDir> [days] [runsPerDay] [predsPerRun] [nowIso]');
  process.exit(1);
}
const path = join(dataDir, 'db', 'treno.db');
if (existsSync(path)) {
  console.error('refusing to overwrite ' + path);
  process.exit(1);
}
mkdirSync(join(dataDir, 'db'), { recursive: true });
const t0 = Date.now();
const db = createFixtureDb(path, {
  now: nowIso ? Date.parse(nowIso) : Date.now(),
  days: Number(days), runsPerDay: Number(runsPerDay), predsPerRun: Number(predsPerRun), routes: 40,
  onDay: (d) => { if (d % 10 === 0) console.error(`day ${d}/${days} ${Math.round((Date.now() - t0) / 1000)}s`); },
});
db.exec('CREATE INDEX IF NOT EXISTS idx_stop_events_stop ON train_stop_events(stop_id)'); // as train:connections creates it live
db.exec('ANALYZE');
for (const t of ['train_runs', 'train_stop_events', 'predictions', 'prediction_outcomes', 'segment_observation', 'source_conflicts']) {
  console.error(t, (db.prepare(`SELECT COUNT(*) n FROM ${t}`).get() as { n: number }).n);
}
db.close();
console.error(`done in ${Math.round((Date.now() - t0) / 1000)}s → ${path}`);
