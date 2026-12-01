/**
 * Deterministic replay, NODE side. Drives the real Collector's post-fetch
 * code (storeMia / storeVt inside withTransaction, the same catch as
 * pollMia/pollVt), the real refreshDiscovery and refreshSegmentStats, under
 * a virtual clock, over a trace from make-trace.mjs. ClickHouse rows are
 * captured to <out>/ch.jsonl. The Go side is `treno-equiv replay`.
 *
 *   TRENO_DATA_DIR=<copy of base dir> npx tsx collector-go/equiv/node-replay.ts <trace.jsonl> <outDir>
 */
import { readFileSync, mkdirSync, openSync, writeSync, closeSync } from 'node:fs';
import { join } from 'node:path';
import { zstdDecompressSync } from 'node:zlib';

// ---- virtual clock: Date.now() and new Date() (no args) read `virtualNow`
let virtualNow = 0;
const RealDate = Date;
class FakeDate extends RealDate {
  constructor(...a: unknown[]) {
    if (a.length === 0) super(virtualNow);
    else super(...(a as [number]));
  }
  static now(): number { return virtualNow; }
}
(globalThis as { Date: DateConstructor }).Date = FakeDate as unknown as DateConstructor;
// offline: every fetch fails like an unreachable host (ESPN etc.)
globalThis.fetch = (async () => { throw new TypeError('fetch failed'); }) as typeof fetch;
// silence the JSON logger
const realWrite = process.stdout.write.bind(process.stdout);
(process.stdout as { write: unknown }).write = () => true;

const [tracePath, outDir] = process.argv.slice(2) as [string, string];
mkdirSync(outDir, { recursive: true });

const { loadConfig } = await import('#core/config.ts');
const { withTransaction } = await import('#core/db.ts');
const { openTrenoDb } = await import('#gtfs/setup.ts');
const { ch } = await import('#storage/clickhouse.ts');
const { updateProviderHealth } = await import('#storage/observations.ts');
const { refreshSegmentStats } = await import('#storage/segments.ts');
const { parseMiaTrain, miaRelevantHash } = await import('#providers/mia.ts');
const { parseVtTrain, vtRelevantHash } = await import('#providers/vt.ts');
const { refreshCalendar } = await import('#collector/events.ts');
const { Collector } = await import('#collector/poller.ts');

const chFd = openSync(join(outDir, 'ch.jsonl'), 'w');
let chRows = 0;
let chBuf: string[] = [];
const chFlush = () => { if (chBuf.length) { writeSync(chFd, chBuf.join('')); chBuf = []; } };
(ch as unknown as { queue: (t: string, r: unknown) => void }).queue = (t, r) => { chBuf.push(t + '\t' + JSON.stringify(r) + '\n'); chRows++; if (chBuf.length >= 10000) chFlush(); };
(ch as unknown as { client: unknown }).client = { insert: async () => {} }; // enabled → queue() is reached

const cfg = loadConfig();
const db = openTrenoDb(cfg);
const c = new Collector(db, cfg, []) as unknown as {
  tracked: Map<string, Record<string, unknown>>;
  refreshDiscovery(): void;
  storeMia(tr: unknown, f: unknown, fetchedAt: number): void;
  storeVt(tr: unknown, ref: unknown, f: unknown, fetchedAt: number): void;
};

const events = readFileSync(tracePath, 'utf8').trim().split('\n').map((l) => JSON.parse(l));
const romeYmd = (ms: number) => new Intl.DateTimeFormat('en-CA', { timeZone: 'Europe/Rome', year: 'numeric', month: '2-digit', day: '2-digit' }).format(new RealDate(ms));
const ymdMinus1 = (ymd: string) => { const d = new RealDate(ymd + 'T00:00:00Z'); d.setUTCDate(d.getUTCDate() - 1); return d.toISOString().slice(0, 10); };

function findTracked(num: string, serviceDate: string): Record<string, unknown> {
  for (const sd of [serviceDate, ymdMinus1(serviceDate)]) {
    const tr = c.tracked.get(sd + '|' + num);
    if (tr) return tr;
  }
  const tr = { runId: null, trainNumber: num, serviceDate, schedDepEpoch: null, schedArrEpoch: null, watch: false, vtRef: null, vtRefTriedAt: 0, nextMiaAt: 0, nextVtAt: 0, lastState: null };
  c.tracked.set(serviceDate + '|' + num, tr);
  return tr;
}

let lastDiscovery = -Infinity;
let lastStats = -Infinity;
let calendarDone = false;
let n = 0;
const t0 = RealDate.now();
for (const e of events) {
  virtualNow = e.t;
  if (!calendarDone) { calendarDone = true; await refreshCalendar(db); }
  if (virtualNow - lastDiscovery > 60_000) { lastDiscovery = virtualNow; c.refreshDiscovery(); }
  if (virtualNow - lastStats > 600_000) { lastStats = virtualNow; refreshSegmentStats(db); }
  let text = '';
  if (e.kind === 'ok' || e.kind === 'same') text = Buffer.from(zstdDecompressSync(readFileSync(e.file))).toString('utf8');
  if (e.kind === 'bad') text = Buffer.from(zstdDecompressSync(readFileSync(e.file))).toString('utf8').slice(0, 200);
  const ok = e.status >= 200 && e.status < 300;
  const result = { ok, status: e.status, text, etag: null, lastModified: null, latencyMs: 120, error: ok ? null : 'HTTP ' + String(e.status) };
  if (e.src === 'mia') {
    const tr = findTracked(e.num, romeYmd(e.t));
    try {
      const snapshot = result.ok ? parseMiaTrain(result.text) : null;
      const f = { raw: result.text, result, snapshot, relevantHash: snapshot ? miaRelevantHash(snapshot) : '' };
      withTransaction(db, () => c.storeMia(tr, f, e.t));
    } catch (err) {
      updateProviderHealth(db, 'mia', { ok: false, latencyMs: null, error: String(err) });
    }
  } else {
    const ref = { trainNumber: e.num, originCode: e.origin, departureEpochMs: e.dep, label: null };
    const tr = findTracked(e.num, romeYmd(e.dep));
    tr.vtRef = ref;
    try {
      const snapshot = result.ok ? parseVtTrain(result.text, ref) : null;
      const f = { raw: result.text, result, snapshot, relevantHash: snapshot ? vtRelevantHash(snapshot) : '' };
      withTransaction(db, () => c.storeVt(tr, ref, f, e.t));
    } catch (err) {
      updateProviderHealth(db, 'viaggiatreno', { ok: false, latencyMs: null, error: String(err) });
    }
  }
  if (++n % 10000 === 0) process.stderr.write(`node replay: ${n}/${events.length} (${Math.round((RealDate.now() - t0) / 1000)}s)\n`);
}
chFlush();
closeSync(chFd);
db.close();
realWrite('');
process.stderr.write(`node replay: done ${n} events in ${Math.round((RealDate.now() - t0) / 1000)}s, ${chRows} ch rows\n`);
