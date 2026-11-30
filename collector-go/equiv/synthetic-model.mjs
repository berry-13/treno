/**
 * Deterministic synthetic residual model (data/models/residual-v1.json) that
 * exercises every serving branch: GBM method with trees over all 29
 * features (incl. hour sin/cos and log1p horizon), stacked stop model,
 * conformal buckets and per-route encoding. Values are arbitrary but fixed.
 *
 *   node synthetic-model.mjs [ridge] > model.json
 */
let s = 42;
const rnd = () => ((s = (s * 1103515245 + 12345) % 2147483648) / 2147483648);
const N = 29;
const vec = (scale) => Array.from({ length: N }, () => (rnd() - 0.5) * scale);
function tree(depth) {
  if (depth === 3) return { leaf: (rnd() - 0.5) * 120 };
  const f = 1 + Math.floor(rnd() * (N - 1));
  return { f, thr: (rnd() - 0.5) * 2, left: tree(depth + 1), right: tree(depth + 1) };
}
const forest = (n) => ({ base: (rnd() - 0.5) * 30, lr: 0.08, trees: Array.from({ length: n }, () => tree(0)) });
const ridgeOnly = process.argv[2] === 'ridge';
const model = {
  version: 'synthetic-equiv-1', trainedAt: 1795000000000, trainRows: 1, valRows: 1,
  valMae: { heuristic: 100.5, model: 90.25, operator: 95 },
  valCoverage10to90: { heuristic: 0.8, model: 0.81 },
  ridge: vec(40), pin10: vec(10), pin90: vec(10),
  ...(ridgeOnly ? {} : {
    conformal: [{ maxHorizonSec: 900, offsetSec: 95.5 }, { maxHorizonSec: 3600, offsetSec: 180.25 }, { maxHorizonSec: 1e9, offsetSec: 300 }],
    method: 'gbm', gbm: forest(60), stack: { gbm: forest(40), weight: 0.62 },
    routeEncoding: { RE_11: 33.5, R_1: -12.25, S_1: 7, RE_2: 15 },
  }),
};
process.stdout.write(JSON.stringify(model));
