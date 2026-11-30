// LEGACY ORACLE — verbatim copy of the pre-streaming implementation (git
// 6e66d06), changed only to take db/now as parameters and return instead of
// writing files / exiting. Tests assert the streaming code reproduces it.
import type { FeatureInput } from '../../src/model.ts';

const cap = (v: number, lim: number): number => Math.max(-lim, Math.min(lim, v));

export function featureRow(x: FeatureInput): number[] {
  const horizonSec = x.schedArrEpoch != null ? Math.max(0, (x.schedArrEpoch - x.generatedAt) / 1000) : 1800;
  const opDelay = x.operatorEtaEpoch != null && x.schedArrEpoch != null ? cap((x.operatorEtaEpoch - x.schedArrEpoch) / 1000, 1800) : 0;
  const ourDelay = x.schedArrEpoch != null ? cap((x.ourP50 - x.schedArrEpoch) / 1000, 1800) : 0;
  const indepDelay = x.independentP50 != null && x.schedArrEpoch != null ? cap((x.independentP50 - x.schedArrEpoch) / 1000, 1800) : 0;
  const hourRome = new Date(x.generatedAt).toLocaleString('en-GB', { timeZone: 'Europe/Rome', hour: 'numeric', hour12: false });
  const hour = Number(hourRome) || 12;
  const peak = (hour >= 7 && hour < 9) || (hour >= 16 && hour < 19) ? 1 : 0;
  return [
    1,
    Math.log1p(horizonSec) / 8,
    opDelay / 600,
    ourDelay / 600,
    indepDelay / 600,
    x.operatorWeight,
    x.statsCoverage,
    Math.log1p(x.remainingSegments) / 3,
    cap(x.corridorAdjustSec, 600) / 300,
    x.anchorKind === 'actual_dep' || x.anchorKind === 'actual_arr' ? 1 : 0,
    x.anchorKind == null ? 1 : 0,
    Math.sin((2 * Math.PI * hour) / 24),
    Math.cos((2 * Math.PI * hour) / 24),
    peak,
    cap(x.originDepDelaySec ?? 0, 1800) / 600,
    cap(x.trainHistoryDelaySec ?? 0, 1800) / 600,
    cap(x.networkDelaySec ?? 0, 900) / 300,
    cap(x.operatorEtaDriftSec ?? 0, 600) / 300,
    Math.min(x.alertsRun24h ?? 0, 10) / 5,
    Math.min(x.alertsRoute24h ?? 0, 10) / 5,
    Math.min(x.precipMm ?? 0, 10) / 5,
    x.strikeActive ?? 0,
    cap(x.eventHoursToStart ?? 24, 24) / 24,
    x.holiday ?? 0,
    cap(x.upstreamStopMaxDelaySec ?? 0, 1800) / 600,
    Math.min(x.upstreamStopDelayedCount ?? 0, 10) / 5,
    cap(x.routeEncSec ?? 0, 600) / 300,
    cap(x.etaAccelSec ?? 0, 1200) / 600,
    cap(x.delaySourceSpreadSec ?? 0, 1800) / 600,
  ];
}
