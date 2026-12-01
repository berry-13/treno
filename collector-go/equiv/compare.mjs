/**
 * Compare two replay outputs (Node vs Go): DB dumps (dump-db.mjs), captured
 * ClickHouse rows and the raw snapshot trees. Prints a per-table report and
 * exits 1 on any difference outside the documented allowances:
 *   - source_snapshots.bytes / ch source_snapshots.bytes: zstd encoder output
 *     differs (libzstd vs klauspost); payloads are compared decompressed.
 *
 *   node compare.mjs <nodeOut> <goOut>
 */
import { readFileSync, readdirSync, statSync, openSync, readSync, closeSync } from 'node:fs';
import { join, relative } from 'node:path';
import { zstdDecompressSync } from 'node:zlib';
import { StringDecoder } from 'node:string_decoder';

const [A, B] = process.argv.slice(2);
let failed = false;
const lines = (p) => readFileSync(p, 'utf8').split('\n').filter(Boolean);

function normDb(line) {
  const tab = line.indexOf('\t');
  const t = line.slice(0, tab);
  if (t !== 'source_snapshots') return line;
  const o = JSON.parse(line.slice(tab + 1));
  o.bytes = ['*', o.bytes[1] == null ? null : 'n'];
  return t + '\t' + JSON.stringify(o);
}
function normCh(line) {
  const tab = line.indexOf('\t');
  const t = line.slice(0, tab);
  if (t !== 'source_snapshots') return line;
  const o = JSON.parse(line.slice(tab + 1));
  o.bytes = o.bytes == null ? null : 'n';
  return t + '\t' + JSON.stringify(o);
}
function diffMulti(name, a, b, norm) {
  const count = (arr) => { const m = new Map(); for (const l of arr) { const k = norm(l); m.set(k, (m.get(k) ?? 0) + 1); } return m; };
  const ma = count(a), mb = count(b);
  const perTable = new Map();
  const bump = (l, side) => { const t = l.slice(0, l.indexOf('\t')); const e = perTable.get(t) ?? { total: 0, onlyNode: 0, onlyGo: 0, ex: [] }; e[side]++; if (e.ex.length < 3) e.ex.push(side + ': ' + l.slice(0, 600)); perTable.set(t, e); };
  for (const l of a) { const t = l.slice(0, l.indexOf('\t')); const e = perTable.get(t) ?? { total: 0, onlyNode: 0, onlyGo: 0, ex: [] }; e.total++; perTable.set(t, e); }
  for (const [k, n] of ma) { const d = n - (mb.get(k) ?? 0); for (let i = 0; i < d; i++) bump(k, 'onlyNode'); }
  for (const [k, n] of mb) { const d = n - (ma.get(k) ?? 0); for (let i = 0; i < d; i++) bump(k, 'onlyGo'); }
  console.log(`\n== ${name}`);
  for (const [t, e] of [...perTable].sort()) {
    const ok = e.onlyNode === 0 && e.onlyGo === 0;
    if (!ok) failed = true;
    console.log(`${ok ? 'OK  ' : 'DIFF'} ${t.padEnd(26)} rows=${e.total}${ok ? '' : ` onlyNode=${e.onlyNode} onlyGo=${e.onlyGo}`}`);
    if (!ok) for (const x of e.ex) console.log('      ' + x);
  }
}
diffMulti('SQLite (all non-GTFS tables, typed values)', lines(join(A, 'db.tsv')), lines(join(B, 'db.tsv')), normDb);
// ClickHouse rows: streamed (a full day is > 1 GB); compared as an ordered
// sequence per line, which also implies the same multiset per table.
function* readLines(p) {
  // StringDecoder carries a multi-byte character split across reads
  const fd = openSync(p, 'r'); const buf = Buffer.alloc(1 << 22); const dec = new StringDecoder('utf8'); let rest = '';
  for (;;) { const n = readSync(fd, buf, 0, buf.length, null); if (n === 0) break; const parts = (rest + dec.write(buf.subarray(0, n))).split('\n'); rest = parts.pop(); yield* parts; }
  rest += dec.end(); if (rest) yield rest; closeSync(fd);
}
{
  const ia = readLines(join(A, 'ch.jsonl')), ib = readLines(join(B, 'ch.jsonl'));
  const per = new Map(); let firstDiff = null; let i = 0;
  for (;;) {
    const a = ia.next(), b = ib.next();
    if (a.done && b.done) break;
    const la = a.done ? null : normCh(a.value), lb = b.done ? null : normCh(b.value);
    const t = (la ?? lb).slice(0, (la ?? lb).indexOf('\t'));
    const e = per.get(t) ?? { rows: 0, diff: 0 }; e.rows++;
    if (la !== lb) { e.diff++; if (!firstDiff) firstDiff = `#${i}\n      node: ${String(la).slice(0, 500)}\n      go:   ${String(lb).slice(0, 500)}`; }
    per.set(t, e); i++;
  }
  console.log('\n== ClickHouse rows (JSONEachRow, same sequence)');
  for (const [t, e] of [...per].sort()) { if (e.diff) failed = true; console.log(`${e.diff ? 'DIFF' : 'OK  '} ${t.padEnd(26)} rows=${e.rows}${e.diff ? ' differing=' + e.diff : ''}`); }
  if (firstDiff) console.log('   first difference ' + firstDiff);
}

// raw snapshot files: same names, same decompressed payloads; compressed size totals
function walk(d, base = d, acc = []) { for (const f of readdirSync(d)) { const p = join(d, f); if (statSync(p).isDirectory()) walk(p, base, acc); else acc.push(relative(base, p)); } return acc; }
const ra = walk(join(A, 'data', 'raw')).sort(), rb = walk(join(B, 'data', 'raw')).sort();
let sizeA = 0, sizeB = 0, payloadDiff = 0;
const setB = new Set(rb);
const setA = new Set(ra);
const missing = ra.filter((f) => !setB.has(f)), extra = rb.filter((f) => !setA.has(f));
for (const f of ra) {
  if (!setB.has(f)) continue;
  const ba = readFileSync(join(A, 'data', 'raw', f)), bb = readFileSync(join(B, 'data', 'raw', f));
  sizeA += ba.length; sizeB += bb.length;
  if (!Buffer.from(zstdDecompressSync(ba)).equals(Buffer.from(zstdDecompressSync(bb)))) payloadDiff++;
}
const rawOk = missing.length === 0 && extra.length === 0 && payloadDiff === 0;
if (!rawOk) failed = true;
console.log(`\n== raw snapshot files: ${rawOk ? 'OK  ' : 'DIFF'} files=${ra.length} missingInGo=${missing.length} extraInGo=${extra.length} payloadDiffs=${payloadDiff}`);
console.log(`   compressed bytes: node(libzstd)=${sizeA} go(klauspost)=${sizeB} (${((sizeB / sizeA - 1) * 100).toFixed(2)}%)`);
console.log(failed ? '\nRESULT: DIFFERENCES FOUND' : '\nRESULT: EQUIVALENT');
process.exit(failed ? 1 : 0);
