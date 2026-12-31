/**
 * The pool model leaves out the points inside a flat stretch of an account's
 * line. Everything else must stay exactly as when it stored every account at
 * every step, to the last digit.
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
import { simulateDrain as drainEveryStep } from './fixtures/drainEveryStep';
import {
  buildPoolView,
  DAY_MS as D,
  HOUR_MS as H,
  MINUTE_MS as M,
  remainingAt,
  sampleGrid,
  simulateDrain,
  type PoolView,
  type PoolViewOptions,
  type SeriesPoint,
  type SimAccount,
} from '../src/features/quota/poolModel';

const NOW = Date.UTC(2026, 10, 14, 12, 7);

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

/** `line` must be `full` without points that lie inside, or repeat an end of, a flat stretch. */
function expectSameLine(line: readonly SeriesPoint[], full: readonly SeriesPoint[]) {
  let next = 0;
  full.forEach((point) => {
    if (line[next]?.t === point.t && line[next].value === point.value) {
      next += 1;
      return;
    }
    const before = line[next - 1];
    if (before?.t === point.t && before.value === point.value) return;
    expect([before?.value, line[next]?.value]).toEqual([point.value, point.value]);
    expect(line[next].t).toBeGreaterThan(point.t);
  });
  expect(next).toBe(line.length);
}

describe('drain projection against the version that stores every step', () => {
  const cases = [1, 2, 7, 30].flatMap((size) =>
    [0, 0.3, 4].flatMap((load) => [1, 2, 3].map((seed) => ({ size, load, seed })))
  );
  test.each(cases)('$size accounts, load $load, seed $seed: exactly equal', (testCase) => {
    const { size, load, seed } = testCase;
    const pool = randomPool(size, seed * 1000 + size);
    const options = {
      start: NOW,
      end: NOW + 9 * D,
      ratePerHour: load * size,
      sustainedRatePerHour: (load * size) / 2,
    };
    const expected = drainEveryStep(pool, options);
    const actual = simulateDrain(pool, options);
    expect(actual.points).toEqual(expected.points);
    expect(actual.ratePoints).toEqual(expected.ratePoints);
    expect(actual.resets).toEqual(expected.resets);
    expect(actual.poolEmptyAt).toBe(expected.poolEmptyAt);
    expect(actual.firstEmpty).toEqual(expected.firstEmpty);
    expect([...actual.accountPoints.keys()]).toEqual([...expected.accountPoints.keys()]);
    expected.accountPoints.forEach((full, authIndex) => {
      expectSameLine(actual.accountPoints.get(authIndex)!, full);
    });

    const [accountsFrom, accountsTo] = [NOW + 1.234 * D, NOW + 6.789 * D];
    const part = simulateDrain(pool, { ...options, accountsFrom, accountsTo });
    expect(part.points).toEqual(expected.points);
    expected.accountPoints.forEach((full, authIndex) => {
      const shown = full.filter(({ t }) => t >= accountsFrom && t <= accountsTo);
      expectSameLine(part.accountPoints.get(authIndex)!, shown);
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
      expectSameLine(view.accounts[i].recorded, full);
    });
  });
});

test('an impossible date still prints as one instead of failing the page', () => {
  expect(formatMonthDay(Number.NaN, 'en')).toBe(new Date(Number.NaN).toLocaleDateString('en'));
  expect(formatMonthDay(1e18, 'en')).toBe('Invalid Date');
});

test('reused date formatters print what the browser prints, whatever the time zone becomes', () => {
  // Bun tests default to UTC, but deleting TZ switches back to the host time zone.
  const zone = process.env.TZ ?? Intl.DateTimeFormat().resolvedOptions().timeZone;
  try {
    // Lima shares New York's winter offset only; Lord Howe moves its clocks by half an hour.
    for (const next of ['America/New_York', 'America/Lima', 'Australia/Lord_Howe', 'Asia/Seoul']) {
      process.env.TZ = next;
      for (const locale of ['en', 'de', 'ja']) {
        for (let t = Date.UTC(2026, 0, 1); t < Date.UTC(2027, 0, 1); t += 97 * H + 7 * M) {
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
    }
  } finally {
    process.env.TZ = zone;
  }
});
