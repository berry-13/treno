/**
 * Record parse fixtures FROM THE NODE PROVIDERS for the Go unit tests:
 * a deterministic sample of archived payloads (every Nth file per dir, all
 * payloads Node parses to null, alert-carrying MIA payloads, plus synthetic
 * edge cases), each stored with the Node parser's output.
 *
 *   npx tsx collector-go/equiv/make-parse-fixtures.ts <outFile.jsonl> <dir>...
 * (then zstd -19 it into collector-go/testdata/parse-fixtures.jsonl.zst)
 */
import { readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { zstdDecompressSync } from 'node:zlib';
import { parseMiaTrain, miaRelevantHash } from '#providers/mia.ts';
import { parseVtTrain, vtRelevantHash, type VtTrainRef } from '#providers/vt.ts';

const [outFile, ...dirs] = process.argv.slice(2) as [string, ...string[]];
const lines: string[] = [];
function rec(kind: 'mia' | 'vt', name: string, raw: string, ref?: VtTrainRef) {
  const o: Record<string, unknown> = { kind, name, raw, ref: ref ?? null };
  try {
    const s = kind === 'mia' ? parseMiaTrain(raw) : parseVtTrain(raw, ref!);
    o.snap = s;
    o.rel = s ? (kind === 'mia' ? miaRelevantHash(s) : vtRelevantHash(s)) : '';
  } catch (e) { o.err = String(e); }
  lines.push(JSON.stringify(o));
}
for (const dir of dirs) {
  const files = readdirSync(dir).filter((f) => f.endsWith('.json.zst')).sort();
  const step = Math.max(1, Math.floor(files.length / 60));
  let alerts = 0;
  files.forEach((f, i) => {
    const raw = Buffer.from(zstdDecompressSync(readFileSync(join(dir, f)))).toString('utf8');
    const isMia = f.startsWith('train_');
    let take = i % step === 0;
    if (isMia) {
      const s = parseMiaTrain(raw);
      if (s == null) take = true;
      else if (s.alerts.length > 0 && alerts < 15) { take = true; alerts++; }
    }
    if (!take) return;
    if (isMia) rec('mia', f, raw);
    else {
      const m = f.match(/^(.*)_([^_]+)_(\d+)_(\d+)\.json\.zst$/)!;
      rec('vt', f, raw, { trainNumber: m[1]!, originCode: m[2]!, departureEpochMs: Number(m[3]), label: null });
    }
  });
}
// synthetic edge cases (shapes the archive does not contain)
const ref: VtTrainRef = { trainNumber: '2177', originCode: 'S01700', departureEpochMs: 1795302000000, label: null };
const synth: Array<['mia' | 'vt', string, string]> = [
  ['mia', 'syn-empty', ''], ['mia', 'syn-notjson', '<html>Access Denied</html>'], ['mia', 'syn-emptyarr', '[]'],
  ['mia', 'syn-null-journey', '[null]'], ['mia', 'syn-no-date', '[{"journey_list":[{"train":{"train_id":"1"}}]}]'],
  ['mia', 'syn-null-leg', '[{"date":"20261122","journey_list":[null]}]'],
  ['mia', 'syn-minimal', '[{"date":"20261122","dep_time":"25:10","journey_list":[{"train":{"train_name":"9","delay":2.5,"actual_time":"23:59:30","suppression_type":0,"alerts":["x",{"title":null,"testo":7},[1,2]]},"pass_list":[{"station":{"station_id":"S1"},"arr_time":"00:10","actual_data":{"arr_actual_time":"00:12:00","arr_delay_actual":-0.5}},5,{"dep_date_time":"2026-11-22T22:00:00Z","cancelled":true,"is_actual_platform":false,"platform":""}]}]}]'],
  ['mia', 'syn-dup-keys', '[{"date":"20261122","date":"20261123","journey_list":[{"train":{"train_id":"77","2":"b","1":"a","delay":1e2}}]}]'],
  ['mia', 'syn-unicode', '[{"date":"20261122","journey_list":[{"train":{"train_id":"78","actual_station":"PIAZZA \\u00e8 \\ud83d\\ude80 \\u2028 BIVIO","alerts":[{"title":"\\u0000ctl \\"q\\" \\\\ é"}]}}]}]'],
  ['vt', 'syn-vt-empty', ''], ['vt', 'syn-vt-array', '[1,2]'], ['vt', 'syn-vt-null-fermata', '{"fermate":[null]}'],
  ['vt', 'syn-vt-strings', '{"ritardo":"3","tipoTreno":" -- ","codLocOrig":"0","fermate":[{"id":"S01700","progressivo":"2.5","partenza_teorica":"1795330000","arrivo_teorico":17953,"ritardoArrivo":"x","binarioProgrammatoArrivoCodice":"4 "}],"fermateSoppresse":[{}],"compRitardo":["a",null],"oraUltimoRilevamento":0}'],
];
for (const [k, n, raw] of synth) rec(k, n, raw, k === 'vt' ? ref : undefined);
writeFileSync(outFile, lines.join('\n') + '\n');
console.error(`fixtures: ${lines.length}`);
