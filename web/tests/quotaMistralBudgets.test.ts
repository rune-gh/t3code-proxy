/** Mistral's API and Vibe Code budgets read as one monthly percentage. */

import { describe, expect, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import '../src/i18n/index';
import { normalizeQuotaHistory } from '../src/services/api/quotaHistory';
import { buildPoolAccountRows } from '../src/features/quota/accountRows';
import { PoolAccountsTable } from '../src/features/quota/components/PoolAccountsTable';
import { buildPoolView, HOUR_MS, poolChartWindows } from '../src/features/quota/poolModel';
import { combineMistralBudgets } from '../src/utils/quota/mistralBudgets';

const NOW = Date.UTC(2026, 11, 25, 17);
const RESET = Date.UTC(2027, 0, 1);

type Budget = { used: number; amount?: number; currency?: string; resetsAt?: number };
const windowOf = (label: string, { used, amount, currency = 'USD', resetsAt = RESET }: Budget) => ({
  used_percent: used,
  resets_at: resetsAt,
  period_hours: 744,
  label,
  ...(amount ? { budget: amount, currency } : {}),
});
const API = { used: 100, amount: 15 };
const VIBE = { used: 20, amount: 150 };

const historyOf = (samples: { t: number; api?: Budget; vibe?: Budget }[], provider = 'mistral') =>
  combineMistralBudgets(
    normalizeQuotaHistory({
      enabled: true,
      now: NOW,
      accounts: [{ auth_index: 'm', provider, label: 'Mistral EDU', plan: 'EDU' }],
      samples: samples.map(({ t, api, vibe }) => ({
        t,
        auth_index: 'm',
        windows: {
          ...(api ? { api_monthly: windowOf('API usage', api) } : {}),
          ...(vibe ? { vibe_monthly: windowOf('Vibe Code', vibe) } : {}),
        },
        error: '',
      })),
    })
  );

const rowsAt = (history: ReturnType<typeof historyOf>, now: number) =>
  buildPoolAccountRows(
    history,
    'mistral',
    [{ authIndex: 'm', label: 'Mistral EDU', plan: 'EDU', disabled: false }],
    now,
    { windowKeys: ['monthly'], primary: 'monthly' }
  );

describe('combined Mistral budgets', () => {
  const history = historyOf([{ t: NOW, api: API, vibe: VIBE }]);

  test('money left over money allowed, not an average of the two percentages', () => {
    const windows = history.samples[0].windows;
    expect(Object.keys(windows)).toEqual(['monthly']);
    // $15 + $30 spent of $165.
    expect(windows.monthly.usedPercent).toBeCloseTo((100 * 45) / 165, 6);
    expect(windows.monthly.resetsAt).toBe(RESET);
  });

  test('one chart line, and the pool is not empty while one budget has money', () => {
    expect(poolChartWindows('mistral', history)).toEqual(['monthly']);
    const view = buildPoolView(history, {
      provider: 'mistral',
      window: 'monthly',
      now: NOW,
      spanStart: NOW - 24 * HOUR_MS,
      spanEnd: NOW + 240 * HOUR_MS,
      burnWindowHours: 6,
      futureUsage: 'same',
    });
    expect(Math.round(view.current)).toBe(73);
    expect(view.poolEmptyAt).toBeNull();
    expect(view.nextReset?.at).toBe(RESET);
  });

  test('the account shows one percentage, no money, and is not exhausted', () => {
    const rows = rowsAt(history, NOW);
    expect(rows[0].exhausted).toBe(false);
    const markup = renderToStaticMarkup(
      createElement(PoolAccountsTable, {
        provider: 'mistral',
        providerLabel: 'Mistral',
        rows,
        windowColumns: [{ key: 'monthly', label: 'Monthly' }],
        now: NOW,
        locale: 'en',
        renderDetail: () => null,
      })
    );
    expect(markup).toContain('73%');
    expect(markup).not.toContain('spent');
    expect(markup).not.toContain('Exhausted');
  });

  test('both budgets empty is exhausted', () => {
    const empty = historyOf([{ t: NOW, api: API, vibe: { ...VIBE, used: 100 } }]);
    expect(rowsAt(empty, NOW)[0].exhausted).toBe(true);
  });

  test('the account details keep each budget, refilled once the reset passes', () => {
    const parts = rowsAt(history, NOW)[0].windows.monthly?.parts;
    expect(parts?.map((part) => [part.label, Math.round(part.remaining)])).toEqual([
      ['API usage', 0],
      ['Vibe Code', 80],
    ]);
    const after = rowsAt(history, RESET + HOUR_MS)[0].windows.monthly;
    expect(after?.remaining).toBe(100);
    expect(after?.parts?.map((part) => part.remaining)).toEqual([100, 100]);
  });

  test('overspending one budget takes nothing out of the other', () => {
    const over = historyOf([{ t: NOW, api: { ...API, used: 130 }, vibe: { ...VIBE, used: 0 } }]);
    expect(over.samples[0].windows.monthly.usedPercent).toBeCloseTo((100 * 15) / 165, 6);
  });

  test('a reading that misses one budget does not move the line', () => {
    const gap = historyOf([
      { t: NOW - HOUR_MS, api: API, vibe: VIBE },
      { t: NOW, vibe: VIBE },
    ]);
    expect(gap.samples[1].windows).toEqual({});
    expect(Math.round(rowsAt(gap, NOW)[0].windows.monthly!.remaining)).toBe(73);
  });

  test('budgets that cannot be added up stay separate', () => {
    const keys = (api: Budget | undefined, vibe: Budget) =>
      Object.keys(historyOf([{ t: NOW, api, vibe }]).samples[0].windows);
    const both = ['api_monthly', 'vibe_monthly'];
    expect(keys({ used: 5 }, VIBE)).toEqual(both);
    expect(keys({ ...API, currency: 'EUR' }, VIBE)).toEqual(both);
    expect(keys({ ...API, resetsAt: RESET - HOUR_MS }, VIBE)).toEqual(both);
    expect(keys(undefined, VIBE)).toEqual(['vibe_monthly']);
  });

  test('other providers are left alone', () => {
    const other = historyOf([{ t: NOW, api: API, vibe: VIBE }], 'qoder');
    expect(Object.keys(other.samples[0].windows)).toEqual(['api_monthly', 'vibe_monthly']);
  });
});
