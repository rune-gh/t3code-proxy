/**
 * Per-account rows under each pool: the latest reading of every window an
 * account reports, which account soonest-reset-first sends the next new
 * conversation to, and how fresh the readings are. Pure; reads the same
 * history the pool chart uses.
 */

import { orderedAccounts } from './accountOrder';
import type { QuotaBudget, QuotaHistory, QuotaHistorySample } from '@/services/api';
import { claudePlanIncludesFable } from '@/utils/quota/claudePlans';
import {
  HOUR_MS,
  MINUTE_MS,
  isLivePoolProvider,
  nextResetAfter,
  parseWindowKey,
  samplesByAccount,
  weightForAccount,
  type PlanWeights,
  type PoolProvider,
} from './poolModel';
import { reportedWindowParts } from './poolWindowLabels';

export interface WindowReading {
  /** 0–100, % of the window left now. */
  remaining: number;
  /** Next reset instant, rolled forward past resets that already happened. */
  resetsAt: number | null;
  /** When the reading was taken. */
  readAt: number;
  /** Money the window allows (API-key providers with a budget). */
  budget?: QuotaBudget;
  /** What is left of each budget a combined window adds up; only the account details list them. */
  parts?: { key: string; label: string; remaining: number; budget: QuotaBudget }[];
  label?: string;
}

export interface PoolAccountInput {
  authIndex: string;
  label: string;
  plan: string | null;
  disabled: boolean;
  /** A live read failed for this account (from the quota cache). */
  liveError?: string;
  signIn?: 'soon' | 'required';
}

export interface PoolAccountRow extends PoolAccountInput {
  fiveHour: WindowReading | null;
  /**
   * The window soonest-reset-first orders by: `seven_day` for Claude and
   * Codex, the provider's longest window for everyone else.
   */
  weekly: WindowReading | null;
  /** Latest successful reading of any window. */
  lastReadAt: number | null;
  /** Error of the newest sample when it is newer than the last success, else the live error. */
  error: string;
  /** All model groups are blocked, or an account-wide limit is empty. */
  exhausted: boolean;
  exhaustedGroups?: string[];
  primaryExhausted?: boolean;
  /** The account soonest-reset-first would pick for the next new conversation. */
  isNext: boolean;
  /** Every window the table or the account details show for this provider, by backend key. */
  windows: Record<string, WindowReading | null>;
  /** Plan weight this account counts with in the pool. */
  weight: number;
}

export interface PoolRowOptions {
  order?: readonly string[];
  /**
   * Window columns for providers other than Claude and Codex, by backend key;
   * `primary` is the window that orders accounts (usually the longest).
   */
  windowKeys?: readonly string[];
  primary?: string | null;
  /** Effective plan weights for the provider. */
  weights?: PlanWeights;
}

/** Backend window keys per column. */
export const ROW_WINDOW_KEYS = {
  fiveHour: 'five_hour',
  weekly: 'seven_day',
  scopedWeekly: 'seven_day_fable',
} as const;

const EPSILON = 1e-6;

/** Readings that keep arriving without a window this long mean the account lost it. */
const RETIRED_WINDOW_MS = 6 * HOUR_MS;

/**
 * Latest successful reading of one window key at or before `now`; null when
 * the account's later readings stopped listing the window (it was retired).
 */
export function readWindow(
  samples: readonly QuotaHistorySample[],
  key: string,
  now: number
): WindowReading | null {
  let latestReading = -Infinity;
  for (let i = samples.length - 1; i >= 0; i -= 1) {
    const sample = samples[i];
    if (sample.t > now || sample.error) continue;
    latestReading = Math.max(latestReading, sample.t);
    const window = sample.windows[key];
    if (!window || window.usedPercent == null) continue;
    if (latestReading - sample.t > RETIRED_WINDOW_MS) return null;
    const passed = window.resetsAt !== null && window.resetsAt <= now;
    return {
      remaining: passed ? 100 : Math.min(100, Math.max(0, 100 - window.usedPercent)),
      resetsAt: nextResetAfter(window.resetsAt, window.periodHours, now),
      readAt: sample.t,
      ...(window.label ? { label: window.label } : {}),
      ...(window.budget ? { budget: window.budget } : {}),
      ...(window.parts
        ? {
            parts: window.parts.map(({ key: partKey, label, usedPercent, budget }) => ({
              key: partKey,
              label,
              remaining: passed ? 100 : 100 - usedPercent,
              budget,
            })),
          }
        : {}),
    };
  }
  return null;
}

