/**
 * Record JS reference values for the Go core tests (testdata/core-cases.json):
 *   npx tsx collector-go/equiv/gen-core-cases.ts > collector-go/testdata/core-cases.json
 */
import { romeWallToEpoch, romeYmd, hmsToSeconds, secondsToHms } from '#core/time.ts';
const nums = [0, -0, 1, -1, 0.1, 0.30000000000000004, 1e21, 1e-7, 1.5e-7, 123456789012345680000, 1796061622338.5, 1795302000000, -2.5e-9, 5e-324, 1.7976931348623157e308, 0.000001, 0.0000001, 100, 1e15, 1e16, 123.456, -1795302000000.25, 2 ** 53, 2 ** 53 + 2, 4.35, 1 / 3];
const fmt = nums.map((n) => [n, String(n)]);
const walls: Array<[string, number, number]> = [];
for (const d of ['2026-03-29', '2026-03-28', '2026-10-25', '2026-10-24', '2026-11-22', '2026-07-01']) {
  for (const s of [0, 3600, 5400, 7200, 9000, 10800, 86399, 86400, 90000, 93600.5, 100000]) walls.push([d, s, romeWallToEpoch(d, s)]);
}
const ymds = [1795302000000, 1795301999999, 1774746000000, 1774749600000, 1792540800000, 1792544400000].map((e) => [e, romeYmd(e)]);
const hms = ['08:05', '25:10:30', ' 8:05', '8:5', 'ab:cd', '12:34:5x', '07:00:00', '1:2:3', '', '123456789'].map((h) => [h, hmsToSeconds(h)]);
const sec = [0, -61, 3661.5, 90061, -0.4].map((s) => [s, secondsToHms(s)]);
const rounds = [2.5, -2.5, 0.49999999999999994, -0.5, 1.5, -1.5, 1e16 + 1, -0.4].map((x) => [x, Math.round(x)]);
const strs = ['a"b\\c', '\u0000\u001f\u007f', 'é😀  <>&', '\b\f\n\r\t'].map((s) => [s, JSON.stringify(s)]);
console.log(JSON.stringify({ fmt, walls, ymds, hms, sec, rounds, strs }));
