/**
 * Run a command and report wall time, CPU time and peak RSS of the whole
 * process tree (sampled from /proc every 200 ms; CPU from the reaped
 * children's rusage). Linux only.
 *
 *   node measure.mjs <label> <cmd> [args...]
 */
import { spawn } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';

const [label, cmd, ...args] = process.argv.slice(2);
const t0 = performance.now();
const child = spawn(cmd, args, { stdio: 'inherit' });
let peak = 0;
function tree(pid) {
  const kids = new Map();
  for (const p of readdirSync('/proc')) {
    if (!/^\d+$/.test(p)) continue;
    try { const st = readFileSync(`/proc/${p}/stat`, 'utf8'); const ppid = Number(st.slice(st.lastIndexOf(')') + 2).split(' ')[1]); (kids.get(ppid) ?? kids.set(ppid, []).get(ppid)).push(Number(p)); } catch {}
  }
  const out = [pid]; for (let i = 0; i < out.length; i++) out.push(...(kids.get(out[i]) ?? []));
  return out;
}
const iv = setInterval(() => {
  let rss = 0;
  for (const p of tree(child.pid)) { try { const m = readFileSync(`/proc/${p}/status`, 'utf8').match(/VmRSS:\s+(\d+)/); if (m) rss += Number(m[1]); } catch {} }
  peak = Math.max(peak, rss);
}, 200);
child.on('exit', (code) => {
  clearInterval(iv);
  const ru = process.resourceUsage(); // includes waited-for children? no → use /proc self children times
  const st = readFileSync('/proc/self/stat', 'utf8').slice(readFileSync('/proc/self/stat', 'utf8').lastIndexOf(')') + 2).split(' ');
  const hz = 100; const cutime = Number(st[13]) / hz, cstime = Number(st[14]) / hz;
  void ru;
  console.error(`[measure] ${label}: wall=${((performance.now() - t0) / 1000).toFixed(1)}s cpu(user+sys)=${(cutime + cstime).toFixed(1)}s peakRSS=${(peak / 1024).toFixed(0)}MB exit=${code}`);
  process.exit(code ?? 1);
});
