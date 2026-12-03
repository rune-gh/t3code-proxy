import { useTranslation } from 'react-i18next';
import type { AuthFileItem } from '@/types';
import { resolveQuotaErrorMessage } from '@/utils/quota';
import type { QuotaProviderType } from '@/features/authFiles/constants';
import { useAccountQuota } from '@/features/authFiles/hooks/useAccountQuota';
import { Button } from '@/components/ui/Button';
import { IconRefreshCw } from '@/components/ui/icons';
import { StableLabel } from '@/components/ui/StableLabel';
import { bindQuotaClasses } from '@/features/quota/types';
import styles from './AuthFileQuota.module.scss';

/** Bind the Accounts host's styles to the quota rendering contract. */
const compactQuotaClasses = bindQuotaClasses(styles, 'AuthFileQuota.module.scss');

export type AuthFileQuotaSectionProps = {
  file: AuthFileItem;
  quotaType: QuotaProviderType;
  disableControls: boolean;
};

/** Full quota body for an expanded account row, with refresh and (Codex) reset actions. */
export function AuthFileQuotaSection(props: AuthFileQuotaSectionProps) {
  const { file, quotaType, disableControls } = props;
  const { t } = useTranslation();
  const {
    adapter,
    quota,
    quotaStatus,
    retainedClaudeUsage,
    resettingQuota,
    canRefreshQuota,
    refreshQuotaForFile,
    resetQuotaForFile,
  } = useAccountQuota(file, quotaType, disableControls);

  const canUseResetQuota = canRefreshQuota && quotaStatus !== 'loading';
  const showResetQuotaAction = quota !== undefined && Boolean(adapter.canResetQuota?.(quota));
  const resetQuotaAction =
    adapter.resetQuota && showResetQuotaAction ? (
      <Button
        type="button"
        variant="secondary"
        size="sm"
        onClick={() => resetQuotaForFile()}
        disabled={!canUseResetQuota}
        loading={resettingQuota}
      >
        {t('codex_quota.reset_button')}
      </Button>
    ) : undefined;
  const quotaErrorMessage = resolveQuotaErrorMessage(
    t,
    quota?.errorStatus,
    quota?.error || t('common.unknown_error')
  );
  const showBody = quotaStatus === 'success' || retainedClaudeUsage;

  return (
    <div className={styles.quotaSection}>
      {quotaStatus === 'idle' && !retainedClaudeUsage ? (
        <p className={styles.quotaMessage}>{t('auth_files.quota_not_loaded')}</p>
      ) : null}
      {quotaStatus === 'error' ? (
        <p className={styles.quotaError}>
          {t(`${adapter.i18nPrefix}.load_failed`, { message: quotaErrorMessage })}
        </p>
      ) : null}
      {showBody && quota ? <adapter.Body quota={quota} classes={compactQuotaClasses} /> : null}
      <div className={styles.quotaCardActions}>
        <Button
          type="button"
          variant="secondary"
          size="sm"
          onClick={() => void refreshQuotaForFile()}
          disabled={!canRefreshQuota || quotaStatus === 'loading'}
          loading={quotaStatus === 'loading'}
        >
          <IconRefreshCw size={14} />
          <StableLabel
            labels={[t('auth_files.quota_load'), t('auth_files.quota_refresh_single')]}
            active={
              quotaStatus === 'idle'
                ? t('auth_files.quota_load')
                : t('auth_files.quota_refresh_single')
            }
          />
        </Button>
        {resetQuotaAction}
      </div>
    </div>
  );
}
