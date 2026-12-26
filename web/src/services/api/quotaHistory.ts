/**
 * Recorded quota history (t3code-proxy hub extension).
 *
 * Contract: `GET …/quota-history?since=<ms>&until=<ms>` and
 * `POST …/quota-history/refresh` under the v8 management prefix, through
 * `apiClient` (bearer auth, error normalization, connection events).
 */

import type { ApiError } from '@/types';
import { isRecord } from '@/utils/helpers';
import { splitMistralBudgets } from '@/utils/quota/mistralBudgets';
import { apiClient } from './client';

export interface QuotaHistoryWindow {
  usedPercent: number | null;
  /** Epoch ms of the next reset, when known. */
  resetsAt: number | null;
  periodHours: number | null;
  /** The provider's own name for this window, when the hub reports one. */
  label?: string;
  /**
   * Money the window allows, for API-key providers with a spending budget
   * (Mistral: `budget: 15`, `currency: "USD"`). Absent for subscription windows.
   */
  budget?: QuotaBudget;
}

export interface QuotaBudget {
  amount: number;
  /** ISO 4217 code, upper case; USD when the hub states an amount without one. */
  currency: string;
}

export interface QuotaHistorySample {
  t: number;
  authIndex: string;
  /** Keyed by backend window name: `five_hour`, `seven_day`, `seven_day_fable`, ... */
  windows: Record<string, QuotaHistoryWindow>;
  error: string;
}

export interface QuotaHistoryAccount {
  authIndex: string;
  provider: string;
  label: string;
  plan: string | null;
  disabled: boolean;
  renewalState?: string;
  /**
   * The account's effective plan weight as the hub routes with it (1 = one
   * base-plan account). Absent on hubs that predate server-side plan weights.
   */
  weight?: number | null;
  /** The hub's auth index, when this is one of several limits on that login (Mistral). */
  budgetOf?: string;
}

export interface QuotaHistory {
  enabled: boolean;
  intervalSeconds: number;
  now: number;
  accounts: QuotaHistoryAccount[];
  samples: QuotaHistorySample[];
}

const finiteNumber = (value: unknown): number | null => {
  if (typeof value === 'number') return Number.isFinite(value) ? value : null;
  if (typeof value === 'string' && value.trim() !== '') {
    const parsed = Number(value);
    return Number.isFinite(parsed) ? parsed : null;
  }
  return null;
};

/** Accepts epoch ms, epoch seconds, or an ISO string. */
const epochMs = (value: unknown): number | null => {
  const numeric = finiteNumber(value);
  if (numeric !== null) return numeric < 1e12 ? numeric * 1000 : numeric;
  if (typeof value === 'string') {
    const parsed = Date.parse(value);
    return Number.isFinite(parsed) ? parsed : null;
  }
  return null;
};

const text = (value: unknown): string =>
  typeof value === 'string' ? value : typeof value === 'number' ? String(value) : '';

/**
 * A window's budget, read defensively: the amount as `budget` (number, numeric
 * string, or `{ amount, currency }`), `budget_amount` or `budget_usd`; the
 * currency as `currency` or `budget_currency`. Non-positive amounts are dropped.
 */
const normalizeBudget = (value: Record<string, unknown>): QuotaBudget | null => {
  const nested = isRecord(value.budget) ? value.budget : null;
  const amount = finiteNumber(
    nested
      ? (nested.amount ?? nested.value)
      : (value.budget ??
          value.budget_amount ??
          value.budgetAmount ??
          value.budget_usd ??
          value.budgetUsd)
  );
  if (amount === null || !(amount > 0)) return null;
  const rawCurrency = text(
    nested?.currency ?? value.currency ?? value.budget_currency ?? value.budgetCurrency
  )
    .trim()
    .toUpperCase();
  return { amount, currency: /^[A-Z]{3}$/.test(rawCurrency) ? rawCurrency : 'USD' };
};

const normalizeWindow = (value: unknown): QuotaHistoryWindow | null => {
  if (!isRecord(value)) return null;
  const budget = normalizeBudget(value);
  return {
    usedPercent: finiteNumber(value.used_percent ?? value.usedPercent),
    resetsAt: epochMs(value.resets_at ?? value.resetsAt),
    periodHours: finiteNumber(value.period_hours ?? value.periodHours),
    ...(typeof value.label === 'string' && value.label.trim() ? { label: value.label.trim() } : {}),
    ...(budget ? { budget } : {}),
  };
};

