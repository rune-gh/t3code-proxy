/**
 * Banked resets of every provider that has them: listing, counting and spending
 * through the hub, and where the Overview offers them.
 */

import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import '@/i18n/index';
import { apiCallApi, authFilesApi, type ApiCallRequest, type ApiCallResult } from '@/services/api';
import {
  countResets,
  totalBankedResets,
  validResets,
  type BankedReset,
} from '@/features/quota/bankedResets/model';
import {
  hasBankedResets,
  listBankedResets,
  redeemBankedReset,
} from '@/features/quota/bankedResets/sources';
import { PoolAccountsTable } from '@/features/quota/components/PoolAccountsTable';
import { grpcEnvelope, resetTokenMessage } from '@/features/quota/__fixtures__/bankedResets';
import type { PoolAccountRow } from '@/features/quota/accountRows';
import { parseResetTokens } from '@/features/quota/providers/xai/resetTokens';
import {
  ANTIGRAVITY_QUOTA_URLS,
  XAI_BILLING_WEEKLY_URL,
  XAI_REDEEM_RESET_URL,
  XAI_REMAINING_RESETS_URL,
} from '@/utils/quota';

const NOW = Date.UTC(2026, 11, 25, 12);
const DAY = 86_400_000;
/** A GetRemainingResets answer grok.com really gave. */
const CAPTURED = '5221520d726573746f6b5f76705944716fa20106089c80f3d306f20106089cbd96d506';

const mocks: Array<{ mockRestore(): void }> = [];
afterEach(() => {
  for (const mock of mocks.splice(0)) mock.mockRestore();
});

const json = (body: unknown, statusCode = 200): ApiCallResult => ({
  statusCode,
  header: {},
  bodyText: JSON.stringify(body),
  body,
});
const grpc = (...args: Parameters<typeof grpcEnvelope>): ApiCallResult => {
  const { status_code: statusCode, header, body, body_base64: bodyBase64 } = grpcEnvelope(...args);
  return { statusCode, header, bodyText: body, body, bodyBase64 };
};

/** Answers hub calls by URL and records them. */
function hub(answers: Record<string, ApiCallResult>) {
  const calls: ApiCallRequest[] = [];
  const cleared: string[] = [];
  mocks.push(
    spyOn(apiCallApi, 'request').mockImplementation(async (request) => {
      calls.push(request);
      const answer = answers[request.url];
      if (!answer) throw new Error(`unexpected ${request.url}`);
      return answer;
    }),
    spyOn(authFilesApi, 'resetCooldown').mockImplementation(async (authIndex) => {
      cleared.push(authIndex);
      return { status: 'ok', auth_index: authIndex, models: [] };
    })
  );
  return { calls, cleared, sent: (url: string) => calls.filter((call) => call.url === url) };
}

const reset = (overrides: Partial<BankedReset> = {}): BankedReset => ({
  id: 'r1',
  expiresAt: NOW + DAY,
  count: 1,
  label: '',
  ...overrides,
});

describe('counting', () => {
  test('expired and used-up resets do not count; the soonest expiry leads', () => {
    const resets = validResets(
      [
        reset({ id: 'open', expiresAt: null }),
        reset({ id: 'late', expiresAt: NOW + 9 * DAY, count: 2 }),
        reset({ id: 'soon' }),
        reset({ id: 'gone', expiresAt: NOW }),
        reset({ id: 'empty', count: 0 }),
      ],
      NOW
    );
    expect(resets.map(({ id }) => id)).toEqual(['soon', 'late', 'open']);
    expect(countResets(resets)).toBe(4);
  });

  test('a pool total counts only accounts whose listing succeeded', () => {
    const byAccount = {
      a: { status: 'ready' as const, resets: [reset({ count: 2 })], error: '' },
      b: { status: 'ready' as const, resets: [reset({ expiresAt: NOW - 1 })], error: '' },
      c: { status: 'error' as const, resets: [], error: '503' },
    };
    expect(totalBankedResets(byAccount, ['a', 'b', 'c'], NOW)).toBe(2);
    expect(totalBankedResets(byAccount, ['b'], NOW)).toBe(0);
    expect(totalBankedResets(byAccount, ['c'], NOW)).toBeNull();
  });
});

