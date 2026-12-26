/**
 * The drain projection as it was before the pool model stopped storing flat stretches, copied
 * unchanged from commit e2354a5d. It stores every account at every step. quotaPoolProjection.test.ts
 * holds the model to it; change both together when the forecast itself is meant to change.
 */

import {
  HOUR_MS,
  MINUTE_MS,
  DEFAULT_PROJECTION_STEP_MS,
  nextResetAfter,
  type DrainOptions,
  type FirstEmpty,
  type PoolJump,
  type SeriesPoint,
  type SimAccount,
} from '../../src/features/quota/poolModel';

interface DrainSimulation {
  points: SeriesPoint[];
  ratePoints: SeriesPoint[];
  accountPoints: Map<string, SeriesPoint[]>;
  accountRatePoints: Map<string, SeriesPoint[]>;
  resets: PoolJump[];
  poolEmptyAt: number | null;
  firstEmpty: FirstEmpty | null;
}

const EPSILON = 1e-6;
const RESET_MERGE_MS = MINUTE_MS;
const clampPercent = (value: number): number => Math.min(100, Math.max(0, value));

const soonestResetOrder = (a: SimAccount, b: SimAccount): number => {
  const ar = a.nextReset ?? Infinity;
  const br = b.nextReset ?? Infinity;
  if (ar !== br) return ar - br;
  return a.authIndex < b.authIndex ? -1 : a.authIndex > b.authIndex ? 1 : 0;
};

export function simulateDrain(
  input: readonly SimAccount[],
  options: DrainOptions
): DrainSimulation {
  const { start, end } = options;
  const recentRate = Math.max(0, options.ratePerHour);
  const sustainedRate = Math.max(0, options.sustainedRatePerHour ?? recentRate);
  const stepMs = Math.max(MINUTE_MS, options.stepMs ?? DEFAULT_PROJECTION_STEP_MS);
  const accounts = input.map((account) => ({
    ...account,
    remaining: clampPercent(account.remaining),
    shortWindow: account.shortWindow ? { ...account.shortWindow } : undefined,
  }));

  const points: SeriesPoint[] = [];
  const ratePoints: SeriesPoint[] = [];
  const accountPoints = new Map<string, SeriesPoint[]>(accounts.map((a) => [a.authIndex, []]));
  const accountRatePoints = new Map<string, SeriesPoint[]>(accounts.map((a) => [a.authIndex, []]));
  const resets: PoolJump[] = [];
  let poolEmptyAt: number | null = null;
  let firstEmpty: FirstEmpty | null = null;

  const pooled = () => accounts.reduce((sum, a) => sum + a.remaining * a.share, 0);
  const emit = (t: number) => {
    points.push({ t, value: pooled() });
    accounts.forEach((a) =>
      accountPoints.get(a.authIndex)!.push({ t, value: a.remaining * a.share })
    );
  };
  const noteFirstEmpty = (account: SimAccount, at: number) => {
    if (!firstEmpty) firstEmpty = { authIndex: account.authIndex, label: account.label, at };
  };

  // Accounts already dry at the start count as empty "now".
  [...accounts].sort(soonestResetOrder).forEach((account) => {
    if (account.remaining <= EPSILON) noteFirstEmpty(account, start);
  });
  if (accounts.length > 0 && pooled() <= EPSILON) poolEmptyAt = start;

  emit(start);
  let t = start;
  while (t < end) {
    const gridNext = Math.min(t + stepMs, end);
    let segmentEnd = gridNext;
    accounts.forEach((a) => {
      for (const reset of [a.nextReset, a.shortWindow?.nextReset]) {
        if (reset != null && reset > t && reset < segmentEnd) segmentEnd = reset;
      }
    });
    const hours = (segmentEnd - t) / HOUR_MS;
    // Integrate the blend, so changing chart resolution cannot change demand.
    const recentWeight =
      (24 / hours) *
      (Math.exp(-(t - start) / (24 * HOUR_MS)) - Math.exp(-(segmentEnd - start) / (24 * HOUR_MS)));
    const rate = sustainedRate + (recentRate - sustainedRate) * recentWeight;

    // Drain this segment in soonest-reset-first order, tracking exact crossings.
    let demand = rate * hours;
    let elapsedDemand = 0;
    const consumedBy = new Map<string, number>();
    const poolBefore = pooled();
    for (const account of [...accounts].sort(soonestResetOrder)) {
      if (demand <= EPSILON) break;
      const short = account.shortWindow;
      const shortAvailable = short ? short.remaining * short.ratio * account.share : Infinity;
      const available = Math.min(account.remaining * account.share, shortAvailable);
      if (available <= EPSILON || account.share <= 0) continue;
      const take = Math.min(available, demand);
      account.remaining = Math.max(0, account.remaining - take / account.share);
      if (short)
        short.remaining = Math.max(0, short.remaining - take / account.share / short.ratio);
      demand -= take;
      elapsedDemand += take;
      consumedBy.set(account.authIndex, take);
      if (account.remaining <= EPSILON) {
        account.remaining = 0;
        noteFirstEmpty(account, t + (elapsedDemand / rate) * HOUR_MS);
      }
    }

    const consumed = elapsedDemand;
    const segmentRate = hours > 0 ? consumed / hours : 0;
    if (poolEmptyAt === null && poolBefore > EPSILON && pooled() <= EPSILON && rate > 0) {
      const emptyAt = t + (poolBefore / rate) * HOUR_MS;
      poolEmptyAt = emptyAt;
      // Kink exactly where the pool runs dry, and drop the rate to 0 there.
      if (emptyAt < segmentEnd) {
        points.push({ t: emptyAt, value: 0 });
        ratePoints.push({ t, value: rate }, { t: emptyAt, value: rate });
        ratePoints.push({ t: emptyAt, value: 0 }, { t: segmentEnd, value: 0 });
      } else {
        ratePoints.push({ t, value: rate }, { t: segmentEnd, value: rate });
      }
    } else {
      ratePoints.push({ t, value: segmentRate }, { t: segmentEnd, value: segmentRate });
    }
    accounts.forEach((a) => {
      const perHour = hours > 0 ? (consumedBy.get(a.authIndex) ?? 0) / hours : 0;
      accountRatePoints
        .get(a.authIndex)!
        .push({ t, value: perHour }, { t: segmentEnd, value: perHour });
    });

    t = segmentEnd;
    emit(t);

    // Refill accounts whose window resets now; vertical step in the series.
    let refill = 0;
    accounts.forEach((a) => {
      const short = a.shortWindow;
      if (short && short.nextReset <= t) {
        short.remaining = 100;
        short.nextReset = nextResetAfter(short.nextReset, short.periodMs / HOUR_MS, t)!;
      }
      if (a.nextReset === null || a.nextReset > t) return;
      refill += (100 - a.remaining) * a.share;
      a.remaining = 100;
      a.nextReset = a.periodMs ? nextResetAfter(a.nextReset, a.periodMs / HOUR_MS, t) : null;
    });
    if (refill > EPSILON) {
      emit(t);
      const value = pooled();
      const last = resets[resets.length - 1];
      if (last && t - last.t <= RESET_MERGE_MS) {
        last.amount += refill;
        last.value = value;
      } else {
        resets.push({ t, amount: refill, value, projected: true });
      }
    }
  }

  return { points, ratePoints, accountPoints, accountRatePoints, resets, poolEmptyAt, firstEmpty };
}