/** The budgets behind a combined window (Mistral: API usage, Vibe Code), one line each. */
export const windowPartLines = (reading: WindowReading | null) =>
  (reading?.parts ?? []).map(({ key, label, remaining, budget }) => ({
    key,
    label,
    // The combined line above them already says when they reset.
    reading: { remaining, budget, resetsAt: null, readAt: reading!.readAt },
  }));

/** The hub's default `routing.plan-headroom-reserve`. */
export const DEFAULT_HEADROOM_RESERVE = 10;

/** Plan-weighted 5-hour headroom below the reserve: the hub holds new conversations off it. */
const isTight = (row: PoolAccountRow): boolean =>
  row.fiveHour !== null && row.weight * row.fiveHour.remaining < DEFAULT_HEADROOM_RESERVE;

/**
 * Mirror of the hub's soonest-reset-first pick among accounts it can see:
 * enabled, read, and not out of allowance; accounts with little 5-hour
 * headroom are passed over while another has room; earliest weekly reset wins,
 * ties break on auth index. An estimate: the hub also probes unread accounts
 * first, and the reserve may be configured differently.
 */
export function pickNextAccount(rows: readonly PoolAccountRow[]): string | null {
  const usable = rows.filter(
    (row) =>
      !row.disabled &&
      row.signIn !== 'required' &&
      !row.exhausted &&
      !row.primaryExhausted &&
      row.weekly?.resetsAt
  );
  const roomy = usable.filter((row) => !isTight(row));
  let best: PoolAccountRow | null = null;
  (roomy.length > 0 ? roomy : usable).forEach((row) => {
    if (!row.weekly?.resetsAt) return;
    if (
      !best ||
      row.weekly.resetsAt < best.weekly!.resetsAt! ||
      (row.weekly.resetsAt === best.weekly!.resetsAt && row.authIndex < best.authIndex)
    ) {
      best = row;
    }
  });
  return (best as PoolAccountRow | null)?.authIndex ?? null;
}

/** Disabled accounts last; then soonest weekly reset; unknown resets after known ones. */
export function compareAccountRows(a: PoolAccountRow, b: PoolAccountRow): number {
  if (a.disabled !== b.disabled) return a.disabled ? 1 : -1;
  const ar = a.weekly?.resetsAt ?? Infinity;
  const br = b.weekly?.resetsAt ?? Infinity;
  if (ar !== br) return ar - br;
  return a.authIndex < b.authIndex ? -1 : a.authIndex > b.authIndex ? 1 : 0;
}

// Antigravity limits apply within a model group. Either period can block that
// group, while another group on the same account can still accept requests.
function modelGroupLimits(windows: PoolAccountRow['windows'], primary: string | null) {
  const groups = new Set<string>();
  const empty = new Set<string>();
  let primaryGroup: string | undefined;
  for (const [key, reading] of Object.entries(windows)) {
    if (!reading) continue;
    const group =
      (reading.label && reportedWindowParts(reading.label)?.group) ||
      parseWindowKey(key).scope?.replace(/^Group /, '') ||
      key;
    groups.add(group);
    if (key === primary) primaryGroup = group;
    if (reading.remaining <= EPSILON) empty.add(group);
  }
  return {
    exhausted: groups.size > 0 && empty.size === groups.size,
    exhaustedGroups: [...empty],
    primaryExhausted: primaryGroup !== undefined && empty.has(primaryGroup),
  };
}