describe('Grok reset tokens', () => {
  const file = { name: 'xai.json', type: 'xai', auth_index: 'g1' };
  const usage = (creditUsagePercent?: number | null) =>
    json({
      config: {
        ...(creditUsagePercent === undefined ? {} : { creditUsagePercent }),
        currentPeriod: {
          type: 'USAGE_PERIOD_TYPE_WEEKLY',
          start: new Date(NOW - 3 * DAY).toISOString(),
          end: new Date(NOW + 4 * DAY).toISOString(),
        },
      },
    });

  test('decodes a captured answer', () => {
    const bytes = Uint8Array.from(CAPTURED.match(/../g)!, (pair) => parseInt(pair, 16));
    expect(parseResetTokens(bytes)).toEqual([
      reset({ id: 'restok_vpYDqo', expiresAt: Date.UTC(2026, 8, 12, 18, 49) }),
    ]);
  });

  test('lists tokens from the exact bytes, and none from an empty answer', async () => {
    const { calls } = hub({
      [XAI_REMAINING_RESETS_URL]: grpc(resetTokenMessage('tok', NOW + DAY)),
    });
    expect(await listBankedResets('xai', file)).toEqual({
      resets: [reset({ id: 'tok' })],
      error: '',
    });
    expect(calls[0].data).toBe('\0\0\0\0\0');
    mocks.splice(0).forEach((mock) => mock.mockRestore());
    hub({ [XAI_REMAINING_RESETS_URL]: grpc([]) });
    expect(await listBankedResets('xai', file)).toEqual({ resets: [], error: '' });
  });

  test('a failure behind HTTP 200, a cut-off answer and an HTTP error all read as errors', async () => {
    for (const [answer, error] of [
      [grpc([], '16', 'Token expired'), 'Token expired'],
      [{ ...grpc([]), bodyBase64: btoa('\0\0\0\0\x09x') }, 'Unexpected reset tokens response.'],
      [json({ error: 'denied' }, 403), '403 denied'],
    ] as const) {
      hub({ [XAI_REMAINING_RESETS_URL]: answer });
      expect(await listBankedResets('xai', file)).toEqual({ resets: [], error });
      mocks.splice(0).forEach((mock) => mock.mockRestore());
    }
  });

  test('spends the chosen token and clears the cooldown', async () => {
    const { sent, cleared } = hub({
      [XAI_BILLING_WEEKLY_URL]: usage(80),
      [XAI_REDEEM_RESET_URL]: grpc([]),
    });
    expect(await redeemBankedReset('xai', file, reset({ id: 'tok' }))).toEqual({
      outcome: 'reset',
      cooldownCleared: true,
    });
    // One frame of five bytes holding `string token_id = 10`.
    expect(sent(XAI_REDEEM_RESET_URL).map((call) => call.data)).toEqual(['\0\0\0\0\x05R\x03tok']);
    expect(cleared).toEqual(['g1']);
  });

  test('never sends a token on an unused week or when usage is unknown', async () => {
    const unused = hub({ [XAI_BILLING_WEEKLY_URL]: usage(0) });
    expect((await redeemBankedReset('xai', file, reset())).outcome).toBe('nothing_to_reset');
    expect(unused.calls).toHaveLength(1);
    mocks.splice(0).forEach((mock) => mock.mockRestore());
    const unknown = hub({ [XAI_BILLING_WEEKLY_URL]: usage(null) });
    await expect(redeemBankedReset('xai', file, reset())).rejects.toThrow('no reset was used');
    expect(unknown.calls).toHaveLength(1);
  });

  test('tells a spent token, a lost token and an unknown failure apart', async () => {
    const redeem = (status: string, detail: string) => {
      mocks.splice(0).forEach((mock) => mock.mockRestore());
      const { cleared } = hub({
        [XAI_BILLING_WEEKLY_URL]: usage(80),
        [XAI_REDEEM_RESET_URL]: grpc([], status, detail),
      });
      return redeemBankedReset('xai', file, reset()).then(({ outcome }) => [
        outcome,
        cleared.length,
      ]);
    };
    expect(await redeem('9', 'Token already redeemed')).toEqual(['already_redeemed', 1]);
    expect(await redeem('9', 'Token expired')).toEqual(['no_credit', 0]);
    expect(await redeem('3', 'redeem_reset(), Invalid token_id')).toEqual(['no_credit', 0]);
    await expect(redeem('13', 'Internal')).rejects.toThrow('Internal');
  });
});

