/**
 * An account's detail, opened from its row in an accounts table: what the row has no room for, one
 * line per fact on a shared set of columns. What is left leads (the limits without a column of
 * their own), then the resets the account holds, then what can cost money, then the read itself
 * and the actions.
 *
 * - A limit the table reads is not repeated: opening the row adds its reset under its meter. Where
 *   the table scrolls sideways (phones) those limits are listed here too, from the same readings.
 * - Limits and banked resets come from what the page already has, so they are there before a live
 *   read, and the last read stays through a refresh or a failure. Only the status line changes.
 *
 * Accounts the hub records without a credential file (API keys such as Mistral) have no live read;
 * `HistoryAccountDetail` lists their recorded windows instead.
 */

import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { IconRefreshCw, IconTimer } from '@/components/ui/icons';
import { Skeleton } from '@/components/ui/Skeleton';
import { StableLabel } from '@/components/ui/StableLabel';
import { layoutBreakpoint, useRememberedSize } from '@/hooks/useRememberedSize';
import { quotaReadKey, useQuotaStore } from '@/stores/useQuotaStore';
import type { ClaudeQuotaState, CodexQuotaState } from '@/types';
import { parseIsoToMs, resolveQuotaErrorMessage } from '@/utils/quota';
import { getQuotaCacheKey, getQuotaDisplayName } from '@/utils/quota/identity';
import { resolveTimeZoneLabel } from '@/utils/time/timezone';
import type { WindowReading } from '../accountRows';
import type { BankedResetsEntry } from '../bankedResets/model';
import { listsLimitsByGroup, quotaBesideTable } from '../liveWindows';
import { isQuotaRefreshDisabled, type QuotaFileEntry } from '../logic';
import {
  formatDuration,
  formatMoney,
  formatPoolPercent,
  formatResetInstant,
  formatWeekdayTime,
} from '../poolFormat';
import { QUOTA_ADAPTERS, type QuotaCardState } from '../providers';
import { ClaudeExtraUsageLine } from '../providers/claude/ClaudeExtraUsageLine';
import { useClaudeResetGrants } from '../providers/claude/ClaudeResetGrants';
import { ClaudeResetGrantDialog } from '../providers/claude/ClaudeResetGrantDialog';
import { hasClaudeUsageData } from '../providers/claude/data';
import { CodexCreditOverageDialog } from '../providers/codex/CodexCreditOverageDialog';
import { CodexCreditOverageRow } from '../providers/codex/CodexCreditOverageRow';
import { useCodexCreditOverage } from '../providers/codex/useCodexCreditOverage';
import { bindQuotaClasses, type QuotaDetailContext } from '../types';
import { BankedResetRows, type BankedResetRow } from './BankedResetRows';
import { TABLE_LOW_THRESHOLD } from './QuotaMeter';
import detailStyles from './AccountDetail.module.scss';

/** The provider bodies, dressed for a table row rather than a card. */
const quotaClasses = bindQuotaClasses(detailStyles, 'AccountDetail.module.scss');

const NO_WINDOWS: ReadonlySet<string> = new Set();

export interface AccountDetailProps {
  entry: QuotaFileEntry;
  quota?: QuotaCardState;
  canRefresh: boolean;
  resetting: boolean;
  /** Codex only: credentials in the panel sharing this account user's credit setting. */
  creditOverageSharedCount?: number;
  onRefresh: () => void;
  onReset: () => void;
  /** The account's row in a pool table; absent in a table without windows. */
  recorded?: HistoryAccountDetailProps;
  /** The page's own listing of the account's banked resets. */
  banked?: BankedResetsEntry;
}

