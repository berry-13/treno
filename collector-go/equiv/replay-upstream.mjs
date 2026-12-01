/**
 * Local stub upstream for the real-time side-by-side run. Serves the live
 * collector's archived raw responses (<raw>/<source>/YYYY/MM/DD/*.json.zst
 * copies) as MIA / ViaggiaTreno would have answered at a VIRTUAL time:
 * vnow = START + (now - processStart). For an entity it returns the newest
 * archived payload fetched at or before vnow (404 before the first one).
 * VT autocomplete is synthesized from the archived (num, origin, dep) keys.
 * Every other host (weather, ARPA, ESPN, catalog) gets 404 — both
 * collectors see the same. Paths arrive as /<scheme>/<host>/<path> (the
 * TRENO_REPLAY_UPSTREAM rewrite used by both sides).
 *
 *   node replay-upstream.mjs --port 18080 --start <epochMs> --mia DIR --vt DIR [--log FILE] [--counts FILE]
 */
import { createServer } from 'node:http';
import { readdirSync, readFileSync, appendFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { zstdDecompressSync } from 'node:zlib';

const args = Object.fromEntries(process.argv.slice(2).reduce((a, v, i, arr) => (v.startsWith('--') ? [...a, [v.slice(2), arr[i + 1]]] : a), []));
const START = Number(args.start);
const t0 = Date.now();
const vnow = () => START + (Date.now() - t0);
const idx = new Map(); // key -> [[t, file], ...] sorted
const ac = new Map(); // num -> Set("origin|dep")
const add = (k, t, f) => { (idx.get(k) ?? idx.set(k, []).get(k)).push([t, f]); };
for (const f of readdirSync(args.mia)) { const m = f.match(/^train_(.+)_(\d+)\.json\.zst$/); if (m) add('mia|' + m[1], Number(m[2]), join(args.mia, f)); }
for (const f of readdirSync(args.vt)) {
  const m = f.match(/^(.*)_([^_]+)_(\d+)_(\d+)\.json\.zst$/);
  if (!m) continue;
  add(`vt|${m[1]}|${m[2]}|${m[3]}`, Number(m[4]), join(args.vt, f));
  (ac.get(m[1]) ?? ac.set(m[1], new Set()).get(m[1])).add(m[2] + '|' + m[3]);
}
for (const v of idx.values()) v.sort((a, b) => a[0] - b[0]);
const latest = (k) => { const l = idx.get(k); if (!l) return null; let best = null; for (const [t, f] of l) { if (t <= vnow()) best = f; else break; } return best; };
const stats = { mia: 0, vt: 0, ac: 0, other: 0, miss: 0 };
// per-client request counts, keyed by user-agent (side-by-side gives each
// collector its own UA); also records the header names in arrival order
const byUa = {};
// national-rail probe sample (probes.ts NATIONAL_SAMPLE): counted separately
const PROBE = new Set(['9505', '9610', '8710', '522', '657', '713', '350', '19636', '2206', '2914']);
const count = (req, kind, num) => { if (num != null && PROBE.has(num) && kind !== 'mia') kind = kind === 'vt' ? 'probeVt' : 'probeAc'; const ua = req.headers['user-agent'] ?? '?'; const e = (byUa[ua] ??= { mia: 0, vt: 0, ac: 0, probeVt: 0, probeAc: 0, other: 0, headerOrder: null }); e[kind]++; if (kind === 'vt' && !e.headerOrder) e.headerOrder = req.rawHeaders.filter((_, i) => i % 2 === 0).join(','); };
const dump = () => { if (args.counts) writeFileSync(args.counts, JSON.stringify(byUa, null, 1) + '\n'); };
process.on('SIGTERM', () => { dump(); process.exit(0); });
setInterval(dump, 10_000).unref();
setInterval(() => { if (args.log) appendFileSync(args.log, JSON.stringify({ t: new Date().toISOString(), vnow: new Date(vnow()).toISOString(), ...stats }) + '\n'); }, 60_000).unref();
createServer((req, res) => {
  const p = decodeURIComponent(req.url.split('?')[0]);
  let m;
  const send = (code, body) => { res.writeHead(code, { 'content-type': 'application/json;charset=UTF-8' }); res.end(body); };
  if ((m = p.match(/^\/https\/admin\.trenord\.it\/store-management-api\/mia\/train\/(.+)$/))) {
    stats.mia++; count(req, 'mia');
    const f = latest('mia|' + m[1]);
    if (!f) { stats.miss++; return send(404, ''); }
    return send(200, zstdDecompressSync(readFileSync(f)));
  }
  if ((m = p.match(/^\/http\/www\.viaggiatreno\.it\/infomobilita\/resteasy\/viaggiatreno\/cercaNumeroTrenoTrenoAutocomplete\/(.+)$/))) {
    stats.ac++; count(req, 'ac', m[1]);
    const keys = [...(ac.get(m[1]) ?? [])].sort();
    res.writeHead(200, { 'content-type': 'text/plain;charset=UTF-8' });
    return res.end(keys.map((k) => { const [o, d] = k.split('|'); return `${m[1]} - ${o}|${m[1]}-${o}-${d}`; }).join('\n') + (keys.length ? '\n' : ''));
  }
  if ((m = p.match(/^\/http\/www\.viaggiatreno\.it\/infomobilita\/resteasy\/viaggiatreno\/andamentoTreno\/([^/]+)\/([^/]+)\/(\d+)$/))) {
    stats.vt++; count(req, 'vt', m[2]);
    const f = latest(`vt|${m[2]}|${m[1]}|${m[3]}`);
    if (!f) { stats.miss++; return send(404, ''); }
    return send(200, zstdDecompressSync(readFileSync(f)));
  }
  stats.other++; count(req, 'other');
  send(404, '');
}).listen(Number(args.port), '127.0.0.1', () => console.error(`replay-upstream on :${args.port}, start=${new Date(START).toISOString()}, ${idx.size} entities`));
