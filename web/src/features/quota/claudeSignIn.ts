import type { QuotaHistory } from '@/services/api';

type Credential = {
  provider: string;
  authIndex: string;
  renewalState: unknown;
  expiresAt: unknown;
};

type SignIns = Map<string, 'soon' | 'required'>;

// Use the regularly polled hub state when available. A failed renewal can
// precede access expiry by several hours, during which the account still works.
export function claudeSignIns(
  files: Credential[],
  history: QuotaHistory | null,
  now: number
): SignIns {
  const states: SignIns = new Map();
  const reported = new Set<string>();
  for (const account of history?.accounts ?? []) {
    if (account.provider !== 'claude' || !account.renewalState) continue;
    reported.add(account.authIndex);
    if (account.renewalState === 'expired_sign_in_required')
      states.set(account.authIndex, 'required');
    if (account.renewalState === 'sign_in_required') states.set(account.authIndex, 'soon');
  }
  // A successful login clears a previous warning. An old warning cannot extend access.
  for (const file of files) {
    if (file.provider !== 'claude') continue;
    if (!reported.has(file.authIndex)) {
      if (file.renewalState === 'expired_sign_in_required') states.set(file.authIndex, 'required');
      if (file.renewalState === 'sign_in_required') states.set(file.authIndex, 'soon');
    }
    if (states.get(file.authIndex) === 'soon') {
      const expires = typeof file.expiresAt === 'string' ? Date.parse(file.expiresAt) : NaN;
      if (expires <= now || file.renewalState === 'expired_sign_in_required')
        states.set(file.authIndex, 'required');
    }
  }
  return states;
}

export function availableHistory(history: QuotaHistory, signIns: SignIns): QuotaHistory {
  if (!signIns.size) return history;
  return {
    ...history,
    accounts: history.accounts.map((account) =>
      signIns.get(account.authIndex) === 'required' ? { ...account, disabled: true } : account
    ),
  };
}
