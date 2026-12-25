/**
 * Mistral gives one customer two separate monthly limits, API usage and Vibe
 * Code, and the hub records both on one account. The panel reads each limit
 * as an account of its own, so it gets a row, a share of the pool and a reset
 * like any other account. A limit's weight is the money it allows, so $15
 * beside $150 counts as 10% beside 100%.
 */

import type {
  QuotaHistory,
  QuotaHistoryAccount,
  QuotaHistorySample,
  QuotaHistoryWindow,
} from '@/services/api/quotaHistory';

export const MISTRAL_MONTHLY = 'monthly';
/** Vibe Code first: it is the larger limit. */
export const MISTRAL_BUDGET_KEYS = ['vibe_monthly', 'api_monthly'] as const;

/** Row ID of one limit of an account. */
export const budgetAccountId = (authIndex: string, budgetKey: string): string =>
  `${authIndex}:${budgetKey}`;

/** How many logins a list of accounts stands for; one login's limits count once. */
export const countLogins = (
  accounts: readonly Pick<QuotaHistoryAccount, 'authIndex' | 'budgetOf'>[]
): number => new Set(accounts.map((account) => account.budgetOf ?? account.authIndex)).size;

/** Money per limit when every limit states it in one currency, else null. */
function comparableAmounts(latest: readonly QuotaHistoryWindow[]): number[] | null {
  const amounts = latest.flatMap(({ budget }) => (budget ? [budget.amount] : []));
  const currencies = new Set(latest.map(({ budget }) => budget?.currency));
  return amounts.length === latest.length && currencies.size === 1 ? amounts : null;
}

/** The history with each Mistral account's monthly limits as separate accounts. */
export function splitMistralBudgets(history: QuotaHistory): QuotaHistory {
  // Newest reading of each limit, per account. Samples arrive oldest first.
  const latest = new Map<string, Map<string, QuotaHistoryWindow>>(
    history.accounts
      .filter((account) => account.provider === 'mistral')
      .map((account) => [account.authIndex, new Map()])
  );
  if (latest.size === 0) return history;
  history.samples.forEach((sample) => {
    MISTRAL_BUDGET_KEYS.forEach((key) => {
      const window = sample.windows[key];
      if (window) latest.get(sample.authIndex)?.set(key, window);
    });
  });

  const keysOf = (authIndex: string) =>
    MISTRAL_BUDGET_KEYS.filter((key) => latest.get(authIndex)?.has(key));

  // One scale for the whole pool, so limits of two customers compare too.
  const amounts = comparableAmounts(
    [...latest.values()].flatMap((windows) => [...windows.values()])
  );
  const smallest = amounts?.length ? Math.min(...amounts) : null;

  const accounts = history.accounts.flatMap((account): QuotaHistoryAccount[] => {
    const keys = keysOf(account.authIndex);
    if (keys.length === 0) return [account];
    return keys.map((key) => {
      const window = latest.get(account.authIndex)!.get(key)!;
      const name = window.label ?? key;
      return {
        ...account,
        authIndex: budgetAccountId(account.authIndex, key),
        budgetOf: account.authIndex,
        label: latest.size > 1 && account.label ? `${account.label} · ${name}` : name,
        weight: smallest && window.budget ? window.budget.amount / smallest : 1,
      };
    });
  });

  const samples = history.samples.flatMap((sample): QuotaHistorySample[] => {
    const keys = keysOf(sample.authIndex);
    if (keys.length === 0) return [sample];
    return keys.map((key) => {
      const window = sample.windows[key];
      const windows: QuotaHistorySample['windows'] = {};
      if (window) {
        windows[MISTRAL_MONTHLY] = { ...window };
        // The row carries the limit's name; its window is simply the month.
        delete windows[MISTRAL_MONTHLY].label;
      }
      return { ...sample, authIndex: budgetAccountId(sample.authIndex, key), windows };
    });
  });
  return { ...history, accounts, samples };
}
