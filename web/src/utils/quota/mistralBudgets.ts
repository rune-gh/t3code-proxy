/**
 * Mistral bills one customer against two monthly budgets, API usage and Vibe
 * Code, and one key can draw on both. The hub records them separately; the
 * panel reads them as one `monthly` window: the money left in both budgets
 * over the money both allow. The budgets stay on the window as `parts`, for
 * the account details.
 */

import type {
  QuotaHistory,
  QuotaHistoryWindow,
  QuotaHistoryWindowPart,
} from '@/services/api/quotaHistory';
import { HOUR_MS } from '@/utils/time/durations';

export const MISTRAL_MONTHLY = 'monthly';
const BUDGET_KEYS = ['api_monthly', 'vibe_monthly'] as const;

/** A reading that lists one budget only is skipped this long after one that listed both. */
const PARTIAL_GRACE_MS = 6 * HOUR_MS;

/** One window for both budgets; null unless both state money in the same currency. */
function combine(windows: Record<string, QuotaHistoryWindow>): QuotaHistoryWindow | null {
  const parts: QuotaHistoryWindowPart[] = [];
  for (const key of BUDGET_KEYS) {
    const window = windows[key];
    if (window?.usedPercent == null || !window.budget) return null;
    parts.push({
      key,
      label: window.label ?? key,
      // Overspending one budget takes nothing out of the other.
      usedPercent: Math.min(100, Math.max(0, window.usedPercent)),
      budget: window.budget,
    });
  }
  const [api, vibe] = BUDGET_KEYS.map((key) => windows[key]);
  if (parts[0].budget.currency !== parts[1].budget.currency) return null;
  // Both budgets renew with the calendar month; apart, neither refill is the pool's.
  if (api.resetsAt !== vibe.resetsAt) return null;
  const total = parts.reduce((sum, part) => sum + part.budget.amount, 0);
  const spent = parts.reduce((sum, part) => sum + part.budget.amount * part.usedPercent, 0);
  return {
    usedPercent: spent / total,
    resetsAt: api.resetsAt,
    periodHours: api.periodHours ?? vibe.periodHours,
    parts,
  };
}

/** The history with each Mistral account's two budgets as one `monthly` window. */
export function combineMistralBudgets(history: QuotaHistory): QuotaHistory {
  const mistral = new Set(
    history.accounts
      .filter((account) => account.provider === 'mistral')
      .map((account) => account.authIndex)
  );
  if (mistral.size === 0) return history;
  const combinedAt = new Map<string, number>();
  // Samples arrive oldest first.
  const samples = history.samples.map((sample) => {
    if (!mistral.has(sample.authIndex)) return sample;
    const { api_monthly: api, vibe_monthly: vibe, ...rest } = sample.windows;
    if (!api && !vibe) return sample;
    const monthly = combine(sample.windows);
    if (monthly) {
      combinedAt.set(sample.authIndex, sample.t);
      return { ...sample, windows: { ...rest, [MISTRAL_MONTHLY]: monthly } };
    }
    // One budget missing from a reading says nothing about the total.
    const last = combinedAt.get(sample.authIndex);
    return last !== undefined && sample.t - last <= PARTIAL_GRACE_MS
      ? { ...sample, windows: rest }
      : sample;
  });
  return { ...history, samples };
}
