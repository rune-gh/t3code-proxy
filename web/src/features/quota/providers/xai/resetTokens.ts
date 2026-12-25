/**
 * SuperGrok reset tokens: each refills the weekly limit once, before it expires.
 *
 * grok.com serves them over gRPC-Web, and the xAI login's own bearer is enough.
 * The messages are small enough to read by hand (consumer_ui.proto):
 *   GetRemainingResets() -> { repeated Token tokens = 10 }
 *   Token { string token_id = 10; Timestamp validity_start = 20, validity_end = 30 }
 *   RedeemReset({ string token_id = 10 })
 * React-free so tests can drive it directly.
 */

import type { AuthFileItem } from '@/types';
import { apiCallApi, getApiCallErrorMessage, type ApiCallResult } from '@/services/api';
import { guardConfigConnection } from '@/services/api/configValue';
import {
  XAI_BILLING_WEEKLY_URL,
  XAI_REDEEM_RESET_URL,
  XAI_REMAINING_RESETS_URL,
  XAI_REQUEST_HEADERS,
  createStatusError,
  isPaidXaiAuthFile,
} from '@/utils/quota';
import { clearHubCooldown, requireAuthIndex } from '../../bankedResets/hub';
import type { BankedReset, BankedResetsListing, RedeemResult } from '../../bankedResets/model';
import { buildXaiRequestHeaders, requestXaiBilling } from './data';

const REDEEM_TIMEOUT_MS = 30_000;

const GRPC_WEB_HEADERS = {
  Authorization: XAI_REQUEST_HEADERS.Authorization,
  'x-xai-token-auth': XAI_REQUEST_HEADERS['x-xai-token-auth'],
  'user-agent': XAI_REQUEST_HEADERS['user-agent'],
  'Content-Type': 'application/grpc-web+proto',
  'x-grpc-web': '1',
};

/* ---------- wire format ---------- */

function readVarint(bytes: Uint8Array, start: number): [value: number, next: number] {
  let value = 0;
  for (let index = start, scale = 1; index < bytes.length; index += 1, scale *= 128) {
    value += (bytes[index] & 0x7f) * scale;
    if ((bytes[index] & 0x80) === 0) return [value, index + 1];
  }
  throw new Error('Unexpected reset tokens response.');
}

/** Varint and length-delimited fields; the fixed-width ones are skipped. */
function readFields(bytes: Uint8Array): { field: number; value: number | Uint8Array }[] {
  const fields: { field: number; value: number | Uint8Array }[] = [];
  let index = 0;
  while (index < bytes.length) {
    const [key, afterKey] = readVarint(bytes, index);
    const field = Math.floor(key / 8);
    const wireType = key % 8;
    if (wireType === 0) {
      const [value, next] = readVarint(bytes, afterKey);
      fields.push({ field, value });
      index = next;
      continue;
    }
    let from = afterKey;
    let length = wireType === 1 ? 8 : 4;
    if (wireType === 2) [length, from] = readVarint(bytes, afterKey);
    else if (wireType !== 1 && wireType !== 5) throw new Error('Unexpected reset tokens response.');
    index = from + length;
    if (index > bytes.length) throw new Error('Unexpected reset tokens response.');
    if (wireType === 2) fields.push({ field, value: bytes.subarray(from, index) });
  }
  return fields;
}

const messageAt = (fields: ReturnType<typeof readFields>, field: number): Uint8Array | null => {
  const value = fields.find((entry) => entry.field === field)?.value;
  return value instanceof Uint8Array ? value : null;
};

/** The tokens in a GetRemainingResets message. */
export function parseResetTokens(message: Uint8Array): BankedReset[] {
  return readFields(message).flatMap(({ field, value }) => {
    if (field !== 10 || !(value instanceof Uint8Array)) return [];
    const token = readFields(value);
    const id = messageAt(token, 10);
    if (!id?.length) return [];
    const validityEnd = messageAt(token, 30);
    const seconds = validityEnd && readFields(validityEnd).find((entry) => entry.field === 1);
    return [
      {
        id: new TextDecoder().decode(id),
        expiresAt: typeof seconds?.value === 'number' ? seconds.value * 1000 : null,
        count: 1,
        label: '',
      },
    ];
  });
}

/**
 * One gRPC-Web data frame with an optional `string = 10` field. Its bytes all
 * stay under 0x80, so it survives the hub's JSON string body.
 */
export function encodeTokenRequest(tokenId = ''): string {
  if (tokenId && !/^[\x21-\x7e]{1,125}$/.test(tokenId)) throw new Error('Unusable reset token id.');
  const message = tokenId ? `\x52${String.fromCharCode(tokenId.length)}${tokenId}` : '';
  return `\0\0\0\0${String.fromCharCode(message.length)}${message}`;
}

