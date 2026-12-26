/**
 * `08-13 14:30 · in 11 days` — the absolute instant plus its countdown.
 *
 * Shared by every provider body so the two halves can never drift apart in
 * markup or spacing. The separator lives in CSS (`.quotaResetRelative::before`)
 * rather than here, so the relative half stays independently styleable.
 *
 * With `atMs` (an opened accounts-table row) it reads as the table does,
 * "resets Sun 9:00 AM · 29h 29m", in one piece.
 */

import { useTranslation } from 'react-i18next';
import { useNow } from '@/hooks/useNow';
import type { ResetDisplay } from '@/utils/quota';
import { formatDuration, formatResetInstant } from '../poolFormat';
import type { QuotaClassMap } from '../types';

export interface QuotaResetLabelProps {
  display: ResetDisplay;
  classes: QuotaClassMap;
  /** True on the row that recovers first for this credential. */
  soon?: boolean;
  /** The instant, to write it the accounts table's way. */
  atMs?: number | null;
  /** What happens then. */
  event?: 'resets' | 'expires';
  /** Beside a label that already says what happens. */
  bare?: boolean;
}

export function QuotaResetLabel({
  display,
  classes,
  soon = false,
  atMs,
  event = 'resets',
  bare = false,
}: QuotaResetLabelProps) {
  const { t, i18n } = useTranslation();
  const now = useNow();
  if (atMs != null) {
    const time = formatResetInstant(atMs, now, i18n.resolvedLanguage ?? 'en');
    return (
      <span
        className={
          soon ? `${classes.quotaReset} ${classes.quotaResetRelativeSoon}` : classes.quotaReset
        }
      >
        {atMs > now
          ? t(`quota_accounts.${bare ? 'time' : event}_exact`, {
              time,
              duration: formatDuration(atMs - now),
            })
          : bare
            ? time
            : t(`quota_accounts.${event}_past`, { time })}
      </span>
    );
  }
  return (
    <>
      <span className={classes.quotaReset}>{display.absolute}</span>
      {display.relative && (
        <span
          className={
            soon
              ? `${classes.quotaResetRelative} ${classes.quotaResetRelativeSoon}`
              : classes.quotaResetRelative
          }
        >
          {display.relative}
        </span>
      )}
    </>
  );
}
