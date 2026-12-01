/**
 * NODE_OPTIONS=--import=<this> for the side-by-side run: shifts the clock
 * exactly like TRENO_REPLAY_CLOCK_START does for the Go binary, and rewrites
 * fetch() URLs to TRENO_REPLAY_UPSTREAM like core.RewriteURL. No collector
 * code is modified.
 */
const start = Number(process.env.TRENO_REPLAY_CLOCK_START);
if (start > 0) {
  const RealDate = Date;
  const offset = start - RealDate.now();
  class ShiftedDate extends RealDate {
    constructor(...a) { if (a.length === 0) super(RealDate.now() + offset); else super(...a); }
    static now() { return RealDate.now() + offset; }
  }
  globalThis.Date = ShiftedDate;
}
const up = (process.env.TRENO_REPLAY_UPSTREAM ?? '').replace(/\/+$/, '');
if (up) {
  const realFetch = globalThis.fetch;
  globalThis.fetch = (input, init) => {
    const u = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const i = u.indexOf('://');
    return realFetch(i > 0 ? up + '/' + u.slice(0, i) + '/' + u.slice(i + 3) : u, init);
  };
}
