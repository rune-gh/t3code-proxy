/**
 * Antigravity banked resets. The quota summary lists them beside the model
 * groups, and `claimBankedQuotaReset` on the same host spends one, as the
 * Antigravity client does. React-free so tests can drive it directly.
 */

import type { AuthFileItem } from '@/types';
import { apiCallApi, getApiCallErrorMessage } from '@/services/api';
import { guardConfigConnection } from '@/services/api/configValue';
import {
  ANTIGRAVITY_CLAIM_RESET_METHOD,
  ANTIGRAVITY_QUOTA_URLS,
  ANTIGRAVITY_REQUEST_HEADERS,
  createStatusError,
} from '@/utils/quota';
import { isRecord } from '@/utils/helpers';
import { clearHubCooldown, requireAuthIndex } from '../../bankedResets/hub';
import type { BankedReset, BankedResetsListing, RedeemResult } from '../../bankedResets/model';
import { codexRedeemRequestId, creditExpiryMs } from '../codex/resetCredits';
import { resolveAntigravityProjectId } from './data';

const request = async (file: AuthFileItem, url: string, body: Record<string, string>) => {
  const result = await apiCallApi.request({
    authIndex: requireAuthIndex(file),
    method: 'POST',
    url,
    header: { ...ANTIGRAVITY_REQUEST_HEADERS },
    data: JSON.stringify(body),
  });
  // Google can report a failure inside a 200.
  if (
    result.statusCode < 200 ||
    result.statusCode >= 300 ||
    !isRecord(result.body) ||
    result.body.error
  ) {
    throw createStatusError(getApiCallErrorMessage(result), result.statusCode);
  }
  return result.body;
};

const requireProject = async (file: AuthFileItem): Promise<string> => {
  const project = await resolveAntigravityProjectId(file);
  if (!project) throw new Error('This account has no Google Cloud project id.');
  return project;
};

const blockedReason = (item: Record<string, unknown>): BankedReset['blocked'] => {
  // proto3 JSON leaves out a false `claimable`.
  if (item.claimable === true) return undefined;
  const reason = String(item.ineligibleReason ?? '');
  if (reason.endsWith('USAGE_BELOW_THRESHOLD')) return 'usage';
  return reason.endsWith('PLAN_MANAGER_ONLY') ? 'plan' : 'other';
};

/** The banked resets in a quota summary. */
export function parseAntigravityResets(summary: unknown, host: string): BankedReset[] {
  const items =
    isRecord(summary) && Array.isArray(summary.bankedResets) ? summary.bankedResets : [];
  return items.filter(isRecord).flatMap((item) => {
    const id = typeof item.resetId === 'string' ? item.resetId : '';
    const count = Number(item.remainingCount ?? 0);
    if (!id || !(count > 0)) return [];
    return [
      {
        id,
        expiresAt: creditExpiryMs(typeof item.expireTime === 'string' ? item.expireTime : ''),
        count,
        label: typeof item.displayLabel === 'string' ? item.displayLabel.trim() : '',
        blocked: blockedReason(item),
        host,
      },
    ];
  });
}

/** A daily host can answer with a partial summary; only one with Gemini's groups is complete. */
const isComplete = (summary: Record<string, unknown>) =>
  JSON.stringify(summary.groups ?? []).includes('"gemini-');

export async function listAntigravityResets(file: AuthFileItem): Promise<BankedResetsListing> {
  const project = await requireProject(file);
  let answered = false;
  let failure: unknown;
  for (const url of ANTIGRAVITY_QUOTA_URLS) {
    try {
      const summary = await request(file, url, { project });
      answered = true;
      const resets = parseAntigravityResets(summary, url.slice(0, url.lastIndexOf(':')));
      if (resets.length > 0 || isComplete(summary)) return { resets, error: '' };
    } catch (err: unknown) {
      failure ??= err;
    }
  }
  if (!answered) throw failure;
  return { resets: [], error: '' };
}

/**
 * Spend one. The request id names this use (the reset and how many were left),
 * so repeating an unanswered claim cannot spend a second one.
 */
export async function redeemAntigravityReset(
  file: AuthFileItem,
  reset: BankedReset
): Promise<RedeemResult> {
  const assertConnection = guardConfigConnection();
  const authIndex = requireAuthIndex(file);
  const project = await requireProject(file);
  assertConnection();
  await request(file, `${reset.host}:${ANTIGRAVITY_CLAIM_RESET_METHOD}`, {
    project,
    resetId: reset.id,
    requestId: codexRedeemRequestId(project, `${reset.id}:${reset.expiresAt}:${reset.count}`),
  });
  return {
    outcome: 'reset',
    cooldownCleared: await clearHubCooldown(authIndex, assertConnection),
  };
}
