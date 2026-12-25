/**
 * The pool projection keeps only the points where an account's line bends.
 * These tests hold it to a plain reference that visits every account at every
 * step, so what the chart draws cannot drift from the simple definition.
 */

import { describe, expect, test } from 'bun:test';
import { normalizeQuotaHistory, type QuotaHistory } from '../src/services/api/quotaHistory';
import { splitMistralBudgets } from '../src/utils/quota/mistralBudgets';
import {
  formatDayTick,
  formatMonthDay,
  formatResetInstant,
  formatWeekdayTime,
} from '../src/features/quota/poolFormat';
import {
  buildPoolView,
  DAY_MS as D,
  HOUR_MS as H,
  MINUTE_MS as M,
  nextResetAfter,
  remainingAt,
  sampleGrid,
  simulateDrain,
  type DrainOptions,
  type PoolView,
  type PoolViewOptions,
  type SeriesPoint,
  type SimAccount,
} from '../src/features/quota/poolModel';

const NOW = Date.UTC(2026, 10, 14, 12, 7);
const EPS = 1e-6;

/** Repeatable pseudo-random numbers in [0, 1). */
function randomFrom(seed: number) {
  let state = seed;
  return () => {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    return state / 2 ** 32;
  };
}

/** What a line reads just before and just after `t`; the two differ at a step. */
function sides(line: readonly SeriesPoint[], t: number): [number, number] {
  const at = line.filter((point) => point.t === t);
  if (at.length > 0) return [at[0].value, at[at.length - 1].value];
  const next = line.findIndex((point) => point.t > t);
  if (next <= 0) throw new Error(`the line does not cover ${t}`);
  const a = line[next - 1];
  const b = line[next];
  const value = a.value + ((b.value - a.value) * (t - a.t)) / (b.t - a.t);
  return [value, value];
}

/** Largest difference between two lines, read at every instant `full` has a point. */
function largestGap(full: readonly SeriesPoint[], sparse: readonly SeriesPoint[]): number {
  let gap = 0;
  [...new Set(full.map((point) => point.t))].forEach((t) => {
    const [before, after] = sides(full, t);
    const [sparseBefore, sparseAfter] = sides(sparse, t);
    gap = Math.max(gap, Math.abs(before - sparseBefore), Math.abs(after - sparseAfter));
  });
  return gap;
}

/** Soonest-reset-first drain with nothing kept between steps: sort, sum and record everything. */
function referenceDrain(input: readonly SimAccount[], options: Required<DrainOptions>) {
  const { start, end, ratePerHour, sustainedRatePerHour, stepMs } = options;
  const accounts = input.map((a) => ({ ...a, short: a.shortWindow && { ...a.shortWindow } }));
  const points: SeriesPoint[] = [];
  const lines = new Map<string, SeriesPoint[]>(accounts.map((a) => [a.authIndex, []]));
  const resets: { t: number; amount: number; value: number }[] = [];
  const total = () => accounts.reduce((sum, a) => sum + a.remaining * a.share, 0);
  const record = (t: number) => {
    points.push({ t, value: total() });
    accounts.forEach((a) => lines.get(a.authIndex)!.push({ t, value: a.remaining * a.share }));
  };
  let emptyAt: number | null = total() <= EPS ? start : null;
  record(start);
  for (let t = start; t < end;) {
    const instants = accounts.flatMap((a) => [a.nextReset, a.short?.nextReset]);
    const next = Math.min(
      t + stepMs,
      end,
      ...instants.filter((at): at is number => at != null && at > t)
    );
    const decay = (at: number) => Math.exp(-(at - start) / (24 * H));
    const hours = (next - t) / H;
    const rate =
      sustainedRatePerHour +
      (ratePerHour - sustainedRatePerHour) * (24 / hours) * (decay(t) - decay(next));
    const before = total();
    let demand = rate * hours;
    [...accounts]
      .sort(
        (a, b) =>
          (a.nextReset ?? Infinity) - (b.nextReset ?? Infinity) ||
          (a.authIndex < b.authIndex ? -1 : 1)
      )
      .forEach((a) => {
        const limit = a.short ? a.short.remaining * a.short.ratio * a.share : Infinity;
        const take = Math.min(a.remaining * a.share, limit, demand);
        if (demand <= EPS || take <= EPS) return;
        demand -= take;
        a.remaining -= take / a.share;
        if (a.remaining <= EPS) a.remaining = 0;
        if (a.short) a.short.remaining -= take / a.share / a.short.ratio;
      });
    if (emptyAt === null && before > EPS && total() <= EPS) {
      emptyAt = t + (before / rate) * H;
      if (emptyAt < next) points.push({ t: emptyAt, value: 0 });
    }
    t = next;
    record(t);
    let amount = 0;
    accounts.forEach((a) => {
      if (a.short && a.short.nextReset <= t) {
        a.short.remaining = 100;
        a.short.nextReset = nextResetAfter(a.short.nextReset, a.short.periodMs / H, t)!;
      }
      if (a.nextReset === null || a.nextReset > t) return;
      amount += (100 - a.remaining) * a.share;
      a.remaining = 100;
      a.nextReset = a.periodMs && nextResetAfter(a.nextReset, a.periodMs / H, t);
    });
    if (amount <= EPS) continue;
    record(t);
    const last = resets[resets.length - 1];
    if (last && t - last.t <= M) Object.assign(last, { amount: last.amount + amount });
    else resets.push({ t, amount, value: 0 });
    resets[resets.length - 1].value = total();
  }
  return { points, lines, resets, emptyAt };
}