const bodyBytes = (result: ApiCallResult): Uint8Array =>
  result.bodyBase64
    ? Uint8Array.from(atob(result.bodyBase64), (char) => char.charCodeAt(0))
    : new TextEncoder().encode(result.bodyText);

export interface GrpcAnswer {
  message: Uint8Array;
  status: string;
  detail: string;
}

/** gRPC reports failure in a trailer behind HTTP 200, so the status is always read. */
export function parseGrpcWeb(result: ApiCallResult): GrpcAnswer {
  const trailers = new Map(
    Object.entries(result.header).map(([name, values]) => [name.toLowerCase(), values?.[0] ?? ''])
  );
  const bytes = bodyBytes(result);
  let message = new Uint8Array();
  for (let index = 0; index < bytes.length;) {
    const from = index + 5;
    const length = new DataView(bytes.buffer, bytes.byteOffset).getUint32(index + 1);
    index = from + length;
    if (index > bytes.length) throw new Error('Unexpected reset tokens response.');
    const chunk = bytes.slice(from, index);
    if ((bytes[from - 5] & 0x80) === 0) {
      message = chunk;
      continue;
    }
    new TextDecoder()
      .decode(chunk)
      .split(/\r?\n/)
      .forEach((line) => {
        const colon = line.indexOf(':');
        if (colon > 0)
          trailers.set(line.slice(0, colon).trim().toLowerCase(), line.slice(colon + 1).trim());
      });
  }
  const status = trailers.get('grpc-status');
  if (!status) throw new Error('Unexpected reset tokens response.');
  let detail = trailers.get('grpc-message') ?? '';
  try {
    detail = decodeURIComponent(detail);
  } catch {
    // Not percent-encoded: show it as sent.
  }
  return { message, status, detail };
}

async function callGrok(authIndex: string, url: string, tokenId?: string): Promise<GrpcAnswer> {
  const result = await apiCallApi.request(
    { authIndex, method: 'POST', url, header: GRPC_WEB_HEADERS, data: encodeTokenRequest(tokenId) },
    { timeout: REDEEM_TIMEOUT_MS }
  );
  if (result.statusCode < 200 || result.statusCode >= 300) {
    throw createStatusError(getApiCallErrorMessage(result), result.statusCode);
  }
  return parseGrpcWeb(result);
}

/* ---------- list and redeem ---------- */

const failure = ({ status, detail }: GrpcAnswer) =>
  new Error(detail || `Grok answered with status ${status}.`);

export async function listXaiResets(file: AuthFileItem): Promise<BankedResetsListing> {
  // Reset tokens belong to a subscription; an API-billed login has none.
  if (isPaidXaiAuthFile(file)) return { resets: [], error: '' };
  const answer = await callGrok(requireAuthIndex(file), XAI_REMAINING_RESETS_URL);
  if (answer.status !== '0') throw failure(answer);
  return { resets: parseResetTokens(answer.message), error: '' };
}

/**
 * Spend one token. Grok would accept it on an untouched week, so usage is read
 * first and nothing is sent unless some is spent. A token works once, so
 * repeating an unanswered call cannot spend a second one.
 */
export async function redeemXaiReset(
  file: AuthFileItem,
  reset: BankedReset
): Promise<RedeemResult> {
  const assertConnection = guardConfigConnection();
  const authIndex = requireAuthIndex(file);
  const billing = await requestXaiBilling(
    authIndex,
    XAI_BILLING_WEEKLY_URL,
    buildXaiRequestHeaders(file)
  );
  assertConnection();
  if (billing?.usagePercent == null) {
    throw new Error('Grok did not report the current usage, so no reset was used.');
  }
  if (billing.usagePercent <= 0) return { outcome: 'nothing_to_reset', cooldownCleared: false };

  const answer = await callGrok(authIndex, XAI_REDEEM_RESET_URL, reset.id);
  const detail = answer.detail.toLowerCase();
  // 9 = failed precondition (spent or expired), 3 = invalid argument.
  const alreadyUsed =
    answer.status === '9' && detail.includes('already') && detail.includes('redeem');
  if (answer.status === '0' || alreadyUsed) {
    return {
      outcome: alreadyUsed ? 'already_redeemed' : 'reset',
      cooldownCleared: await clearHubCooldown(authIndex, assertConnection),
    };
  }
  if (answer.status === '9' || (answer.status === '3' && detail.includes('token_id'))) {
    return { outcome: 'no_credit', cooldownCleared: false };
  }
  throw failure(answer);
}
