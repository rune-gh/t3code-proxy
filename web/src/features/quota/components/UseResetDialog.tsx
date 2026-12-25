/**
 * Confirmation before using a banked reset. Names the account, says it cannot
 * be undone and when the reset would otherwise expire. Resets the provider
 * tells apart are offered as a choice; interchangeable ones go soonest expiry
 * first. A failure stays in the dialog in plain words; success closes it.
 */

import { useId, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Modal } from '@/components/ui/Modal';
import type { AnthropicResetGrantStatus } from '@/services/api/claudeResetGrants';
import { getTypeLabel } from '@/features/authFiles/constants';
import { countResets, type BankedReset } from '../bankedResets/model';
import type { QuotaFileEntry } from '../logic';
import { formatDuration, formatMonthDay, formatWeekdayTime } from '../poolFormat';
import styles from './UseResetDialog.module.scss';

export interface UseResetTarget {
  entry: QuotaFileEntry;
  label: string;
  /** The account's valid resets, soonest expiry first; never empty. */
  resets: BankedReset[];
  /** Claude: its grants, which have a dialog of their own. */
  claude?: AnthropicResetGrantStatus;
}

interface UseResetDialogProps {
  target: UseResetTarget | null;
  now: number;
  locale: string;
  /** False blurs the account label, matching the page's "Show emails" state. */
  showLabel: boolean;
  onClose: () => void;
  /** Resolves to null on success, or a plain error message to show. */
  onConfirm: (target: UseResetTarget, reset: BankedReset) => Promise<string | null>;
}

export function UseResetDialog({
  target,
  now,
  locale,
  showLabel,
  onClose,
  onConfirm,
}: UseResetDialogProps) {
  const { t } = useTranslation();
  const name = useId();
  const [working, setWorking] = useState(false);
  const [error, setError] = useState('');
  const [chosen, setChosen] = useState<string | null>(null);

  const resets = target?.resets ?? [];
  const reset =
    resets.find((item) => item.id === chosen) ?? resets.find((item) => !item.blocked) ?? resets[0];
  const choices = resets.length > 1 && resets.some((item) => item.label) ? resets : [];

  const close = () => {
    if (working) return;
    setError('');
    setChosen(null);
    onClose();
  };

  const confirm = async () => {
    if (!target || !reset || reset.blocked || working) return;
    setWorking(true);
    setError('');
    const message = await onConfirm(target, reset);
    setWorking(false);
    if (message) {
      setError(message);
      return;
    }
    setChosen(null);
    onClose();
  };

  const expiry = (item: BankedReset) =>
    item.expiresAt === null
      ? '—'
      : t('quota_accounts.dialog_expires_value', {
          date: `${formatMonthDay(item.expiresAt, locale)}, ${formatWeekdayTime(item.expiresAt, locale)}`,
          duration: formatDuration(item.expiresAt - now),
        });

  return (
    <Modal
      open={target !== null}
      title={t('quota_accounts.dialog_title')}
      onClose={close}
      closeDisabled={working}
      width={440}
      footer={
        <>
          <Button variant="secondary" onClick={close} disabled={working}>
            {t('common.cancel')}
          </Button>
          <Button
            variant="primary"
            onClick={() => void confirm()}
            loading={working}
            disabled={Boolean(reset?.blocked)}
          >
            {t('quota_accounts.use_reset')}
          </Button>
        </>
      }
    >
      {target && reset && (
        <div className={styles.body}>
          <dl className={styles.facts}>
            <dt>{t('quota_accounts.dialog_account')}</dt>
            <dd className={showLabel ? styles.account : `${styles.account} ${styles.blurred}`}>
              {target.label}
            </dd>
            {choices.length === 0 && (
              <>
                {reset.label && (
                  <>
                    <dt>{t('quota_accounts.dialog_reset')}</dt>
                    <dd>{reset.label}</dd>
                  </>
                )}
                <dt>{t('quota_accounts.dialog_expires')}</dt>
                <dd>{expiry(reset)}</dd>
              </>
            )}
            <dt>{t('quota_accounts.dialog_banked')}</dt>
            <dd>{t('quota_accounts.dialog_banked_value', { count: countResets(resets) })}</dd>
          </dl>
          {choices.length > 0 && (
            <fieldset className={styles.choices} disabled={working}>
              <legend>{t('quota_accounts.dialog_choose')}</legend>
              {choices.map((item) => (
                <label key={item.id} className={styles.choice}>
                  <input
                    type="radio"
                    name={name}
                    checked={item.id === reset.id}
                    disabled={Boolean(item.blocked)}
                    onChange={() => setChosen(item.id)}
                  />
                  <span>
                    {item.label || t('quota_accounts.dialog_reset')}
                    {item.count > 1 && ` × ${item.count}`}
                    <span className={styles.choiceNote}>
                      {t('quota_accounts.dialog_expires')}: {expiry(item)}
                    </span>
                    {item.blocked && (
                      <span className={styles.choiceNote}>
                        {t(`quota_accounts.dialog_blocked_${item.blocked}`)}
                      </span>
                    )}
                  </span>
                </label>
              ))}
            </fieldset>
          )}
          <p className={styles.note}>
            {reset.blocked
              ? t(`quota_accounts.dialog_blocked_${reset.blocked}`)
              : t('quota_accounts.dialog_body', { provider: getTypeLabel(t, target.entry.type) })}
          </p>
          {error && (
            <div className="error-box" role="alert">
              {error}
            </div>
          )}
        </div>
      )}
    </Modal>
  );
}
