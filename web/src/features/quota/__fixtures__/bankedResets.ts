/**
 * DEV-only banked resets of Claude, Grok and Antigravity for the fixture
 * session, answered as the hub's api-call envelope (Codex's live in
 * resetCredits.ts). In the owner pool (`&pool=owner`) the Max account holds
 * two kinds of Claude grant, Grok one token, and Antigravity two resets, one of
 * them refused until more is used. Using one removes it.
 */

import { ANTIGRAVITY_CLAIM_RESET_METHOD, ANTIGRAVITY_QUOTA_URLS } from '@/utils/quota/constants';
import {
  XAI_BILLING_WEEKLY_URL,
  XAI_REDEEM_RESET_URL,
  XAI_REMAINING_RESETS_URL,
} from '@/utils/quota/constants';

const HOUR = 3_600_000;
const ORGANIZATION = '00000000-0000-4000-8000-000000000000';

const varint = (value: number): number[] =>
  value < 128 ? [value] : [(value % 128) | 0x80, ...varint(Math.floor(value / 128))];
const field = (number: number, bytes: number[]) => [
  ...varint(number * 8 + 2),
  ...varint(bytes.length),
  ...bytes,
];
const ascii = (text: string) => Array.from(text, (char) => char.charCodeAt(0));
const frame = (flag: number, bytes: number[]) => [
  flag,
  0,
  0,
  bytes.length >> 8,
  bytes.length & 0xff,
  ...bytes,
];

/** A gRPC-Web answer as the hub relays it: mangled text, exact bytes beside it. */
export const grpcEnvelope = (message: number[], status = '0', detail = '') => {
  const bytes = [
    ...frame(0, message),
    ...frame(
      0x80,
      ascii(`grpc-status:${status}\r\ngrpc-message:${encodeURIComponent(detail)}\r\n`)
    ),
  ];
  return {
    status_code: 200,
    header: {},
    body: new TextDecoder().decode(new Uint8Array(bytes)),
    body_base64: btoa(String.fromCharCode(...bytes)),
  };
};

export const resetTokenMessage = (id: string, expiresAt: number) =>
  field(10, [
    ...field(10, ascii(id)),
    ...field(30, [0x08, ...varint(Math.floor(expiresAt / 1000))]),
  ]);

export function createBankedResetsFixture(now: number) {
  const at = (hours: number) => new Date(now + hours * HOUR).toISOString();
  const grant = (id: string, label: string, type: string, hours: number) => ({
    id,
    label,
    type,
    resets_total: 1,
    resets_left: 1,
    ends_at: at(hours),
    clears: ['five_hour', 'seven_day'],
    usable_now: true,
    use_requires_limit: false,
    percent_used: { seven_day: 40 },
  });
  const claude: Record<string, ReturnType<typeof grant>[]> = {
    'o-c2': [
      grant('winter_full', 'Winter reset', 'full', 30),
      grant('week_1', 'Weekly reset', 'weekly', 24 * 9),
    ],
  };
  const grok: Record<string, { id: string; expiresAt: number }[]> = {
    'o-g1': [{ id: 'restok_fixture', expiresAt: now + 24 * 11 * HOUR }],
  };
  const antigravity: Record<string, Record<string, unknown>[]> = {
    'o-a1': [
      {
        resetId: 'gemini-reset',
        displayLabel: 'Gemini models',
        expireTime: at(24 * 6),
        claimable: true,
        remainingCount: 1,
      },
      {
        resetId: 'claude-reset',
        displayLabel: 'Claude and GPT models',
        expireTime: at(24 * 14),
        ineligibleReason: 'QUOTA_SUMMARY_BANKED_RESET_INELIGIBLE_REASON_USAGE_BELOW_THRESHOLD',
        remainingCount: 1,
      },
    ],
  };
  const envelope = (body: unknown, statusCode = 200) => ({
    status_code: statusCode,
    header: {},
    body: JSON.stringify(body),
  });

  /** The envelope for a call about these resets, or null for any other upstream URL. */
  const handle = (call: Record<string, unknown>) => {
    const url = String(call.url ?? '');
    const account = String(call.authIndex ?? call.auth_index ?? '');
    const data = String(call.data ?? '');
    const take = <T>(from: Record<string, T[]>, match: (item: T) => boolean) => {
      const index = (from[account] ?? []).findIndex(match);
      return index >= 0 && from[account].splice(index, 1).length > 0;
    };

    if (url.includes('cedar_ember=1')) {
      return envelope({
        cedar_ember: { eligible: true, at_limit: false, grants: claude[account] ?? [] },
      });
    }
    if (url === 'https://api.anthropic.com/api/oauth/profile') {
      return envelope({ organization: { uuid: ORGANIZATION } });
    }
    if (url.endsWith('/reset_rate_limits')) {
      const { grant_id: id } = JSON.parse(data) as { grant_id: string };
      return envelope({
        result: take(claude, (item) => item.id === id) ? 'reset' : 'already_used',
      });
    }
    if (url === XAI_REMAINING_RESETS_URL) {
      return grpcEnvelope(
        (grok[account] ?? []).flatMap((token) => resetTokenMessage(token.id, token.expiresAt))
      );
    }
    if (url === XAI_REDEEM_RESET_URL) {
      return take(grok, (token) => data.endsWith(token.id))
        ? grpcEnvelope([])
        : grpcEnvelope([], '9', 'Token already redeemed');
    }
    if (url === XAI_BILLING_WEEKLY_URL) {
      return envelope({
        config: {
          creditUsagePercent: 62,
          currentPeriod: { type: 'USAGE_PERIOD_TYPE_WEEKLY', start: at(-72), end: at(96) },
        },
      });
    }
    if (ANTIGRAVITY_QUOTA_URLS.includes(url)) {
      const bucket = { bucketId: 'gemini-weekly', window: 'weekly', remainingFraction: 0.1 };
      return envelope({
        groups: [{ displayName: 'Gemini Models', buckets: [bucket] }],
        bankedResets: antigravity[account] ?? [],
      });
    }
    if (url.endsWith(`:${ANTIGRAVITY_CLAIM_RESET_METHOD}`)) {
      const { resetId } = JSON.parse(data) as { resetId: string };
      return take(antigravity, (item) => item.resetId === resetId)
        ? envelope({ quotaSummary: {} })
        : envelope({ error: { message: 'No such reset' } }, 404);
    }
    return null;
  };
  return { handle };
}
