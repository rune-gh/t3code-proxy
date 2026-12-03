import { describe, expect, test } from 'bun:test';
import { readWindow } from '@/features/quota/accountRows';
import type { QuotaHistorySample } from '@/services/api';

const H = 3_600_000;
const NOW = Date.UTC(2026, 11, 2, 12);
const sample = (t: number, windows: Record<string, number>): QuotaHistorySample => ({
  t,
  authIndex: 'a',
  error: '',
  windows: Object.fromEntries(
    Object.entries(windows).map(([key, used]) => [
      key,
      { usedPercent: used, resetsAt: NOW + 48 * H, periodHours: 168 },
    ])
  ),
});

describe('readWindow', () => {
  test('a window the account stopped listing has no reading', () => {
    const samples = [sample(NOW - 20 * H, { gone: 0, kept: 10 }), sample(NOW - H, { kept: 20 })];
    expect(readWindow(samples, 'gone', NOW)).toBeNull();
    expect(readWindow(samples, 'kept', NOW)?.remaining).toBe(80);
  });

  test('a window missing from only the latest few readings keeps its reading', () => {
    const samples = [sample(NOW - 3 * H, { flaky: 40 }), sample(NOW - H, {})];
    expect(readWindow(samples, 'flaky', NOW)?.remaining).toBe(60);
  });
});
