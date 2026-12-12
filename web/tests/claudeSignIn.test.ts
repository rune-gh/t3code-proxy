import { expect, spyOn, test } from 'bun:test';
import { apiClient } from '@/services/api/client';
import { oauthApi } from '@/services/api/oauth';
import { normalizeQuotaHistory } from '@/services/api/quotaHistory';
import { availableHistory, claudeSignIns } from '@/features/quota/claudeSignIn';
import { buildPoolAccountRows } from '@/features/quota/accountRows';

const now = Date.UTC(2026, 11, 12);
const credential = {
  provider: 'claude',
  authIndex: 'a',
  renewalState: 'sign_in_required',
  expiresAt: new Date(now + 1000).toISOString(),
};

test('renewal warnings preserve usable access, stop counting expired capacity and clear on new login', () => {
  expect(claudeSignIns([credential], null, now).get('a')).toBe('soon');
  expect(claudeSignIns([credential], null, now + 1000).get('a')).toBe('required');
  const history = normalizeQuotaHistory({
    accounts: [{ auth_index: 'a', provider: 'claude', renewal_state: 'expired_sign_in_required' }],
    samples: [{ auth_index: 'a', t: now, windows: { seven_day: { used_percent: 10 } } }],
  });
  const states = claudeSignIns([credential], history, now);
  const available = availableHistory(history, states);
  expect(available.accounts[0].disabled).toBe(true);
  expect(history.accounts[0].disabled).toBe(false);
  const rows = buildPoolAccountRows(
    available,
    'claude',
    [{ ...credential, plan: null, label: 'a', disabled: false, signIn: states.get('a') }],
    now
  );
  expect(rows[0].weekly).toBeNull();
  history.accounts[0].renewalState = 'renewal_verified';
  expect(claudeSignIns([credential], history, now).size).toBe(0);
});

test('renewal targets just the selected Claude account and leaves normal login untargeted', async () => {
  const get = spyOn(apiClient, 'get').mockResolvedValue({ state: 'fixture' });
  try {
    await oauthApi.startAuth('anthropic', undefined, { authIndex: 'a' });
    expect(get).toHaveBeenLastCalledWith('/oauth/auth-url', {
      params: { provider: 'claude', is_webui: true, auth_index: 'a' },
    });
    await oauthApi.startAuth('anthropic');
    expect(get).toHaveBeenLastCalledWith('/oauth/auth-url', {
      params: { provider: 'claude', is_webui: true },
    });
  } finally {
    get.mockRestore();
  }
});

test('a cached renewal warning cannot restore expired capacity', () => {
  const history = normalizeQuotaHistory({
    accounts: [{ auth_index: 'a', provider: 'claude', renewal_state: 'sign_in_required' }],
  });
  for (const renewalState of ['sign_in_required', 'renewal_verified']) {
    expect(claudeSignIns([{ ...credential, renewalState }], history, now + 1000).get('a')).toBe(
      'required'
    );
  }
});