export function AccountDetail(props: AccountDetailProps) {
  const {
    entry,
    quota,
    canRefresh,
    resetting,
    creditOverageSharedCount = 1,
    onRefresh,
    onReset,
    recorded,
    banked,
  } = props;
  const { t, i18n } = useTranslation();
  const adapter = QUOTA_ADAPTERS[entry.type];
  const file = entry.file;
  const isClaude = entry.type === 'claude';
  const displayName = getQuotaDisplayName(file);
  const status = quota?.status ?? 'idle';
  const loading = status === 'loading';
  const lastRead = useQuotaStore(
    (state) => state.quotaReads[quotaReadKey(entry.type, getQuotaCacheKey(file))]
  );
  // A refresh, or one that fails, keeps showing the last read.
  const shown =
    status === 'success' || (isClaude && hasClaudeUsageData(quota as ClaudeQuotaState | undefined))
      ? quota
      : (lastRead?.quota as QuotaCardState | undefined);

  const claudeReset = useClaudeResetGrants(
    file,
    isClaude && status !== 'idle',
    !canRefresh || loading || resetting,
    quota,
    onRefresh
  );
  const creditOverage = useCodexCreditOverage(
    file,
    entry.type === 'codex' ? (quota as CodexQuotaState | undefined) : undefined,
    !canRefresh || loading || resetting
  );

  // The table offers it too, unless it scrolls sideways or has no such account.
  const tableHasReset = recorded ? detailStyles.tableHasIt : undefined;
  const showReset =
    status === 'success' &&
    Boolean(adapter.resetQuota) &&
    quota !== undefined &&
    Boolean(adapter.canResetQuota?.(quota));

  // The page's listing also feeds the row, so the two agree on what is banked.
  const grants = banked?.claude?.grants ?? claudeReset.listed;
  const resetRows: BankedResetRow[] = isClaude
    ? (grants ?? []).map((grant) => ({
        id: grant.id,
        label: grant.label,
        expiresAt: parseIsoToMs(grant.endsAt),
        left: grant.resetsLeft,
        total: grant.resetsTotal,
      }))
    : (banked?.resets ?? []).map(({ id, label, expiresAt, count }) => ({
        id,
        label,
        expiresAt,
        left: count,
      }));
  // Codex lists its own from the live read. Elsewhere only an account that holds one says so.
  const bankedRows =
    isClaude || (entry.type !== 'codex' && resetRows.length > 0) ? (
      <BankedResetRows
        classes={quotaClasses}
        resets={resetRows}
        empty={t(
          grants
            ? 'quota_accounts.banked_none'
            : banked?.status === 'error' || claudeReset.message
              ? 'quota_accounts.credits_unavailable'
              : banked?.status === 'loading' || (canRefresh && status !== 'idle')
                ? 'quota_accounts.credits_loading'
                : 'claude_quota.extra_unread'
        )}
      />
    ) : null;

  const nothingBanked =
    grants !== null && claudeReset.buttonLabel === 'use' && !resetRows.some(({ left }) => left > 0);

  const codexAfterPlan = creditOverage.visible ? (
    <CodexCreditOverageRow
      entry={creditOverage.entry}
      classes={quotaClasses}
      disabled={creditOverage.blocked}
      name={displayName}
      onManage={creditOverage.openDialog}
      plain
    />
  ) : undefined;

  const readings = Object.fromEntries(
    (recorded?.windows ?? []).map(({ key, reading }) => [key, reading])
  );
  const detail: QuotaDetailContext = {
    plan: recorded?.plan ?? '',
    windows: recorded
      ? new Set(Object.keys(readings).filter((key) => readings[key] !== null))
      : NO_WINDOWS,
  };
  const limits =
    recorded && !(shown && listsLimitsByGroup(entry.type)) ? <LimitRows {...recorded} /> : null;

  // Nothing read yet: hold the height this provider's details had last time.
  const [bodyRef, rememberedHeight] = useRememberedSize<HTMLDivElement>(
    `quota.detail.${entry.type}.${layoutBreakpoint()}`,
    Boolean(shown)
  );

  const errorMessage = resolveQuotaErrorMessage(
    t,
    quota?.errorStatus,
    quota?.error || t('common.unknown_error')
  );
  const problem =
    status === 'error' ? t(`${adapter.i18nPrefix}.load_failed`, { message: errorMessage }) : '';

  return (
    <div className={detailStyles.detail}>
      <div
        ref={bodyRef}
        className={detailStyles.body}
        style={shown ? undefined : { minHeight: rememberedHeight }}
      >
        {limits}
        {!isClaude && bankedRows}
        {shown ? (
          <adapter.Body
            quota={quotaBesideTable(entry.type, shown, readings)}
            classes={quotaClasses}
            detail={detail}
            afterPlan={entry.type === 'codex' ? codexAfterPlan : bankedRows}
          />
        ) : isClaude ? (
          <>
            {bankedRows}
            <ClaudeExtraUsageLine extraUsage={undefined} classes={quotaClasses} />
          </>
        ) : loading ? (
          <div className={detailStyles.loading} aria-hidden="true">
            <Skeleton height={12} width="60%" />
            <Skeleton height={12} width="45%" />
          </div>
        ) : (
          <p className={detailStyles.note}>{t('quota_accounts.detail_unread')}</p>
        )}
      </div>
      <DetailFoot
        busy={loading ? t(`${adapter.i18nPrefix}.loading`) : ''}
        problem={
          problem ||
          (recorded?.error
            ? t('quota_accounts.read_failed_message', { message: recorded.error })
            : '')
        }
        notice={claudeReset.message ? t(`claude_reset.${claudeReset.message}`) : ''}
        kept={Boolean(shown) || detail.windows.size > 0}
        readAt={recorded?.lastReadAt ?? lastRead?.at ?? null}
        locale={recorded?.locale ?? i18n.resolvedLanguage ?? 'en'}
      >
        {isClaude && status !== 'idle' && (
          <Button
            variant="secondary"
            size="sm"
            className={tableHasReset}
            disabled={claudeReset.blocked || nothingBanked}
            title={nothingBanked ? t('claude_reset.no_grants') : undefined}
            onClick={claudeReset.openDialog}
            aria-haspopup="dialog"
          >
            <span className={detailStyles.buttonInner}>
              <IconTimer size={14} aria-hidden="true" />
              {t(
                claudeReset.buttonLabel === 'retry'
                  ? 'quota_accounts.retry_reset'
                  : 'quota_accounts.use_reset'
              )}
            </span>
          </Button>
        )}
        {showReset && (
          <Button
            variant="secondary"
            size="sm"
            className={tableHasReset}
            onClick={onReset}
            disabled={!canRefresh || loading || resetting}
            loading={resetting}
          >
            <span className={detailStyles.buttonInner}>
              <IconTimer size={14} aria-hidden="true" />
              {t('quota_accounts.use_reset')}
            </span>
          </Button>
        )}
        <Button
          variant="secondary"
          size="sm"
          onClick={onRefresh}
          disabled={isQuotaRefreshDisabled(canRefresh, loading, resetting || claudeReset.busy)}
          loading={loading}
          title={t('auth_files.quota_refresh_hint')}
        >
          <span className={detailStyles.buttonInner}>
            <IconRefreshCw size={14} aria-hidden="true" />
            <StableLabel
              labels={[t('quota_pool.read_now'), t('auth_files.quota_refresh_single')]}
              active={
                status === 'idle' ? t('quota_pool.read_now') : t('auth_files.quota_refresh_single')
              }
            />
          </span>
        </Button>
      </DetailFoot>
      {entry.type === 'claude' && (
        <ClaudeResetGrantDialog
          open={claudeReset.open}
          grants={claudeReset.grants}
          selected={claudeReset.selected}
          canRedeemGrant={claudeReset.canRedeemGrant}
          onSelect={claudeReset.selectGrant}
          busy={claudeReset.busy}
          loading={claudeReset.loading}
          pendingGrantId={claudeReset.pendingGrantId}
          message={claudeReset.message}
          name={displayName}
          onConfirm={() => void claudeReset.confirm()}
          onClose={claudeReset.closeDialog}
        />
      )}
      {creditOverage.context && (
        <CodexCreditOverageDialog
          open={creditOverage.open}
          context={creditOverage.context}
          entry={creditOverage.entry}
          operation={creditOverage.operation}
          writeDisabled={creditOverage.writeDisabled}
          contextCurrent={creditOverage.contextCurrent}
          sharedCredentialCount={creditOverageSharedCount}
          selection={creditOverage.selection}
          pendingTarget={creditOverage.pendingTarget}
          feedback={creditOverage.feedback}
          onSelect={creditOverage.selectValue}
          onSave={() => void creditOverage.save()}
          onClose={creditOverage.closeDialog}
        />
      )}
    </div>
  );
}