/** Mixed pool: every plan size, empty and full accounts, no reset, monthly and shared resets. */
function randomPool(size: number, seed: number): SimAccount[] {
  const random = randomFrom(seed);
  return Array.from({ length: size }, (_, i) => {
    const period = [7 * D, 7 * D, 30 * D, 5 * H, null][Math.floor(random() * 5)];
    const reset = i % 6 === 5 ? NOW + 30 * H : NOW + Math.ceil(random() * (period ?? 9 * D));
    return {
      authIndex: `a${String((i * 11) % size).padStart(4, '0')}`,
      label: `account ${i}`,
      share: [1, 0.2, 0.05][Math.floor(random() * 3)],
      remaining: [0, 100, random() * 100, random() * 100][Math.floor(random() * 4)],
      nextReset: i % 9 === 8 ? null : reset,
      periodMs: period,
      ...(period === 7 * D && random() < 0.7
        ? {
            shortWindow: {
              ratio: 0.05 + random() * 0.3,
              remaining: random() * 100,
              nextReset: NOW + Math.ceil(random() * 5 * H),
              periodMs: 5 * H,
            },
          }
        : {}),
    };
  });
}

describe('drain projection against the plain reference', () => {
  const cases = [1, 2, 7, 30].flatMap((size) =>
    [0, 0.3, 4].flatMap((load) => [1, 2, 3].map((seed) => ({ size, load, seed })))
  );
  test.each(cases)('$size accounts, load $load, seed $seed', ({ size, load, seed }) => {
    const pool = randomPool(size, seed * 1000 + size);
    const options = {
      start: NOW,
      end: NOW + 9 * D,
      ratePerHour: load * size,
      sustainedRatePerHour: (load * size) / 2,
      stepMs: 15 * M,
    };
    const expected = referenceDrain(pool, options);
    const actual = simulateDrain(pool, options);

    expect(actual.points.map((point) => point.t)).toEqual(expected.points.map((point) => point.t));
    expected.points.forEach(({ value }, i) => expect(actual.points[i].value).toBeCloseTo(value, 6));
    expect(actual.resets.map((reset) => reset.t)).toEqual(expected.resets.map((reset) => reset.t));
    expected.resets.forEach(({ amount, value }, i) => {
      expect(actual.resets[i].amount).toBeCloseTo(amount, 6);
      expect(actual.resets[i].value).toBeCloseTo(value, 6);
    });
    if (expected.emptyAt === null) expect(actual.poolEmptyAt).toBeNull();
    else expect(Math.abs(actual.poolEmptyAt! - expected.emptyAt)).toBeLessThan(1);
    expect(actual.accountPoints.size).toBe(size);
    expected.lines.forEach((line, authIndex) => {
      expect(largestGap(line, actual.accountPoints.get(authIndex)!)).toBeLessThan(1e-5);
    });
  });

  test('a pool ten times the size stores about ten times the points, not a hundred', () => {
    const stored = (size: number) => {
      const { accountPoints } = simulateDrain(randomPool(size, 5), {
        start: NOW,
        end: NOW + 9 * D,
        ratePerHour: 0.3 * size,
      });
      return [...accountPoints.values()].reduce((sum, line) => sum + line.length, 0);
    };
    expect(stored(300) / stored(30)).toBeLessThan(20);
  });
});

/** Recorded pool of one provider: weekly and 5-hour windows, one account paused, one used up. */
function recordedPool(provider: string, size: number): QuotaHistory {
  const samples = [];
  for (let t = NOW - 4 * D; t <= NOW; t += 30 * M) {
    for (let i = 0; i < size; i += 1) {
      const window = (period: number, top: number) => {
        const elapsed = (t + i * 17 * H) % period;
        return {
          used_percent: i === 2 ? 100 : Math.min(100, Math.round((elapsed / period) * top)),
          resets_at: t - elapsed + period,
          period_hours: period / H,
        };
      };
      samples.push({
        t: t + i,
        auth_index: `a${i}`,
        windows: { five_hour: window(5 * H, 80), seven_day: window(7 * D, 90) },
      });
    }
  }
  return normalizeQuotaHistory({
    enabled: true,
    interval_seconds: 600,
    now: NOW,
    accounts: Array.from({ length: size }, (_, i) => ({
      auth_index: `a${i}`,
      provider,
      plan: i % 2 ? 'max_5x' : 'pro',
      disabled: i === 3,
    })),
    samples,
  });
}

