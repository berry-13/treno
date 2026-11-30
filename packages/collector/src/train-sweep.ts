/**
 * GBM hyperparameter sweep scored by validation MAE on the same time-ordered
 * split `npm run train` uses (PLAN_complete_partials P4). Report-only: it
 * never writes a model file — run `npm run train` (optionually after editing
 * its defaults to the winner) to deploy.
 *   npm run train:sweep
 */
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { loadConfig } from '#core/config.ts';
import { log } from '#core/log.ts';
import { openTrenoDb } from '#gtfs/setup.ts';
import { fitGBMFlat, predictGBMAt, type FlatMatrix } from './gbm.ts';
import { applyRouteEncoding, loadTrainSet, trainSince } from './train.ts';

interface Cfg { rounds: number; lr: number; depth: number; minLeaf: number }

const GRID: Cfg[] = (() => {
  const out: Cfg[] = [];
  for (const rounds of [100, 150, 250]) {
    for (const lr of [0.05, 0.08, 0.12]) {
      for (const depth of [3, 4]) {
        for (const minLeaf of [20, 40]) out.push({ rounds, lr, depth, minLeaf });
      }
    }
  }
  return out;
})();

function main() {
  const db = openTrenoDb(loadConfig());
  const ts = loadTrainSet(db, trainSince());
  db.close();
  if (ts.n < 3000) {
    log.error('sweep: not enough rows', { have: ts.n });
    process.exit(1);
  }
  // same encoding treatment as train.ts (train-window target encoding) so the
  // sweep measures configurations, not feature drift
  const cut = Math.floor(ts.n * 0.8);
  const nVal = ts.n - cut;
  applyRouteEncoding(ts, cut, false);
  const Xtr: FlatMatrix = { data: ts.X.subarray(0, cut * ts.d), n: cut, d: ts.d };
  const ytr = ts.label.subarray(0, cut);
  const results: Array<Cfg & { mae: number }> = [];
  for (const c of GRID) {
    const t0 = Date.now();
    const gbm = fitGBMFlat(Xtr, ytr, c.rounds, c.lr, c.depth, c.minLeaf);
    let mae = 0;
    for (let i = 0; i < nVal; i++) {
      mae += Math.abs(ts.label[cut + i]! - Math.max(-1200, Math.min(1200, predictGBMAt(gbm, ts.X, (cut + i) * ts.d))));
    }
    results.push({ ...c, mae: mae / nVal });
    log.info('sweep: config done', { ...c, mae: Math.round(mae / nVal), ms: Date.now() - t0 });
  }
  results.sort((a, b) => a.mae - b.mae);
  const lines = [
    '# treno GBM hyperparameter sweep',
    '',
    '- generated: ' + new Date().toISOString(),
    '- rows: ' + ts.n + ' (train ' + cut + ' / val ' + nVal + ')',
    '',
    '| rounds | lr | depth | minLeaf | val MAE |',
    '|---|---|---|---|---|',
    ...results.map((r) => `| ${r.rounds} | ${r.lr} | ${r.depth} | ${r.minLeaf} | ${Math.round(r.mae)}s |`),
    '',
    'winner: rounds=' + results[0]!.rounds + ' lr=' + results[0]!.lr + ' depth=' + results[0]!.depth + ' minLeaf=' + results[0]!.minLeaf,
    '',
    'Deployment rule: adopt the winner only if `npm run backtest` then shows an',
    'improvement in EVERY horizon bucket vs the current residual-v1.',
  ];
  const dir = join(loadConfig().dataDir, 'reports');
  mkdirSync(dir, { recursive: true });
  const file = join(dir, 'sweep-' + new Date().toISOString().slice(0, 10) + '.md');
  writeFileSync(file, lines.join('\n') + '\n');
  console.log('\n' + lines.join('\n'));
  log.info('sweep: report written', { file });
}

if (process.argv[1] && process.argv[1].endsWith('train-sweep.ts')) {
  main();
}