export interface HistoryWindowLine {
  key: string;
  label: string;
  reading: WindowReading | null;
  /** The table above has a column for it, with its reset. */
  inTable?: boolean;
}

export interface HistoryAccountDetailProps {
  windows: readonly HistoryWindowLine[];
  /** The table's plan column. */
  plan?: string;
  /** Newest successful reading. */
  lastReadAt: number | null;
  error: string;
  now: number;
  locale: string;
}

/** Something the account needs from its owner, with the button that does it. */
export function DetailNotice({ text, children }: { text: string; children: ReactNode }) {
  return (
    <div className={`${detailStyles.detail} ${detailStyles.notice}`}>
      <p>{text}</p>
      {children}
    </div>
  );
}

/** Recorded windows of an account the hub reads without a credential file. */
export function HistoryAccountDetail(props: HistoryAccountDetailProps) {
  const { t } = useTranslation();
  return (
    <div className={detailStyles.detail}>
      <div className={detailStyles.body}>
        <LimitRows {...props} />
      </div>
      <DetailFoot
        busy=""
        problem={
          props.error ? t('quota_accounts.read_failed_message', { message: props.error }) : ''
        }
        kept={props.lastReadAt !== null}
        readAt={props.lastReadAt}
        locale={props.locale}
      />
    </div>
  );
}