function mistralPool(): QuotaHistory {
  const month = { resets_at: Date.UTC(2026, 11, 1), period_hours: 720 };
  return splitMistralBudgets(
    normalizeQuotaHistory({
      enabled: true,
      interval_seconds: 600,
      now: NOW,
      accounts: [{ auth_index: 'm', provider: 'mistral', label: 'team' }],
      samples: Array.from({ length: 97 }, (_, i) => ({
        t: NOW - (96 - i) * 30 * M,
        auth_index: 'm',
        windows: {
          vibe_monthly: { used_percent: 20 + i / 2, budget: { amount: 150 }, ...month },
          api_monthly: { used_percent: 40 + i / 4, budget: { amount: 15 }, ...month },
        },
      })),
    })
  );
}

describe('"Show accounts" lines', () => {
  const options = (span: [number, number], more: Partial<PoolViewOptions>): PoolViewOptions => ({
    provider: 'codex',
    window: 'weekly',
    weights: { max_5x: 5, pro: 1 },
    now: NOW,
    spanStart: NOW + span[0] * D,
    spanEnd: NOW + span[1] * D,
    burnWindowHours: 3,
    futureUsage: 'same',
    ...more,
  });
  /** The pool line is the sum of its accounts' lines, on both sides of every step. */
  const expectAccountsAddUp = (view: PoolView) => {
    [...new Set(view.projected.map((point) => point.t))].forEach((t) => {
      // The kink where a pool runs dry lies between two steps; accounts have no point there.
      if (t === view.poolEmptyAt) return;
      const parts = view.accounts.map((account) => sides(account.projected, t));
      const [before, after] = sides(view.projected, t);
      expect(parts.reduce((sum, part) => sum + part[0], 0)).toBeCloseTo(before, 5);
      expect(parts.reduce((sum, part) => sum + part[1], 0)).toBeCloseTo(after, 5);
    });
  };

  const pools: [string, QuotaHistory, Partial<PoolViewOptions>, number][] = [
    ['Codex', recordedPool('codex', 8), {}, 7],
    [
      'Claude at double use',
      recordedPool('claude', 8),
      { provider: 'claude', futureUsage: 'double' },
      7,
    ],
    ['Codex with no use', recordedPool('codex', 5), { futureUsage: 'none' }, 4],
    ["Mistral's two budgets", mistralPool(), { provider: 'mistral', window: 'monthly' }, 2],
  ];
  test.each(pools)('%s', (_name, history, more, drawn) => {
    const view = buildPoolView(history, options([-3.5, 10.5], more));
    expect(view.accounts).toHaveLength(drawn);
    expect(view.projected.length).toBeGreaterThan(100);
    expectAccountsAddUp(view);

    // Recorded: every grid reading lies on the line, though flat stretches keep only their ends.
    const from = Math.max(NOW - 3.5 * D, Math.min(...view.tracks.map(({ points }) => points[0].t)));
    const grid = sampleGrid(from, NOW, 600_000);
    expect(view.recorded.map((point) => point.t)).toEqual(grid);
    view.tracks.forEach((track, i) => {
      const full = grid.map((t) => ({ t, value: remainingAt(track, t) * track.share }));
      expect(largestGap(full, view.accounts[i].recorded)).toBe(0);
    });
  });

  test('a span that starts or ends between two bends shows the same part of each line', () => {
    const history = recordedPool('codex', 8);
    const whole = buildPoolView(history, options([-3.5, 10.5], {}));
    const part = buildPoolView(history, options([1.234, 6.789], {}));
    part.accounts.forEach(({ projected }, i) => {
      expect(projected[0].t).toBe(part.projected[0].t);
      expect(projected[projected.length - 1].t).toBe(part.projected[part.projected.length - 1].t);
      projected.forEach(({ t }) => {
        const [before, after] = sides(whole.accounts[i].projected, t);
        const [partBefore, partAfter] = sides(projected, t);
        expect(partBefore).toBeCloseTo(before, 6);
        expect(partAfter).toBeCloseTo(after, 6);
      });
    });
  });
});

test('reused date formatters print what the browser prints for one date', () => {
  for (const locale of ['en', 'de', 'ja']) {
    for (const t of [NOW, Date.UTC(2026, 0, 1), Date.UTC(2026, 6, 31, 23, 59)]) {
      const date = new Date(t);
      const weekday = date.toLocaleDateString(locale, { weekday: 'short' });
      const time = date.toLocaleTimeString(locale, { hour: 'numeric', minute: '2-digit' });
      const day = { month: 'short', day: 'numeric' } as const;
      expect(formatWeekdayTime(t, locale)).toBe(`${weekday} ${time}`);
      expect(formatDayTick(t, locale)).toBe(`${weekday} ${date.getDate()}`);
      expect(formatMonthDay(t, locale)).toBe(date.toLocaleDateString(locale, day));
      expect(formatResetInstant(t, t - 7 * D, locale)).toBe(
        date.toLocaleString(locale, { ...day, hour: 'numeric', minute: '2-digit' })
      );
    }
  }
});
