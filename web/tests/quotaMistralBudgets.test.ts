/** Mistral's API and Vibe Code limits each read as an account of their own. */

import { describe, expect, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import '../src/i18n/index';
import { normalizeQuotaHistory } from '../src/services/api/quotaHistory';
import { buildPoolAccountRows } from '../src/features/quota/accountRows';
import { PoolAccountsTable } from '../src/features/quota/components/PoolAccountsTable';
import { buildPoolView, HOUR_MS, poolChartWindows } from '../src/features/quota/poolModel';
import { buildResetLanes } from '../src/features/quota/resetCalendarModel';
import { countLogins, splitMistralBudgets } from '../src/utils/quota/mistralBudgets';

const NOW = Date.UTC(2026, 11, 25, 17);
const RESET = Date.UTC(2027, 0, 1);

type Budget = { used: number; amount?: number; currency?: string };
const windowOf = (label: string, { used, amount, currency = 'USD' }: Budget) => ({
  used_percent: used,
  resets_at: RESET,
  period_hours: 744,
  label,
  ...(amount ? { budget: amount, currency } : {}),
});
const API = { used: 100, amount: 15 };
const VIBE = { used: 20, amount: 150 };

type SampleInput = { t: number; api?: Budget; vibe?: Budget; auth?: string; error?: string };
const historyOf = (samples: SampleInput[], provider = 'mistral', logins = ['m']) =>
  splitMistralBudgets(
    normalizeQuotaHistory({
      enabled: true,
      now: NOW,
      accounts: logins.map((auth_index) => ({
        auth_index,
        provider,
        label: `key ${auth_index}`,
        plan: 'EDU',
        weight: 1,
      })),
      samples: samples.map(({ t, api, vibe, auth = 'm', error = '' }) => ({
        t,
        auth_index: auth,
        windows: {
          ...(api ? { api_monthly: windowOf('API usage', api) } : {}),
          ...(vibe ? { vibe_monthly: windowOf('Vibe Code', vibe) } : {}),
        },
        error,
      })),
    })
  );

const rowsAt = (history: ReturnType<typeof historyOf>, now = NOW) =>
  buildPoolAccountRows(
    history,
    'mistral',
    history.accounts.map(({ authIndex, label, plan, disabled }) => ({
      authIndex,
      label,
      plan,
      disabled,
    })),
    now,
    // A plan weight must not flatten the two limits: they share the plan.
    { windowKeys: ['monthly'], primary: 'monthly', weights: { edu: 3 } }
  );
const rowOf = (history: ReturnType<typeof historyOf>, label: string, now = NOW) =>
  rowsAt(history, now).find((row) => row.label === label)!;

describe('separate Mistral limits', () => {
  const history = historyOf([{ t: NOW, api: API, vibe: VIBE }]);

  test('one account per limit, both on the monthly window, still one login', () => {
    expect(history.accounts.map((a) => [a.authIndex, a.label, a.budgetOf])).toEqual([
      ['m:vibe_monthly', 'Vibe Code', 'm'],
      ['m:api_monthly', 'API usage', 'm'],
    ]);
    expect(poolChartWindows('mistral', history)).toEqual(['monthly']);
    expect(countLogins(history.accounts)).toBe(1);
  });

  test('each limit has its own reading and is exhausted alone', () => {
    const api = rowOf(history, 'API usage');
    const vibe = rowOf(history, 'Vibe Code');
    expect([api.weekly?.remaining, api.exhausted]).toEqual([0, true]);
    expect([vibe.weekly?.remaining, vibe.exhausted]).toEqual([80, false]);
    expect(vibe.weekly?.resetsAt).toBe(RESET);
    expect(rowOf(history, 'API usage', RESET + HOUR_MS).weekly?.remaining).toBe(100);
  });

  test('the pool counts each limit by its money', () => {
    const view = buildPoolView(history, {
      provider: 'mistral',
      window: 'monthly',
      weights: { edu: 3 },
      now: NOW,
      spanStart: NOW - 24 * HOUR_MS,
      spanEnd: NOW + 240 * HOUR_MS,
      burnWindowHours: 6,
      futureUsage: 'same',
    });
    // $150 is 100%, $15 is 10%: 80% of the first and none of the second are left.
    expect(view.max).toBeCloseTo(110, 6);
    expect(view.current).toBeCloseTo(80, 6);
  });

  test('the table lists both limits with their capacity, and no money', () => {
    const markup = renderToStaticMarkup(
      createElement(PoolAccountsTable, {
        provider: 'mistral',
        providerLabel: 'Mistral',
        rows: rowsAt(history),
        windowColumns: [{ key: 'monthly', label: 'Monthly' }],
        resetColumns: [{ key: 'monthly', label: 'Monthly' }],
        now: NOW,
        locale: 'en',
        renderDetail: () => null,
      })
    );
    for (const text of ['API usage', 'Vibe Code', '80%', '10%', 'Exhausted']) {
      expect(markup).toContain(text);
    }
    expect(markup).not.toContain('spent');
  });

  test('the reset calendar names each lane by its limit and keeps the money', () => {
    expect(
      buildResetLanes(history, { now: NOW }).map((lane) => [lane.accountLabel, lane.budget?.amount])
    ).toEqual([
      ['Vibe Code', 150],
      ['API usage', 15],
    ]);
  });

  test('a reading that misses one limit keeps its last value; a failed one marks both', () => {
    const gap = historyOf([
      { t: NOW - 2 * HOUR_MS, api: API, vibe: VIBE },
      { t: NOW - HOUR_MS, vibe: { ...VIBE, used: 30 } },
      { t: NOW, error: 'timeout' },
    ]);
    expect(rowOf(gap, 'API usage').weekly?.remaining).toBe(0);
    expect(rowOf(gap, 'Vibe Code').weekly?.remaining).toBe(70);
    expect(rowsAt(gap).map((row) => row.error)).toEqual(['timeout', 'timeout']);
  });

  test('limits whose money cannot be compared weigh the same', () => {
    const weights = (api: Budget) =>
      historyOf([{ t: NOW, api, vibe: VIBE }]).accounts.map((account) => account.weight);
    expect(weights({ used: 5 })).toEqual([1, 1]);
    expect(weights({ ...API, currency: 'EUR' })).toEqual([1, 1]);
  });

  test('two customers get named limits on one scale', () => {
    const two = historyOf(
      [
        { t: NOW, api: API, vibe: VIBE },
        { t: NOW, auth: 'n', vibe: { used: 0, amount: 30 } },
      ],
      'mistral',
      ['m', 'n']
    );
    expect(two.accounts.map((a) => [a.label, a.weight])).toEqual([
      ['key m · Vibe Code', 10],
      ['key m · API usage', 1],
      ['key n · Vibe Code', 2],
    ]);
    expect(countLogins(two.accounts)).toBe(2);
  });

  test('an unread account and other providers are left alone', () => {
    expect(historyOf([{ t: NOW, error: 'timeout' }]).accounts.map((a) => a.authIndex)).toEqual([
      'm',
    ]);
    const other = historyOf([{ t: NOW, api: API, vibe: VIBE }], 'qoder');
    expect(Object.keys(other.samples[0].windows)).toEqual(['api_monthly', 'vibe_monthly']);
  });
});
