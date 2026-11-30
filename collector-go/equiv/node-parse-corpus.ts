/**
 * Parse every archived raw response with the NODE providers and print one
 * JSON line per file: {file, snap, rel, err}. The Go side (treno-equiv
 * parse) prints the same; equiv/run-parse-equiv.sh diffs them.
 *
 *   npx tsx collector-go/equiv/node-parse-corpus.ts <dir> [<dir>...]
 */
import { readdirSync, readFileSync } from 'node:fs';
import { join, basename } from 'node:path';
import { zstdDecompressSync } from 'node:zlib';
import { parseMiaTrain, miaRelevantHash } from '#providers/mia.ts';
import { parseVtTrain, vtRelevantHash } from '#providers/vt.ts';

for (const dir of process.argv.slice(2)) {
  const files = readdirSync(dir).filter((f) => f.endsWith('.json.zst')).sort();
  for (const f of files) {
    const raw = Buffer.from(zstdDecompressSync(readFileSync(join(dir, f)))).toString('utf8');
    const out: Record<string, unknown> = { file: basename(dir) + '/' + f };
    try {
      if (f.startsWith('train_')) {
        const s = parseMiaTrain(raw);
        out.snap = s;
        out.rel = s ? miaRelevantHash(s) : '';
      } else {
        const m = f.match(/^(.*)_([^_]+)_(\d+)_(\d+)\.json\.zst$/)!;
        const ref = { trainNumber: m[1]!, originCode: m[2]!, departureEpochMs: Number(m[3]), label: null };
        const s = parseVtTrain(raw, ref);
        out.snap = s;
        out.rel = s ? vtRelevantHash(s) : '';
      }
    } catch (e) {
      out.err = String(e);
    }
    process.stdout.write(JSON.stringify(out) + '\n');
  }
}
