/**
 * Banked resets: limit resets an account holds and its owner can spend early.
 * One shape for every provider that has them, so the tables, the calendar and
 * the confirmation treat Codex credits, Claude grants, SuperGrok reset tokens
 * and Antigravity banked resets alike. React-free.
 */

import type { AnthropicResetGrantStatus } from '@/services/api/claudeResetGrants';

export interface BankedReset {
  id: string;
  /** Null when the provider states no expiry. */
  expiresAt: number | null;
  /** How many times it can be used. */
  count: number;
  /** The provider's own name for it; empty when its resets are interchangeable. */
  label: string;
  /** The provider refuses it for now: too little used, or only the plan's manager may. */
  blocked?: 'usage' | 'plan' | 'other';
  /** Antigravity: the API host that listed it, which is also the one that redeems it. */
  host?: string;
}

export interface BankedResetsListing {
  resets: BankedReset[];
  /** Plain reason when the listing could not be read; resets is then empty. */
  error: string;
  /** Claude: the full answer, which its own grant dialog starts from. */
  claude?: AnthropicResetGrantStatus;
}

export interface BankedResetsEntry extends BankedResetsListing {
  status: 'loading' | 'ready' | 'error';
}

export type BankedResetsByAccount = Record<string, BankedResetsEntry>;

export type RedeemOutcome = 'reset' | 'nothing_to_reset' | 'no_credit' | 'already_redeemed';

export interface RedeemResult {
  outcome: RedeemOutcome;
  /** Only meaningful when the reset was spent: whether the hub cleared the cooldown. */
  cooldownCleared: boolean;
}

/** Resets still valid at `now`, soonest expiry first; one without an expiry comes last. */
export const validResets = (
  resets: readonly BankedReset[] | undefined,
  now: number
): BankedReset[] =>
  (resets ?? [])
    .filter((reset) => reset.count > 0 && (reset.expiresAt === null || reset.expiresAt > now))
    .sort((a, b) => (a.expiresAt ?? Infinity) - (b.expiresAt ?? Infinity));

export const countResets = (resets: readonly BankedReset[]): number =>
  resets.reduce((sum, reset) => sum + reset.count, 0);

/** Banked resets over the accounts whose listing succeeded; null when none did. */
export function totalBankedResets(
  byAccount: BankedResetsByAccount,
  keys: readonly string[],
  now: number
): number | null {
  const ready = keys.map((key) => byAccount[key]).filter((entry) => entry?.status === 'ready');
  if (ready.length === 0) return null;
  return ready.reduce((sum, entry) => sum + countResets(validResets(entry.resets, now)), 0);
}
