/**
 * Build a deterministic replay trace from archived raw responses
 * (<dataDir>/raw/<source>/YYYY/MM/DD/*.json.zst as written by the live
 * collector). Output: JSONL events sorted by virtual time:
 *   {t, src:'mia'|'vt', num, origin?, dep?, file|null, status, kind}
 * kind: 'ok' (archived payload), 'same' (synthetic unchanged re-poll 25 s
 * later, exercising the changed=false path), 'err' (synthetic 503/404 with
 * empty body, every 997th event), 'bad' (truncated JSON, every 4999th).
 *
 *   node make-trace.mjs --mia DIR --vt DIR [--from ISO] [--to ISO] > trace.jsonl
 */
import { readdirSync } from 'node:fs';
import { join, resolve } from 'node:path';

const args = Object.fromEntries(process.argv.slice(2).reduce((a, v, i, arr) => (v.startsWith('--') ? [...a, [v.slice(2), arr[i + 1]]] : a), []));
const from = args.from ? Date.parse(args.from) : -Infinity;
const to = args.to ? Date.parse(args.to) : Infinity;
const base = [];
if (args.mia) {
  const dir = resolve(args.mia);
  for (const f of readdirSync(dir)) {
    const m = f.match(/^train_(.+)_(\d+)\.json\.zst$/);
    if (!m) continue;
    base.push({ t: Number(m[2]), src: 'mia', num: m[1], file: join(dir, f) });
  }
}
if (args.vt) {
  const dir = resolve(args.vt);
  for (const f of readdirSync(dir)) {
    const m = f.match(/^(.*)_([^_]+)_(\d+)_(\d+)\.json\.zst$/);
    if (!m) continue;
    base.push({ t: Number(m[4]), src: 'vt', num: m[1], origin: m[2], dep: Number(m[3]), file: join(dir, f) });
  }
}
base.sort((a, b) => a.t - b.t || a.src.localeCompare(b.src) || a.file.localeCompare(b.file));
const inWin = base.filter((e) => e.t >= from && e.t < to);
// next change per entity, to place the synthetic unchanged re-poll
const key = (e) => e.src + '|' + e.num + '|' + (e.origin ?? '') + '|' + (e.dep ?? '');
const nextT = new Map();
const nextOf = new Array(inWin.length);
for (let i = inWin.length - 1; i >= 0; i--) {
  const k = key(inWin[i]);
  nextOf[i] = nextT.get(k) ?? Infinity;
  nextT.set(k, inWin[i].t);
}
const out = [];
inWin.forEach((e, i) => {
  if (i % 997 === 500) out.push({ ...e, t: e.t - 5000, file: null, status: i % 2 ? 503 : 404, kind: 'err' });
  out.push({ ...e, status: 200, kind: i % 4999 === 2500 ? 'bad' : 'ok' });
  if (nextOf[i] - e.t > 50_000) out.push({ ...e, t: e.t + 25_000, status: 200, kind: 'same' });
});
out.sort((a, b) => a.t - b.t || a.src.localeCompare(b.src) || (a.file ?? '').localeCompare(b.file ?? '') || a.kind.localeCompare(b.kind));
for (const e of out) process.stdout.write(JSON.stringify(e) + '\n');
process.stderr.write(`trace: ${out.length} events (${inWin.length} archived)\n`);
