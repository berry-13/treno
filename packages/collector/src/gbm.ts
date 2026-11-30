/**
 * Minimal gradient-boosted regression trees (squared loss), dependency-free.
 * Depth-3 trees, quantile candidate splits, row subsampling for split
 * finding on large nodes. Trains on ~30k rows in a few seconds on an M-series
 * laptop — transit ETA is a small tabular problem; no GPU required.
 *
 * The core works on a row-major Float64Array (FlatMatrix): an array of
 * per-row JS arrays costs ~2x the memory of the doubles themselves, which
 * pushed the nightly trainer past its heap limit at ~1.5M rows. fitGBM keeps
 * the number[][] signature for small callers; the arithmetic is identical
 * either way (same values, same operation order).
 */
export interface GBTree {
  f?: number;
  thr?: number;
  left?: GBTree;
  right?: GBTree;
  leaf?: number;
}

export interface GBMForest {
  base: number;
  lr: number;
  trees: GBTree[];
}

/** n rows × d columns, row-major: row i, column f is data[i * d + f]. */
export interface FlatMatrix {
  data: Float64Array;
  n: number;
  d: number;
}

const MAX_SPLIT_ROWS = 5000;
const CANDIDATES = 8;

/** Copy an array-of-rows into a FlatMatrix (column count from row 0). */
export function toFlat(X: ArrayLike<number>[]): FlatMatrix {
  const n = X.length;
  const d = n > 0 ? X[0]!.length : 0;
  const data = new Float64Array(n * d);
  for (let i = 0; i < n; i++) data.set(X[i]!, i * d);
  return { data, n, d };
}

function predictTreeAt(t: GBTree, data: ArrayLike<number>, off: number): number {
  let node = t;
  while (node.leaf === undefined) {
    node = (data[off + node.f!]! <= node.thr!) ? node.left! : node.right!;
  }
  return node.leaf!;
}

export function predictGBM(m: GBMForest, x: ArrayLike<number>): number {
  return predictGBMAt(m, x, 0);
}

/** predictGBM on the row starting at data[off] (a FlatMatrix row: off = i * d). */
export function predictGBMAt(m: GBMForest, data: ArrayLike<number>, off: number): number {
  let p = m.base;
  for (const t of m.trees) p += m.lr * predictTreeAt(t, data, off);
  return p;
}

function fitTree(M: FlatMatrix, y: ArrayLike<number>, idx: Int32Array, depth: number, maxDepth: number, minLeaf: number): GBTree {
  const { data: X, d } = M;
  let sum = 0;
  for (const i of idx) sum += y[i]!;
  const mean = sum / idx.length;
  if (depth >= maxDepth || idx.length < minLeaf * 2) return { leaf: mean };

  // greedy variance-reduction split with quantile candidate thresholds
  let rows: ArrayLike<number> = idx;
  if (idx.length > MAX_SPLIT_ROWS) {
    const s = new Int32Array(MAX_SPLIT_ROWS);
    const step = idx.length / MAX_SPLIT_ROWS;
    for (let i = 0; i < MAX_SPLIT_ROWS; i++) s[i] = idx[Math.floor(i * step)]!;
    rows = s;
  }
  const nRows = rows.length;

  let best: { f: number; thr: number; gain: number } | null = null;
  const vals = new Array<number>(nRows);
  for (let f = 1; f < d; f++) { // col 0 is the bias constant — skip
    for (let k = 0; k < nRows; k++) vals[k] = X[rows[k]! * d + f]!;
    vals.sort((a, b) => a - b);
    const cands = new Set<number>();
    for (let k = 1; k <= CANDIDATES; k++) cands.add(vals[Math.floor((k / (CANDIDATES + 1)) * nRows)]!);
    for (const thr of cands) {
      let sl = 0, sr = 0, nl = 0, nr = 0;
      for (let k = 0; k < nRows; k++) {
        const i = rows[k]!;
        const v = X[i * d + f]!;
        const yv = y[i]!;
        if (v <= thr) { sl += yv; nl++; } else { sr += yv; nr++; }
      }
      if (nl < minLeaf || nr < minLeaf) continue;
      const gain = (sl * sl) / nl + (sr * sr) / nr - (sum * sum) / idx.length;
      if (gain > 0 && (best === null || gain > best.gain)) best = { f, thr, gain };
    }
  }
  if (best === null) return { leaf: mean };
  const bf = best.f, bthr = best.thr;
  const leftIdx = idx.filter((i) => X[i * d + bf]! <= bthr);
  const rightIdx = idx.filter((i) => X[i * d + bf]! > bthr);
  return {
    f: best.f,
    thr: best.thr,
    left: fitTree(M, y, leftIdx, depth + 1, maxDepth, minLeaf),
    right: fitTree(M, y, rightIdx, depth + 1, maxDepth, minLeaf),
  };
}

export function fitGBMFlat(M: FlatMatrix, y: ArrayLike<number>, rounds = 150, lr = 0.08, maxDepth = 3, minLeaf = 40): GBMForest {
  const { n, d, data } = M;
  let base = 0;
  for (let i = 0; i < n; i++) base += y[i]!;
  base /= n;
  const pred = new Float64Array(n).fill(base);
  const residual = new Float64Array(n);
  const all = new Int32Array(n);
  for (let i = 0; i < n; i++) all[i] = i;
  const trees: GBTree[] = [];
  for (let m = 0; m < rounds; m++) {
    for (let i = 0; i < n; i++) residual[i] = y[i]! - pred[i]!;
    const tree = fitTree(M, residual, all, 0, maxDepth, minLeaf);
    trees.push(tree);
    for (let i = 0; i < n; i++) pred[i]! += lr * predictTreeAt(tree, data, i * d);
  }
  return { base, lr, trees };
}

export function fitGBM(X: number[][], y: ArrayLike<number>, rounds = 150, lr = 0.08, maxDepth = 3, minLeaf = 40): GBMForest {
  return fitGBMFlat(toFlat(X), y, rounds, lr, maxDepth, minLeaf);
}