describe('Antigravity banked resets', () => {
  const file = { name: 'ag.json', type: 'antigravity', auth_index: 'a1', project_id: 'p1' };
  const [daily, sandbox, production] = ANTIGRAVITY_QUOTA_URLS;
  const summary = (bucketId: string, bankedResets?: unknown[]) =>
    json({ groups: [{ buckets: [{ bucketId }] }], bankedResets });

  test('lists what is left, why one is refused, and the host that knows it', async () => {
    hub({
      [daily]: summary('claude-weekly'),
      [sandbox]: json({ error: { message: 'down' } }, 503),
      [production]: summary('gemini-weekly', [
        {
          resetId: 'a',
          displayLabel: 'Gemini',
          expireTime: new Date(NOW + DAY).toISOString(),
          claimable: true,
          remainingCount: 2,
        },
        {
          resetId: 'b',
          ineligibleReason: 'QUOTA_SUMMARY_BANKED_RESET_INELIGIBLE_REASON_USAGE_BELOW_THRESHOLD',
          remainingCount: 1,
        },
        {
          resetId: 'c',
          ineligibleReason: 'QUOTA_SUMMARY_BANKED_RESET_INELIGIBLE_REASON_PLAN_MANAGER_ONLY',
          remainingCount: 1,
        },
        { resetId: 'spent', claimable: true },
      ]),
    });
    const host = 'https://cloudcode-pa.googleapis.com/v1internal';
    expect(await listBankedResets('antigravity', file)).toEqual({
      resets: [
        reset({ id: 'a', label: 'Gemini', count: 2, host }),
        reset({ id: 'b', expiresAt: null, blocked: 'usage', host }),
        reset({ id: 'c', expiresAt: null, blocked: 'plan', host }),
      ],
      error: '',
    });
  });

  test('stops at the first complete summary, and fails only when no host answers', async () => {
    const { calls } = hub({ [daily]: summary('gemini-weekly') });
    expect(await listBankedResets('antigravity', file)).toEqual({ resets: [], error: '' });
    expect(calls).toHaveLength(1);
    mocks.splice(0).forEach((mock) => mock.mockRestore());
    const down = json({ error: { message: 'down' } }, 503);
    hub({ [daily]: down, [sandbox]: down, [production]: down });
    expect((await listBankedResets('antigravity', file)).error).toBe('503 down');
  });

  test('a repeated claim keeps its request id; the next use gets a new one', async () => {
    const host = 'https://cloudcode-pa.googleapis.com/v1internal';
    const url = `${host}:claimBankedQuotaReset`;
    const { sent, cleared } = hub({ [url]: json({ quotaSummary: {} }) });
    const twoLeft = reset({ id: 'a', count: 2, host });
    expect((await redeemBankedReset('antigravity', file, twoLeft)).outcome).toBe('reset');
    await redeemBankedReset('antigravity', file, twoLeft);
    await redeemBankedReset('antigravity', file, { ...twoLeft, count: 1 });
    const bodies = sent(url).map((call) => JSON.parse(call.data!));
    expect(bodies[0]).toMatchObject({ project: 'p1', resetId: 'a' });
    expect(bodies[1].requestId).toBe(bodies[0].requestId);
    expect(bodies[2].requestId).not.toBe(bodies[0].requestId);
    expect(cleared).toHaveLength(3);
  });

  test('an error inside a 200 is not a used reset', async () => {
    const host = 'https://cloudcode-pa.googleapis.com/v1internal';
    const { cleared } = hub({
      [`${host}:claimBankedQuotaReset`]: json({ error: { message: 'Not eligible' } }),
    });
    await expect(redeemBankedReset('antigravity', file, reset({ host }))).rejects.toThrow(
      'Not eligible'
    );
    expect(cleared).toEqual([]);
  });
});

