/**
 * xAI serializes billing as proto3 JSON, which omits creditUsagePercent when it
 * is zero. Right after a weekly reset a unified billing user therefore gets a
 * dated period with no percentage; that must read as 100% remaining, while
 * explicit null, malformed values and partial breakdowns stay unknown.
 */

import { beforeAll, describe, expect, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import i18n from '@/i18n';
import { XaiQuotaBody } from '@/features/quota/providers/xai/XaiQuotaBody';
import { QUOTA_CLASS_KEYS, bindQuotaClasses } from '@/features/quota/types';
import { buildXaiBillingSummary, mergeXaiBillingSummaries } from '@/utils/quota';
import type { XaiBillingConfig } from '@/types';

const classes = bindQuotaClasses(
  Object.fromEntries(QUOTA_CLASS_KEYS.map((key) => [key, key])),
  'test-host'
);

// Captured from cli-chat-proxy.grok.com/v1/billing?format=credits right after a reset.
const capturedPostReset: XaiBillingConfig = JSON.parse(
  '{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-19T08:58:52.340+00:00","end":"2026-12-26T08:58:52.340+00:00"},"isUnifiedBillingUser":true,"prepaidBalance":{"val":0},"topUpMethod":"TOP_UP_METHOD_SAVED_PAYMENT_METHOD","additionalUsageLimit":{"state":"STATE_NONE","spent":{"val":22},"resetsAt":"2027-01-01T00:00:00+00:00"},"billingPeriodStart":"2026-12-19T08:58:52.340+00:00","billingPeriodEnd":"2026-12-26T08:58:52.340+00:00"}'
);

const capturedMonthly: XaiBillingConfig = {
  monthlyLimit: { val: 0 },
  used: { val: 0 },
  onDemandCap: { val: 0 },
};

const render = (weekly: XaiBillingConfig): string =>
  renderToStaticMarkup(
    createElement(XaiQuotaBody, {
      quota: {
        status: 'success',
        billing: mergeXaiBillingSummaries(
          buildXaiBillingSummary(weekly),
          buildXaiBillingSummary(capturedMonthly)
        ),
      },
      classes,
    })
  );

beforeAll(async () => {
  await i18n.changeLanguage('en');
});

describe('xAI omitted zero usage', () => {
  test('reads the captured post-reset payload as 0% used and 100% remaining', () => {
    const summary = buildXaiBillingSummary(capturedPostReset);
    expect(summary?.usagePercent).toBe(0);
    expect(summary?.periodType).toBe('weekly');
    expect(summary?.periodHours).toBe(168);
    expect(summary?.resetAtMs).toBe(Date.parse('2026-12-26T08:58:52.340Z'));

    const markup = render(capturedPostReset);
    expect(markup).toContain('class="quotaPercent">100%</span>');
    expect(markup).not.toContain('Usage unavailable from xAI');
  });

  test.each([
    ['explicit null', { creditUsagePercent: null }],
    ['snake-case null', { credit_usage_percent: null }],
    ['malformed', { creditUsagePercent: 'not-a-number' }],
  ] as const)('keeps %s usage unknown', (_name, extra) => {
    const config = { ...capturedPostReset, ...extra };
    expect(buildXaiBillingSummary(config)?.usagePercent).toBeNull();
    expect(render(config)).toContain('Usage unavailable from xAI');
  });

  test('keeps usage unknown when only a partial product breakdown is present', () => {
    const config = {
      ...capturedPostReset,
      productUsage: [{ product: 'GrokBuild', usagePercent: 14 }],
    };
    expect(buildXaiBillingSummary(config)?.usagePercent).toBeNull();
  });

  test('keeps usage unknown for non-unified billing users', () => {
    const config = { ...capturedPostReset };
    delete config.isUnifiedBillingUser;
    expect(buildXaiBillingSummary(config)?.usagePercent).toBeNull();
    expect(
      buildXaiBillingSummary({ ...capturedPostReset, isUnifiedBillingUser: false })?.usagePercent
    ).toBeNull();
  });

  test('keeps usage unknown when the period is unspecified or undated', () => {
    expect(
      buildXaiBillingSummary({
        ...capturedPostReset,
        currentPeriod: { ...capturedPostReset.currentPeriod, type: 'USAGE_PERIOD_TYPE_UNSPECIFIED' },
      })?.usagePercent
    ).toBeNull();
    expect(
      buildXaiBillingSummary({
        isUnifiedBillingUser: true,
        currentPeriod: { type: 'USAGE_PERIOD_TYPE_WEEKLY' },
      })?.usagePercent
    ).toBeNull();
  });
});