export function buildPoolAccountRows(
  history: QuotaHistory,
  provider: PoolProvider,
  accounts: readonly PoolAccountInput[],
  now: number,
  options: PoolRowOptions = {}
): PoolAccountRow[] {
  const byAccount = samplesByAccount(history);
  const historyAccounts = new Map(
    history.accounts
      .filter((account) => account.provider === provider)
      .map((account) => [account.authIndex, account])
  );
  const named = isLivePoolProvider(provider);
  const extraKeys = named ? [] : (options.windowKeys ?? []);
  const primary = named ? ROW_WINDOW_KEYS.weekly : (options.primary ?? extraKeys[0] ?? null);

  const rows: PoolAccountRow[] = accounts.map((account) => {
    // Preserve history on disk, but never present an expired login's old readings as usable.
    const samples = account.signIn === 'required' ? [] : (byAccount.get(account.authIndex) ?? []);
    const fiveHour = named ? readWindow(samples, ROW_WINDOW_KEYS.fiveHour, now) : null;
    const recorded = historyAccounts.get(account.authIndex);
    const plan = account.plan ?? recorded?.plan ?? null;
    // A plan without Fable has no Fable capacity, whatever limit Anthropic still reports.
    const scopedWeekly =
      provider === 'claude' && claudePlanIncludesFable(plan)
        ? readWindow(samples, ROW_WINDOW_KEYS.scopedWeekly, now)
        : null;
    const windows: Record<string, WindowReading | null> = {};
    if (named) {
      windows[ROW_WINDOW_KEYS.fiveHour] = fiveHour;
      windows[ROW_WINDOW_KEYS.weekly] = readWindow(samples, ROW_WINDOW_KEYS.weekly, now);
      if (provider === 'claude') windows[ROW_WINDOW_KEYS.scopedWeekly] = scopedWeekly;
    } else {
      extraKeys.forEach((key) => {
        windows[key] = readWindow(samples, key, now);
      });
    }
    const weekly = primary ? (windows[primary] ?? readWindow(samples, primary, now)) : null;
    const readings = Object.values(windows).filter(
      (reading): reading is WindowReading => reading !== null
    );
    const lastReadAt = readings.length ? Math.max(...readings.map((r) => r.readAt)) : null;
    const newest = [...samples].reverse().find((sample) => sample.t <= now);
    const sampleError =
      newest?.error && (lastReadAt === null || newest.t > lastReadAt) ? newest.error : '';
    const limits =
      provider === 'antigravity'
        ? modelGroupLimits(windows, primary)
        : {
            exhausted: named
              ? (weekly !== null && weekly.remaining <= EPSILON) ||
                (fiveHour !== null && fiveHour.remaining <= EPSILON)
              : readings.some((reading) => reading.remaining <= EPSILON),
          };
    return {
      ...account,
      plan,
      fiveHour,
      weekly,
      lastReadAt,
      error: sampleError || account.liveError || '',
      ...limits,
      isNext: false,
      windows,
      weight: weightForAccount({ plan, weight: recorded?.weight ?? null }, options.weights),
    };
  });

  const order = options.order ?? [];
  const sorted = orderedAccounts(rows.sort(compareAccountRows), order);
  const preferred = sorted.find(
    (row) =>
      !row.disabled &&
      row.signIn !== 'required' &&
      !row.exhausted &&
      !row.primaryExhausted &&
      order.includes(row.authIndex)
  );
  const next = preferred?.authIndex ?? pickNextAccount(rows);
  rows.forEach((row) => {
    row.isNext = row.authIndex === next;
  });
  return sorted;
}

/** Newest reading across rows. */
export const latestReadingAt = (rows: readonly PoolAccountRow[]): number | null => {
  const times = rows.map((row) => row.lastReadAt).filter((t): t is number => t !== null);
  return times.length ? Math.max(...times) : null;
};

/** Readings older than three poll intervals (at least 30 minutes) are stale. */
export const isReadingStale = (
  lastReadAt: number | null,
  now: number,
  intervalSeconds: number
): boolean =>
  lastReadAt !== null && now - lastReadAt > Math.max(30 * MINUTE_MS, 3 * intervalSeconds * 1000);