test('Claude grants list each kind with how many uses are left', async () => {
  const grant = { resets_total: 3, starts_at: null, clears: ['seven_day'], usable_now: true };
  hub({
    'https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1': json({
      cedar_ember: {
        eligible: true,
        grants: [
          {
            ...grant,
            id: 'weekly',
            label: 'Weekly',
            resets_left: 2,
            ends_at: new Date(NOW + DAY).toISOString(),
          },
          { ...grant, id: 'used', label: 'Used', resets_left: 0 },
        ],
      },
    }),
  });
  const listing = await listBankedResets('claude', {
    name: 'c.json',
    type: 'claude',
    auth_index: 'c1',
  });
  expect(validResets(listing.resets, NOW)).toEqual([
    reset({ id: 'weekly', label: 'Weekly', count: 2 }),
  ]);
  expect(listing.claude?.grants).toHaveLength(2);
});

test('providers without banked resets are left alone', () => {
  expect(['codex', 'claude', 'xai', 'antigravity'].every(hasBankedResets)).toBe(true);
  expect(['mistral', 'kimi', 'plugin', 'toString'].some(hasBankedResets)).toBe(false);
});

describe('accounts table', () => {
  const row: PoolAccountRow = {
    authIndex: 'a',
    label: 'a@example.com',
    plan: 'pro',
    weight: 1,
    disabled: false,
    fiveHour: null,
    weekly: null,
    windows: {},
    exhausted: false,
    isNext: false,
    error: '',
    lastReadAt: null,
  } as PoolAccountRow;
  const render = (provider: string, resets: BankedReset[], overrides = {}) =>
    renderToStaticMarkup(
      createElement(PoolAccountsTable, {
        provider,
        providerLabel: provider,
        rows: [row],
        now: NOW,
        locale: 'en',
        banked: { a: { status: 'ready', resets, error: '' } },
        onUseReset: () => undefined,
        ...(provider === 'claude' ? {} : { windowColumns: [{ key: 'weekly', label: 'Weekly' }] }),
        ...overrides,
      })
    );

  test('Claude gets the banked resets column Codex has', () => {
    const markup = render('claude', [reset({ count: 2 })]);
    expect(markup).toContain('Banked resets');
    expect(markup).toContain('next expires Dec 26');
    expect(markup).toContain('Use reset');
    expect(render('claude', [])).not.toContain('Use reset');
  });

  test('a reset whose answer was lost is retried in place of using another', () => {
    const unansweredResets = new Set(['a']);
    const buttons = (markup: string) =>
      [...markup.matchAll(/<button[^>]*>(?:<[^>]*>)*([^<]+)/g)].map(([, text]) => text);
    expect(buttons(render('claude', [reset()]))).toEqual(['Use reset']);
    expect(buttons(render('claude', [reset()], { unansweredResets }))).toEqual(['Retry']);
    // The lost claim may have spent the last one, and the listing may be unreadable.
    expect(buttons(render('claude', [], { unansweredResets }))).toEqual(['Retry']);
    const banked = { a: { status: 'error', resets: [], error: '503 down' } };
    const failed = render('claude', [], { banked, unansweredResets });
    expect(buttons(failed)).toEqual(['Retry']);
    expect(failed).toContain('title="503 down"');
    expect(render('claude', [], { unansweredResets: new Set(['b']) })).not.toContain('<button');
  });

  test('an empty 5-hour limit writes its reset like the others, over two lines', () => {
    const resetsAt = NOW + 90 * 60_000;
    const markup = render('claude', [], {
      rows: [{ ...row, fiveHour: { remaining: 0, resetsAt, readAt: NOW } }],
    });
    expect(markup).toMatch(/>resets [A-Z][a-z]{2} \d{1,2}:30 [AP]M<\/span><span[^>]*>1h 30m</);
  });

  test('elsewhere only an account that holds one offers it', () => {
    expect(render('xai', [reset({ count: 2 })])).toContain('Use reset (2)');
    expect(render('xai', [])).not.toMatch(/reset/i);
    expect(render('xai', [reset({ expiresAt: NOW - 1 })])).not.toContain('Use reset');
    expect(render('xai', [reset()], { onUseReset: undefined })).toContain('1 banked reset');
  });

  test('a listing that failed says so instead of looking like none', () => {
    const banked = { a: { status: 'error', resets: [], error: '503 down' } };
    expect(render('xai', [], { banked })).toContain('title="503 down">Banked resets unavailable');
    // The row's own error already covers it.
    const failed = render('xai', [], { banked, rows: [{ ...row, error: 'offline' }] });
    expect(failed).not.toContain('Banked resets unavailable');
  });
});
