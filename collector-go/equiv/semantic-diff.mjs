/**
 * Semantic diff of two collectors that ran side by side in real time
 * (side-by-side.sh). Wall-clock columns (fetched_at, ts, created_at,
 * updated_at, generated_at, ...) and poll timing legitimately differ, so
 * this compares WHAT was written: run identities, snapshot versions per
 * entity, observation content, final stop events, alerts, conflicts,
 * segments, and per-table row counts. Reports overlap percentages.
 *
 *   node semantic-diff.mjs <node.db> <go.db>
 */
import { DatabaseSync } from 'node:sqlite';
const [a, b] = process.argv.slice(2).map((p) => new DatabaseSync(p, { readOnly: true }));
const q = (db, sql) => db.prepare(sql).all();
const checks = [
  ['train_runs (run_key, origin, dest, sched, trip, route)', 'SELECT run_key, origin_stop_id, destination_stop_id, sched_dep_sec, sched_arr_sec, sched_dep_epoch, sched_arr_epoch, gtfs_trip_id, route_id, first_seen_source FROM train_runs'],
  ['train_run_sources (run_key, source, source_key)', 'SELECT r.run_key, s.source, s.source_key FROM train_run_sources s JOIN train_runs r ON r.id=s.run_id'],
  ['source_snapshots versions (source, entity, payload_hash, relevant_hash)', 'SELECT DISTINCT source, entity_key, payload_hash, relevant_hash, parser_version FROM source_snapshots'],
  ['train_observations content (run, source, observed_at, delay, location, status, flags, crowding)', 'SELECT r.run_key, o.source, o.observed_at, o.delay_seconds, o.location_id, o.location_name, o.location_kind, o.status, o.raw_hash, o.crowding_pct, o.crowding_label FROM train_observations o JOIN train_runs r ON r.id=o.run_id'],
  ['train_stop_events final (run, stop, seq, sched, actuals, delays, platform, cancelled)', 'SELECT r.run_key, e.stop_id, e.stop_sequence, e.sched_arr_epoch, e.sched_dep_epoch, e.actual_arr_epoch, e.actual_dep_epoch, e.arr_delay_sec, e.dep_delay_sec, e.platform_actual, e.platform_is_actual, e.cancelled FROM train_stop_events e JOIN train_runs r ON r.id=e.run_id'],
  ['service_alerts (source, run, title, severity, payload_hash)', 'SELECT a.source, r.run_key, a.title, a.severity, a.payload_hash FROM service_alerts a LEFT JOIN train_runs r ON r.id=a.run_id'],
  ['segment_observation (segment, run, entered, left, runtime, delays)', 'SELECT s.segment_id, r.run_key, s.entered_at, s.left_at, s.runtime_sec, s.entry_delay_sec, s.exit_delay_sec, s.delay_delta_sec, s.time_of_day_sec, s.weekday FROM segment_observation s JOIN train_runs r ON r.id=s.run_id'],
  ['source_conflicts (run, field, values, sources, spread)', 'SELECT r.run_key, c.field, c.value_a, c.value_b, c.source_a, c.source_b, c.spread_seconds, c.observed_at FROM source_conflicts c JOIN train_runs r ON r.id=c.run_id'],
  ['rail_locations (key, name, type)', 'SELECT key, name, type FROM rail_locations'],
  ['train_state status (run, status, confidence, delay)', "SELECT r.run_key, json_extract(s.state_json,'$.status') st, json_extract(s.state_json,'$.operatorDelaySec') d, json_extract(s.state_json,'$.destinationOperatorEta') eta FROM train_state s JOIN train_runs r ON r.id=s.run_id"],
  ['calendar_events', 'SELECT source, external_id, kind, title, start_epoch, end_epoch, scope, stations_csv FROM calendar_events'],
];
let worst = 100;
for (const [name, sql] of checks) {
  const sa = new Set(q(a, sql).map((r) => JSON.stringify(r)));
  const sb = new Set(q(b, sql).map((r) => JSON.stringify(r)));
  let both = 0; for (const x of sa) if (sb.has(x)) both++;
  const union = sa.size + sb.size - both;
  const pct = union === 0 ? 100 : (both / union) * 100;
  worst = Math.min(worst, pct);
  console.log(`${pct.toFixed(1).padStart(6)}%  node=${String(sa.size).padStart(6)} go=${String(sb.size).padStart(6)} common=${String(both).padStart(6)}  ${name}`);
}
console.log('\nrow counts (all tables):');
for (const { name } of q(a, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'gtfs_%' AND name NOT LIKE 'atm_%' ORDER BY name")) {
  const na = q(a, `SELECT COUNT(*) n FROM "${name}"`)[0].n, nb = q(b, `SELECT COUNT(*) n FROM "${name}"`)[0].n;
  console.log(`  ${name.padEnd(24)} node=${String(na).padStart(7)} go=${String(nb).padStart(7)}`);
}
const pc = (db) => q(db, 'SELECT model_version, COUNT(*) n FROM predictions GROUP BY 1').map((r) => r.model_version + ':' + r.n).join(' ');
console.log(`\npredictions by model: node ${pc(a)} | go ${pc(b)}`);
console.log(`provider_health: node ${JSON.stringify(q(a, 'SELECT source, state, ok_count, err_count FROM provider_health'))}`);
console.log(`provider_health: go   ${JSON.stringify(q(b, 'SELECT source, state, ok_count, err_count FROM provider_health'))}`);
