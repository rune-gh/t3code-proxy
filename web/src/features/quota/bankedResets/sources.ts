/**
 * Where each provider's banked resets come from and how one is spent. A
 * provider without an entry offers none. Listings never throw: a failure marks
 * only that account. Claude has no `redeem` here because its grants differ in
 * what they refill and an unanswered claim must be retried with its original
 * request id; ClaudeUseReset owns that.
 */

import type { AuthFileItem } from '@/types';
import {
  readResetGrantsForCard,
  RESET_GRANT_READ_DELAY_MS,
} from '../providers/claude/resetGrantReads';
import {
  listAntigravityResets,
  redeemAntigravityReset,
} from '../providers/antigravity/bankedResets';
import {
  creditExpiryMs,
  listCodexResetCredits,
  redeemCodexResetCredit,
} from '../providers/codex/resetCredits';
import { listXaiResets, redeemXaiReset } from '../providers/xai/resetTokens';
import { requireAuthIndex } from './hub';
import type { BankedReset, BankedResetsListing, RedeemResult } from './model';

interface BankedResetSource {
  list: (file: AuthFileItem) => Promise<BankedResetsListing>;
  redeem?: (file: AuthFileItem, reset: BankedReset) => Promise<RedeemResult>;
}

const listClaudeResets = async (file: AuthFileItem): Promise<BankedResetsListing> => {
  // The quota read calls the same endpoint, which refuses bursts: go after it.
  await new Promise((resolve) => setTimeout(resolve, RESET_GRANT_READ_DELAY_MS));
  const claude = await readResetGrantsForCard(requireAuthIndex(file));
  return {
    resets: claude.grants.map((grant) => ({
      id: grant.id,
      expiresAt: creditExpiryMs(grant.endsAt ?? ''),
      count: grant.resetsLeft,
      label: grant.label,
    })),
    error: '',
    claude,
  };
};

const SOURCES: Record<string, BankedResetSource> = {
  codex: {
    list: async (file) => {
      const { credits, error } = await listCodexResetCredits(file);
      return {
        resets: credits.map((credit) => ({
          id: credit.id,
          expiresAt: creditExpiryMs(credit.expiresAt),
          count: 1,
          label: '',
        })),
        error,
      };
    },
    redeem: (file, reset) => redeemCodexResetCredit(file, reset.id),
  },
  claude: { list: listClaudeResets },
  xai: { list: listXaiResets, redeem: redeemXaiReset },
  antigravity: { list: listAntigravityResets, redeem: redeemAntigravityReset },
};

export const hasBankedResets = (provider: string): boolean =>
  Object.keys(SOURCES).includes(provider);

export async function listBankedResets(
  provider: string,
  file: AuthFileItem
): Promise<BankedResetsListing> {
  try {
    return await SOURCES[provider].list(file);
  } catch (err: unknown) {
    return { resets: [], error: err instanceof Error ? err.message : String(err) };
  }
}

export function redeemBankedReset(
  provider: string,
  file: AuthFileItem,
  reset: BankedReset
): Promise<RedeemResult> {
  const redeem = SOURCES[provider]?.redeem;
  if (!redeem) throw new Error('This provider has no banked resets to use here.');
  return redeem(file, reset);
}
