/**
 * Extra usage in an opened accounts-table row: whether use past the plan's limits can cost money,
 * and what it has cost. One line in every state, so it never moves the lines around it.
 */

import { useTranslation } from 'react-i18next';
import type { ClaudeExtraUsage } from '@/types';
import { formatMoney } from '../../poolFormat';
import type { QuotaClassMap } from '../../types';

export interface ClaudeExtraUsageLineProps {
  /** Null when Claude's answer has none; undefined before the first read. */
  extraUsage: ClaudeExtraUsage | null | undefined;
  classes: QuotaClassMap;
}

const stateOf = (extraUsage: ClaudeExtraUsageLineProps['extraUsage']) => {
  if (extraUsage === undefined) return 'unread';
  if (extraUsage === null) return 'unknown';
  if (
    extraUsage.isEnabled === false ||
    extraUsage.userDisabled === true ||
    extraUsage.disabledReason === 'user_disabled'
  ) {
    return 'off';
  }
  if (extraUsage.isEnabled !== true) return 'unknown';
  return extraUsage.spendLimitReached ? 'limit' : 'on';
};

export function ClaudeExtraUsageLine({ extraUsage, classes }: ClaudeExtraUsageLineProps) {
  const { t, i18n } = useTranslation();
  const state = stateOf(extraUsage);
  // Amounts come in minor units.
  const money = (value: number) =>
    formatMoney(value / 100, extraUsage?.currency ?? 'USD', i18n.resolvedLanguage ?? 'en');
  const spent = extraUsage?.usedCredits ?? null;
  const limit = extraUsage?.monthlyLimit ?? null;
  // Off with nothing spent and no limit has no figures worth a place.
  const figures =
    state === 'on' || state === 'limit' || Boolean(spent) || Boolean(limit)
      ? [
          limit === null
            ? spent !== null && t('claude_quota.extra_spent', { spent: money(spent) })
            : t('quota_accounts.money_spent', {
                spent: spent === null ? '—' : money(spent),
                budget: money(limit),
              }),
          Boolean(extraUsage?.utilization) &&
            t('claude_quota.usage_utilization', { percent: extraUsage!.utilization }),
        ]
          .filter(Boolean)
          .join(' · ')
      : '';
  // Claude's own code for why it is off: its meanings are undocumented, so it is quoted, not explained.
  const code =
    extraUsage?.disabledReason && extraUsage.disabledReason !== 'user_disabled'
      ? t('claude_quota.extra_code', { code: extraUsage.disabledReason })
      : undefined;

  return (
    <div className={classes.quotaRow}>
      <div className={classes.quotaRowHeader}>
        <span className={classes.quotaModel}>{t('claude_quota.extra_label')}</span>
      </div>
      <div className={classes.quotaMessage} title={code}>
        <span className={classes.claudeExtraUsageStatus} data-state={state}>
          {t(`claude_quota.extra_${state}`)}
        </span>
        {state !== 'off' && ` ${t(`claude_quota.extra_${state}_means`)}`}
        {state === 'off' && extraUsage?.spendLimitReached && (
          <> · {t('claude_quota.extra_usage_spend_limit_reached')}</>
        )}
        {code && <span className="sr-only"> {code}</span>}
      </div>
      {figures && <span className={classes.quotaAmount}>{figures}</span>}
    </div>
  );
}
