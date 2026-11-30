/**
 * Dump a treno SQLite DB as sorted JSON lines "table\trow" with SQLite
 * storage classes ({"c":[type,value]}), so INTEGER-vs-REAL and NULL
 * differences are visible. Static GTFS/ATM tables are summarized by count.
 *
 *   node dump-db.mjs <treno.db> > dump.tsv
 */
import { DatabaseSync } from 'node:sqlite';
// FULL=1 also dumps the static GTFS/ATM tables row by row.
const db = new DatabaseSync(process.argv[2], { readOnly: true });
const tables = db.prepare("SELECT name, sql FROM sqlite_master WHERE type='table' ORDER BY name").all();
const out = [];
for (const { name, sql } of tables) {
  out.push('~schema\t' + JSON.stringify([name, sql]));
  if (!process.env.FULL && (name.startsWith('gtfs_') || name.startsWith('atm_'))) {
    out.push(name + '\t' + JSON.stringify({ count: db.prepare(`SELECT COUNT(*) AS n FROM "${name}"`).get().n }));
    continue;
  }
  const cols = db.prepare(`PRAGMA table_info("${name}")`).all().map((c) => c.name);
  const sel = cols.map((c) => `typeof("${c}") AS "t_${c}", "${c}"`).join(', ');
  for (const r of db.prepare(`SELECT ${sel} FROM "${name}"`).all()) {
    const o = {};
    for (const c of cols) o[c] = [r['t_' + c], r[c]];
    out.push(name + '\t' + JSON.stringify(o));
  }
}
for (const { name, sql } of db.prepare("SELECT name, sql FROM sqlite_master WHERE type='index' ORDER BY name").all()) out.push('~index\t' + JSON.stringify([name, sql]));
out.sort();
process.stdout.write(out.join('\n') + '\n');