/**
 * The account's limits, from the readings its row shows. One the row tells in full is listed only
 * where the table scrolls sideways; of a budget, which the row has no room for, just the money.
 */
function LimitRows({ windows, now, locale }: HistoryAccountDetailProps) {
  const { t } = useTranslation();
  return windows.map(({ key, label, reading, inTable }) => {
    if (!reading) return null;
    const { remaining, resetsAt, budget } = reading;
    const percent = Math.round(remaining);
    return (
      <div
        key={key}
        className={
          inTable
            ? `${detailStyles.quotaRow} ${budget ? detailStyles.budget : detailStyles.inTable}`
            : detailStyles.quotaRow
        }
      >
        <span className={detailStyles.quotaModel}>{label}</span>
        <div className={detailStyles.quotaBar} aria-hidden="true">
          <div
            className={`${detailStyles.quotaBarFill} ${
              percent < TABLE_LOW_THRESHOLD
                ? detailStyles.quotaBarFillLow
                : detailStyles.quotaBarFillHigh
            }`}
            style={{ width: `${percent}%` }}
          />
        </div>
        <span className={detailStyles.quotaPercent}>{formatPoolPercent(percent)}</span>
        {budget && (
          <span className={detailStyles.quotaAmount}>
            {t('quota_accounts.money_spent', {
              spent: formatMoney(
                (budget.amount * (100 - remaining)) / 100,
                budget.currency,
                locale
              ),
              budget: formatMoney(budget.amount, budget.currency, locale),
            })}
          </span>
        )}
        {resetsAt !== null && (
          <span className={detailStyles.quotaReset}>
            {t('quota_accounts.resets_exact', {
              time: formatResetInstant(resetsAt, now, locale),
              duration: formatDuration(resetsAt - now),
            })}
          </span>
        )}
      </div>
    );
  });
}

/**
 * How the read went, and the actions. The status has a fixed place of two lines, so reading, a
 * failure and a new time replace each other without moving anything.
 */
function DetailFoot({
  busy,
  problem,
  notice = '',
  kept,
  readAt,
  locale,
  children,
}: {
  busy: string;
  problem: string;
  /** About the banked resets rather than the read; it comes first. */
  notice?: string;
  /** Older readings are on show beside the problem. */
  kept: boolean;
  readAt: number | null;
  locale: string;
  children?: ReactNode;
}) {
  const { t } = useTranslation();
  const time = readAt === null ? '' : formatWeekdayTime(readAt, locale);
  const text =
    busy ||
    notice ||
    (problem && kept && time
      ? t('quota_accounts.detail_kept', { message: problem, time })
      : problem) ||
    (time
      ? t('quota_accounts.detail_read', { time, timezone: resolveTimeZoneLabel() })
      : t('quota_accounts.detail_never_read'));
  const failed = !busy && Boolean(notice || problem);
  return (
    <div className={detailStyles.foot}>
      <p
        className={failed ? detailStyles.error : detailStyles.note}
        role={failed ? 'alert' : 'status'}
        aria-busy={Boolean(busy) || undefined}
        title={text}
      >
        {text}
      </p>
      {children && <div className={detailStyles.actions}>{children}</div>}
    </div>
  );
}
