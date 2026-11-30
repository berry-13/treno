/**
 * Resource sampler for the side-by-side run: every 5 s, for each labelled
 * process tree, sum RSS, CPU ticks (utime+stime) and block-device bytes
 * written (/proc/<pid>/io write_bytes). Writes CSV and prints a summary.
 *
 *   node sample.mjs <out.csv> node=<pid> go=<pid> ...
 */
import { readFileSync, readdirSync, writeFileSync, appendFileSync } from 'node:fs';
const [out, ...specs] = process.argv.slice(2);
const targets = specs.map((s) => { const [label, pid] = s.split('='); return { label, pid: Number(pid), samples: [], lastCpu: new Map(), lastIo: new Map(), cpuTicks: 0, ioBytes: 0 }; });
const HZ = 100;
function tree(pid) {
  const kids = new Map();
  for (const p of readdirSync('/proc')) {
    if (!/^\d+$/.test(p)) continue;
    try { const st = readFileSync(`/proc/${p}/stat`, 'utf8'); const ppid = Number(st.slice(st.lastIndexOf(')') + 2).split(' ')[1]); (kids.get(ppid) ?? kids.set(ppid, []).get(ppid)).push(Number(p)); } catch {}
  }
  const outp = [pid]; for (let i = 0; i < outp.length; i++) outp.push(...(kids.get(outp[i]) ?? []));
  return outp;
}
writeFileSync(out, 't,label,rss_mb,cpu_pct,write_mb_total\n');
const t0 = Date.now();
let last = Date.now();
function sample() {
  const now = Date.now(); const dt = (now - last) / 1000; last = now;
  let alive = 0;
  for (const tg of targets) {
    let rss = 0, dCpu = 0, dIo = 0;
    for (const p of tree(tg.pid)) {
      try {
        const st = readFileSync(`/proc/${p}/stat`, 'utf8').slice(readFileSync(`/proc/${p}/stat`, 'utf8').lastIndexOf(')') + 2).split(' ');
        const cpu = Number(st[11]) + Number(st[12]);
        dCpu += cpu - (tg.lastCpu.get(p) ?? 0); tg.lastCpu.set(p, cpu);
        const m = readFileSync(`/proc/${p}/status`, 'utf8').match(/VmRSS:\s+(\d+)/); if (m) rss += Number(m[1]);
        const io = readFileSync(`/proc/${p}/io`, 'utf8').match(/^write_bytes:\s+(\d+)/m);
        if (io) { const b = Number(io[1]); dIo += b - (tg.lastIo.get(p) ?? 0); tg.lastIo.set(p, b); }
        alive++;
      } catch {}
    }
    tg.cpuTicks += dCpu; tg.ioBytes += dIo;
    const s = { t: (now - t0) / 1000, rss: rss / 1024, cpu: (dCpu / HZ) / dt * 100, io: tg.ioBytes / 1048576 };
    if (rss > 0) tg.samples.push(s);
    appendFileSync(out, `${s.t.toFixed(0)},${tg.label},${s.rss.toFixed(1)},${s.cpu.toFixed(2)},${s.io.toFixed(2)}\n`);
  }
  if (alive === 0) finish();
}
const iv = setInterval(sample, 5000);
function finish() {
  clearInterval(iv);
  const wall = (Date.now() - t0) / 1000;
  for (const tg of targets) {
    const s = tg.samples.filter((x) => x.t > 120); // skip 2 min warm-up (GTFS check, first discovery)
    const avg = (f) => s.reduce((a, x) => a + f(x), 0) / Math.max(1, s.length);
    const pct = (f, q) => { const v = s.map(f).sort((a, b) => a - b); return v[Math.min(v.length - 1, Math.floor(q * v.length))] ?? 0; };
    console.log(`${tg.label.padEnd(5)} cpu avg=${avg((x) => x.cpu).toFixed(2)}% p95=${pct((x) => x.cpu, 0.95).toFixed(1)}%  total=${(tg.cpuTicks / HZ).toFixed(1)}s/${wall.toFixed(0)}s | rss avg=${avg((x) => x.rss).toFixed(0)}MB max=${Math.max(0, ...s.map((x) => x.rss)).toFixed(0)}MB | disk writes=${(tg.ioBytes / 1048576).toFixed(1)}MB`);
  }
  process.exit(0);
}
process.on('SIGTERM', finish);
process.on('SIGINT', finish);
