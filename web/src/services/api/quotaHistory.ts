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

/** What the hub says about extending this response later. */
interface HistoryDelta {
  /** Differs whenever samples read earlier may have changed. */
  revision: string;
  /** Oldest sample the hub still stores, null when it stores none. */
  oldest: number | null;
  /** The hub thins out a response with more samples than this for one account. */
  maxSamples: number;
}

interface HubHistory {
  /** As the hub records it, before Mistral's limits are split. */
  history: QuotaHistory;
  /** Null when this response cannot be extended: thinned out, switched off, or an older hub. */
  delta: HistoryDelta | null;
}

const normalizeDelta = (payload: unknown): HistoryDelta | null => {
  const delta = isRecord(payload) && isRecord(payload.delta) ? payload.delta : {};
  const revision = text(delta.revision);
  const maxSamples = finiteNumber(delta.max_samples);
  if (!revision || maxSamples === null) return null;
  return { revision, oldest: finiteNumber(delta.oldest), maxSamples };
};

const readHub = async (since: number, until: number): Promise<HubHistory> => {
  try {
    const payload = await apiClient.get<unknown>(PATH, { params: { since, until } });
    return { history: normalizeQuotaHistory(payload), delta: normalizeDelta(payload) };
  } catch (error) {
    if (isNotFound(error)) return { history: EMPTY_QUOTA_HISTORY(), delta: null };
    throw error;
  }
};

interface HeldHistory extends HubHistory {
  /** `history` as the panel shows it. */
  shown: QuotaHistory;
  since: number;
}

const sameJson = (a: unknown, b: unknown): boolean => JSON.stringify(a) === JSON.stringify(b);

const exceedsPerAccount = (samples: readonly QuotaHistorySample[], max: number): boolean => {
  const counts = new Map<string, number>();
  return samples.some(({ authIndex }) => {
    const count = (counts.get(authIndex) ?? 0) + 1;
    counts.set(authIndex, count);
    return count > max;
  });
};

const readAll = async (since: number, until: number): Promise<HeldHistory> => {
  const read = await readHub(since, until);
  return { ...read, shown: splitMistralBudgets(read.history), since };
};

/**
 * `held` brought up to `[since, until]` by reading only from its newest sample on, or null when
 * that could differ from reading the whole range. The hub stores samples in time order, one at a
 * time, and its revision changes when that does not hold, so no overlap is needed.
 */
const extend = async (
  held: HeldHistory,
  since: number,
  until: number
): Promise<HeldHistory | null> => {
  if (!held.delta || since < held.since) return null;
  const before = held.history.samples;
  const newest = before[before.length - 1]?.t ?? since;
  const from = Math.max(since, Math.min(newest, until));
  const { history: added, delta } = await readHub(from, until);
  if (delta?.revision !== held.delta.revision) return null;

  const start = Math.max(since, delta.oldest ?? Infinity);
  const kept = before.filter(({ t }) => t >= start && t < from);
  if (
    kept.length + added.samples.length === before.length &&
    sameJson(before.slice(kept.length), added.samples) &&
    sameJson(held.history.accounts, added.accounts) &&
    held.history.intervalSeconds === added.intervalSeconds
  ) {
    return { ...held, delta, since };
  }
  const history = { ...added, samples: [...kept, ...added.samples] };
  if (exceedsPerAccount(history.samples, delta.maxSamples)) return null;
  return { history, delta, shown: splitMistralBudgets(history), since };
};

export const quotaHistoryApi = {
  /** Resolves `enabled: false` when the hub does not expose the endpoint (404). */
  async get(since: number, until: number): Promise<QuotaHistory> {
    return (await readAll(Math.floor(since), Math.ceil(until))).shown;
  },

  /**
   * A `get` for a page that polls: after the first read it downloads only new samples. It
   * resolves to the same object while nothing changed, so React has nothing to render.
   */
  createReader(): (since: number, until: number) => Promise<QuotaHistory> {
    let held: HeldHistory | null = null;
    let heldRead = 0;
    let reads = 0;
    return async (since, until) => {
      const range = [Math.floor(since), Math.ceil(until)] as const;
      const read = ++reads;
      const next = (held && (await extend(held, ...range))) || (await readAll(...range));
      // Each read is complete on its own; one overtaken by a later read must not replace it.
      if (read > heldRead) {
        held = next;
        heldRead = read;
      }
      return next.shown;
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
