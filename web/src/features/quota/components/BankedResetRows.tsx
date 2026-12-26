/**
 * The banked resets an account holds, in its opened accounts-table row: one line per reset, its
 * expiry in the column every other time is in. The provider's own names are long, so they get the
 * line's full width.
 */

import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { useNow } from '@/hooks/useNow';
import { HOUR_MS } from '@/utils/time/durations';
import type { QuotaClassMap } from '../types';
import { QuotaResetLabel } from './QuotaResetLabel';

export interface BankedResetRow {
  id: string;
  /** The provider's name for it; empty when it has none. */
  label: string;
  expiresAt: number | null;
  left: number;
  /** How many uses it came with. */
  total?: number;
}

/** "Banked resets" over how many are left, beside the list. */
export function BankedResetsTitle({ count }: { count: number | null }) {
  const { t } = useTranslation();
  return (
    <>
      {t('quota_accounts.col_banked')}
      {Boolean(count) && <span> {t('quota_accounts.banked_left', { count: count! })}</span>}
    </>
  );
}

export interface BankedResetRowsProps {
  classes: QuotaClassMap;
  resets: readonly BankedResetRow[];
  /** Said in place of the list while there is none to show. */
  empty: ReactNode;
}

export function BankedResetRows({ classes, resets, empty }: BankedResetRowsProps) {
  const { t } = useTranslation();
  const now = useNow();
  const held = resets
    .filter((reset) => reset.left > 0)
    .sort((a, b) => (a.expiresAt ?? Infinity) - (b.expiresAt ?? Infinity));
  return (
    <div className={classes.codexResetCredits}>
      <div className={classes.codexResetCreditsTitle}>
        <BankedResetsTitle count={held.reduce((sum, reset) => sum + reset.left, 0)} />
      </div>
      {held.length === 0 && <div className={classes.quotaMessage}>{empty}</div>}
      {held.map((reset, index) => {
        const soon =
          reset.expiresAt !== null && reset.expiresAt > now && reset.expiresAt - now < HOUR_MS;
        return (
          <div key={reset.id} className={classes.codexResetCreditRow}>
            <span className={classes.codexResetCreditLabel}>
              {reset.label || t('codex_quota.reset_credit_number', { index: index + 1 })}
              {/* One use each needs no count: the total is beside the list. */}
              {(reset.total ?? reset.left) > 1 && (
                <span className={classes.quotaReset}>
                  {' · '}
                  {t('quota_accounts.banked_uses', {
                    left: reset.left,
                    total: reset.total ?? reset.left,
                  })}
                </span>
              )}
            </span>
            <span className={classes.codexResetCreditTime}>
              {reset.expiresAt === null ? (
                <span className={classes.quotaReset}>{t('claude_reset.expiry_unknown')}</span>
              ) : (
                <QuotaResetLabel
                  display={{ absolute: '', relative: null }}
                  classes={classes}
                  atMs={reset.expiresAt}
                  event="expires"
                  soon={soon}
                />
              )}
            </span>
          </div>
        );
      })}
    </div>
  );
}