export const normalizeQuotaHistory = (payload: unknown, receivedAt = Date.now()): QuotaHistory => {
  const root = isRecord(payload) ? payload : {};
  const accounts: QuotaHistoryAccount[] = (Array.isArray(root.accounts) ? root.accounts : [])
    .filter(isRecord)
    .map((account) => {
      const weight = finiteNumber(account.weight);
      return {
        authIndex: text(account.auth_index ?? account.authIndex),
        provider: text(account.provider).toLowerCase(),
        label: text(account.label),
        plan: text(account.plan) || null,
        disabled: account.disabled === true,
        ...(typeof account.renewal_state === 'string'
          ? { renewalState: account.renewal_state }
          : {}),
        weight: weight !== null && weight > 0 ? weight : null,
      };
    })
    .filter((account) => account.authIndex !== '');

  const samples: QuotaHistorySample[] = [];
  (Array.isArray(root.samples) ? root.samples : []).forEach((sample) => {
    if (!isRecord(sample)) return;
    const t = epochMs(sample.t);
    const authIndex = text(sample.auth_index ?? sample.authIndex);
    if (t === null || !authIndex) return;
    const windows: Record<string, QuotaHistoryWindow> = {};
    if (isRecord(sample.windows)) {
      Object.entries(sample.windows).forEach(([key, value]) => {
        const window = normalizeWindow(value);
        if (window) windows[key] = window;
      });
    }
    samples.push({ t, authIndex, windows, error: text(sample.error) });
  });
  samples.sort((a, b) => a.t - b.t);

  const interval = finiteNumber(root.interval_seconds ?? root.intervalSeconds);
  return {
    enabled: root.enabled === true,
    intervalSeconds: interval !== null && interval > 0 ? interval : 600,
    now: epochMs(root.now) ?? receivedAt,
    accounts,
    samples,
  };
};

const PATH = '/quota-history';

const isNotFound = (error: unknown): boolean =>
  (error as ApiError | undefined)?.status === 404 ||
  (error as ApiError | undefined)?.status === 405;

/** A disabled/absent history is represented as `enabled: false`, never thrown. */
export const EMPTY_QUOTA_HISTORY = (now = Date.now()): QuotaHistory => ({
  enabled: false,
  intervalSeconds: 600,
  now,
  accounts: [],
  samples: [],
});

const request = async (params: Record<string, number>): Promise<unknown> => {
  try {
    return await apiClient.get<unknown>(PATH, { params });
  } catch (error) {
    if (isNotFound(error)) return null;
    throw error;
  }
};

/** Same as `Digest` in internal/quotahistory: which samples these are, by time and account. */
const digestOf = (samples: readonly QuotaHistorySample[]): string => {
  let hash = 0x811c9dc5;
  samples.forEach(({ t, authIndex }) => {
    const line = `${t}${authIndex}\n`;
    for (let i = 0; i < line.length; i += 1) {
      hash = Math.imul(hash ^ line.charCodeAt(i), 0x01000193);
    }
  });
  return `${samples.length}:${hash >>> 0}`;
};

const sameJson = (a: unknown, b: unknown): boolean => JSON.stringify(a) === JSON.stringify(b);

/**
 * `held` brought up to `[since, until]` by reading only from its newest sample on. The hub sends a
 * digest of the whole range along; null when the result does not match it, whatever the reason.
 */
const extend = async (
  held: QuotaHistory,
  since: number,
  until: number
): Promise<QuotaHistory | null> => {
  const newest = held.samples[held.samples.length - 1]?.t;
  if (newest === undefined) return null;
  const from = Math.min(newest, until);
  const payload = await request({ since: from, until, window: since });
  const added = normalizeQuotaHistory(payload);
  const samples = [...held.samples.filter(({ t }) => t >= since && t < from), ...added.samples];
  const window = isRecord(payload) && isRecord(payload.window) ? payload.window : null;
  if (!window || digestOf(samples) !== `${window.samples}:${window.hash}`) return null;
  const { accounts, intervalSeconds } = added;
  const unchanged =
    samples.length === held.samples.length &&
    sameJson(held.samples.slice(-added.samples.length), added.samples) &&
    sameJson([held.accounts, held.intervalSeconds], [accounts, intervalSeconds]);
  return unchanged ? held : { ...added, samples };
};

/** Resolves `enabled: false` when the hub does not expose the endpoint (404). */
const readAll = async (since: number, until: number): Promise<QuotaHistory> => {
  const payload = await request({ since, until });
  return payload === null ? EMPTY_QUOTA_HISTORY() : normalizeQuotaHistory(payload);
};

export const quotaHistoryApi = {
  async get(since: number, until: number): Promise<QuotaHistory> {
    return splitMistralBudgets(await readAll(Math.floor(since), Math.ceil(until)));
  },

  /**
   * A `get` for a page that polls: after the first read it downloads only new samples. It
   * resolves to the same object while nothing changed, so React has nothing to render.
   */
  createReader(): (since: number, until: number) => Promise<QuotaHistory> {
    let held: QuotaHistory | null = null;
    let shown: QuotaHistory | null = null;
    return async (since, until) => {
      const range = [Math.floor(since), Math.ceil(until)] as const;
      const next = (held && (await extend(held, ...range))) || (await readAll(...range));
      if (next !== held || !shown) shown = splitMistralBudgets(next);
      held = next;
      return shown;
    };
  },

  /** Ask the hub to poll every credential now. Missing endpoint is not an error. */
  async refresh(): Promise<void> {
    try {
      await apiClient.post(`${PATH}/refresh`);
    } catch (error) {
      if (!isNotFound(error)) throw error;
    }
  },
};
