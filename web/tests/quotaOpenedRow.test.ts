/**
 * An opened accounts-table row beside the row above it: no limit twice, no two values for one
 * limit, plain words for extra usage, and the last read kept while a new one runs or fails.
 */

import { beforeEach, describe, expect, mock, spyOn, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import i18n from '../src/i18n/index';
import type { WindowReading } from '../src/features/quota/accountRows';
import { quotaBesideTable } from '../src/features/quota/liveWindows';
import { windowColumns } from '../src/features/quota/poolWindowLabels';
import { QUOTA_CLASS_KEYS, bindQuotaClasses, namesPlan } from '../src/features/quota/types';
import { ClaudeExtraUsageLine } from '../src/features/quota/providers/claude/ClaudeExtraUsageLine';
import { hasUnansweredClaim } from '../src/features/quota/providers/claude/ClaudeResetGrants';
import {
  RETRY_WINDOW_MS,
  resetGrantOperations,
} from '../src/features/quota/providers/claude/resetGrantOperations';
import { quotaReadKey, useQuotaStore } from '../src/stores/useQuotaStore';
import type {
  AntigravityQuotaState,
  ClaudeExtraUsage,
  ClaudeQuotaState,
  CodexQuotaState,
} from '../src/types';

const classMap = Object.fromEntries(QUOTA_CLASS_KEYS.map((key) => [key, key]));
mock.module(
  new URL('../src/features/quota/components/AccountDetail.module.scss', import.meta.url).pathname,
  () => ({
    default: {
      ...classMap,
      inTable: 'inTable',
      error: 'error',
      note: 'note',
      tableHasIt: 'tableHasIt',
    },
  })
);
const { AccountDetail } = await import('../src/features/quota/components/AccountDetail');

const HOUR = 3_600_000;
const NOW = Date.now();
const reading = (remaining: number): WindowReading => ({
  remaining,
  resetsAt: NOW + HOUR * 30,
  readAt: NOW,
});
const claudeWindow = (id: string, usedPercent: number) => ({
  id,
  label: id,
  usedPercent,
  resetLabel: '',
  resetAtMs: NOW + HOUR * 30,
});
const file = { name: 'claude-a.json', type: 'claude', auth_index: 'a' };
const claude: ClaudeQuotaState = {
  status: 'success',
  planType: 'plan_max5',
  windows: [
    claudeWindow('five-hour', 36),
    claudeWindow('seven-day', 45),
    claudeWindow('seven-day-opus', 22),
  ],
  extraUsage: null,
  observedAt: new Date(NOW).toISOString(),
};

const open = (quota: ClaudeQuotaState) =>
  renderToStaticMarkup(
    createElement(AccountDetail, {
      entry: { type: 'claude', file },
      quota,
      canRefresh: true,
      resetting: false,
      onRefresh: () => undefined,
      onReset: () => undefined,
      recorded: {
        plan: 'Max 5x',
        windows: [
          { key: 'five_hour', label: '5-hour', reading: reading(65), inTable: true },
          { key: 'seven_day', label: 'Weekly', reading: reading(55), inTable: true },
          { key: 'seven_day_fable', label: 'Fable weekly', reading: reading(100) },
        ],
        lastReadAt: NOW,
        error: '',
        now: NOW,
        locale: 'en',
      },
    })
  );

beforeEach(() => useQuotaStore.getState().clearQuotaCache());

describe('an opened row beside the table', () => {
  test('lists a limit once, with the table’s reading rather than the live one', () => {
    const markup = open(claude);
    expect(markup).toContain('65%');
    expect(markup).not.toContain('64%');
    // The table has these two; they show here only where it scrolls sideways.
    expect(markup.match(/class="quotaRow inTable"/g)).toHaveLength(2);
    // A limit without a column stays.
    expect(markup).toContain('78%');
    expect(markup).not.toContain('Max 5x');
  });

  test('keeps limits the table has no reading for', () => {
    const left = quotaBesideTable('claude', claude, { five_hour: reading(65), seven_day: null });
    expect(left.windows.map((window) => window.id)).toEqual(['seven-day', 'seven-day-opus']);
  });

  test('grouped limits stay listed and take the table’s numbers', () => {
    const quota: AntigravityQuotaState = {
      status: 'success',
      groups: [
        {
          id: 'g',
          label: 'Gemini Models',
          buckets: [{ id: 'gemini-weekly', label: 'Weekly', remainingFraction: 0.58 }],
        },
      ],
    };
    const [group] = quotaBesideTable('antigravity', quota, {
      group_gemini_models_gemini_weekly: reading(60),
    }).groups;
    expect(group.buckets[0].remainingFraction).toBe(0.6);
  });

  test('a column names the period of a window the provider leaves unnamed', () => {
    const t = (key: string, params?: Record<string, unknown>) => i18n.t(key, params);
    const labels = windowColumns(t, [
      { key: 'weekly', periodHours: 168 },
      { key: 'window', periodHours: 5 },
    ]).map((column) => column.label);
    expect(labels).toEqual(['5-hour', 'Weekly']);
  });

  test('names the plan only when the table says it differently', () => {
    const detail = { plan: 'Prolite', windows: new Set<string>() };
    expect(namesPlan('Pro 100', detail)).toBe(true);
    expect(namesPlan('SuperGrok Heavy', { ...detail, plan: 'supergrok_heavy' })).toBe(false);
    expect(namesPlan('Plus')).toBe(true);
  });
});

describe('using a banked reset', () => {
  test('the opened row leaves it to the table, except where the table scrolls sideways', () => {
    const markup = open(claude);
    expect(markup).not.toContain('Reset limits');
    expect(markup.match(/<button[^>]*tableHasIt[^>]*>.*?<\/button>/g)).toHaveLength(1);
    expect(markup).toMatch(/<button[^>]*tableHasIt[^>]*>.*?Use reset.*?<\/button>/);
  });

  test('Codex has the same single button, in the table or in its place', () => {
    const quota = { status: 'success', windows: [], rateLimitResetCreditsAvailableCount: 1 };
    const render = (recorded?: object) =>
      renderToStaticMarkup(
        createElement(AccountDetail, {
          entry: { type: 'codex', file: { name: 'codex-a.json', type: 'codex', auth_index: 'c' } },
          quota: quota as unknown as CodexQuotaState,
          canRefresh: true,
          resetting: false,
          onRefresh: () => undefined,
          onReset: () => undefined,
          recorded: recorded as never,
        })
      );
    const row = { plan: 'Plus', windows: [], lastReadAt: NOW, error: '', now: NOW, locale: 'en' };
    expect(render(row)).toMatch(/<button[^>]*tableHasIt[^>]*>.*?Use reset.*?<\/button>/);
    // An account outside a pool table has no other button.
    expect(render()).toContain('Use reset');
    expect(render()).not.toContain('tableHasIt');
    expect(render(row)).not.toContain('Reset quota');
  });

  test('a claim is offered again only while its answer is missing and its window lasts', () => {
    const claim = { grantId: 'g', createdAt: NOW } as ReturnType<
      typeof resetGrantOperations.inspect
    >;
    const inspect = spyOn(resetGrantOperations, 'inspect');
    try {
      inspect.mockReturnValue(claim);
      expect(hasUnansweredClaim(file, NOW)).toBe(true);
      expect(inspect).toHaveBeenLastCalledWith(JSON.stringify([file.name, 'a']));
      expect(hasUnansweredClaim(file, NOW + RETRY_WINDOW_MS)).toBe(false);
      inspect.mockReturnValue({ ...claim!, code: 'reset' });
      expect(hasUnansweredClaim(file, NOW)).toBe(false);
      inspect.mockReturnValue(undefined);
      expect(hasUnansweredClaim(file, NOW)).toBe(false);
    } finally {
      inspect.mockRestore();
    }
  });
});

describe('the last read', () => {
  test('stays through a refresh and a failure, and goes with the account', () => {
    const { setClaudeQuota, setKimiQuota } = useQuotaStore.getState();
    const kimi = { status: 'success' as const, rows: [], planName: 'Allegro' };
    setKimiQuota({ 'kimi.json': kimi });
    setKimiQuota({ 'kimi.json': { status: 'loading', rows: [] } });
    setKimiQuota({ 'kimi.json': { status: 'error', rows: [], error: 'HTTP 502' } });
    const reads = () => useQuotaStore.getState().quotaReads;
    expect(reads()[quotaReadKey('kimi', 'kimi.json')].quota).toBe(kimi);
    setKimiQuota({});
    expect(reads()).toEqual({});

    setClaudeQuota({ [file.name]: claude });
    useQuotaStore.getState().clearQuotaCache([file.name]);
    expect(reads()).toEqual({});
  });

  test('a failure is told on the status line, beside the kept details', () => {
    const markup = open({ ...claude, status: 'error', stale: true, error: 'HTTP 502' });
    expect(markup).toMatch(
      /<p class="error" role="alert"[^>]*>Showing the reading from .*HTTP 502/
    );
    expect(markup).toContain('78%');
    expect(markup).not.toContain('Showing last successful check');
  });
});

describe('extra usage in plain words', () => {
  const line = (extraUsage: Partial<ClaudeExtraUsage> | null | undefined) =>
    renderToStaticMarkup(
      createElement(ClaudeExtraUsageLine, {
        classes: bindQuotaClasses(classMap, 'test-host'),
        extraUsage: extraUsage && {
          isEnabled: false,
          monthlyLimit: 0,
          usedCredits: 0,
          utilization: null,
          currency: 'USD',
          disabledReason: null,
          userDisabled: null,
          spendLimitReached: null,
          ...extraUsage,
        },
      })
    );

  test('off with nothing spent says so without figures, and keeps the raw code reachable', () => {
    const markup = line({ disabledReason: 'some_new_code' });
    expect(markup).toContain('data-state="off">Off</span><span class="sr-only">');
    expect(markup).not.toContain('$');
    expect(markup).toContain('title="Claude’s reason code: some_new_code"');
    expect(markup).toContain('<span class="sr-only"> Claude’s reason code: some_new_code</span>');
  });

  test('off still shows money already spent', () => {
    expect(line({ usedCredits: 320, monthlyLimit: 2000 })).toContain('$3.20 of $20 spent');
    expect(line({ spendLimitReached: true })).toContain('Off</span> · Spending limit reached');
  });

  test('on, at its limit, unknown and unread each say what they mean', () => {
    expect(
      line({ isEnabled: true, usedCredits: 1240, monthlyLimit: 5000, utilization: 25 })
    ).toContain('$12.40 of $50 spent · 25% used');
    expect(line({ isEnabled: true, spendLimitReached: true })).toContain('Spending limit reached.');
    expect(line({ isEnabled: null })).toContain('Claude did not say');
    expect(line(null)).toContain('Claude did not say');
    expect(line(undefined)).toContain('Not read yet.');
  });
});
