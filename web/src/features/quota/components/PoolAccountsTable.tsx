/**
 * One row per account under a pool: plan and its capacity in pool percent
 * (the heaviest plan is 100%, as on the pool headline), remaining in each
 * window with the next reset of the one routing orders by, one status line
 * under the name, and banked resets. Claude and Codex keep their fixed
 * 5-hour / weekly columns and a banked resets column; other providers get one
 * column per window they report, and an account of theirs that holds a banked
 * reset offers it on its status line. Rows arrive sorted by soonest reset (accountRows.ts).
 *
 * Each account name opens the account's full detail in a row beneath it (see
 * AccountDetail.tsx); that replaced the old per-account cards.
 */

import { Fragment, useState, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { StatusDot, type BadgeTone } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { AccountGrip } from './AccountGrip';
import { moveAccount } from '../accountOrder';
import { IconChevronDown } from '@/components/ui/icons';
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/Table';
import type { PoolAccountRow, WindowReading } from '../accountRows';
import { listsLimitsByGroup } from '../liveWindows';
import { countResets, validResets, type BankedResetsByAccount } from '../bankedResets/model';
import type { PoolProvider } from '../poolModel';
import {
  formatCapacity,
  formatDuration,
  formatMonthDay,
  formatPoolPercent,
  formatResetInstant,
} from '../poolFormat';
import { formatPlanName, formatWeight } from '../poolPrefs';
import styles from './PoolAccountsTable.module.scss';

export interface PoolWindowColumn {
  key: string;
  label: string;
  /** Group heading above a short period name, when the provider's windows split into groups. */
  group?: string;
  period?: string;
}

export interface PoolAccountsTableProps {
  provider: PoolProvider;
  /** Display name for the provider (table caption). */
  providerLabel: string;
  rows: readonly PoolAccountRow[];
  routing?: {
    manual: boolean;
    disabled: boolean;
    saving: boolean;
    onChange: (order: string[]) => void;
  };
  /** Window columns for providers other than Claude and Codex, shortest first. */
  windowColumns?: readonly PoolWindowColumn[];
  /**
   * Windows that always show their reset (other providers): the primary window, or
   * each group's longest window when the windows split into groups.
   */
  resetColumns?: readonly { key: string; label: string }[];
  now: number;
  locale: string;
  /** Banked resets per auth index, for a provider that has them. */
  banked?: BankedResetsByAccount;
  /** Auth index whose reset is being redeemed. */
  redeeming?: string | null;
  onUseReset?: (row: PoolAccountRow) => void;
  /** Accounts whose last reset got no answer: they retry it instead of using another. */
  unansweredResets?: ReadonlySet<string>;
  /** An account's full detail, shown in a row beneath it when its name is opened. */
  renderDetail?: (row: PoolAccountRow) => ReactNode;
}

/** The provider (Google) wants the account owner to verify the account before it can be used. */
const needsVerification = (error: string) => /\bVALIDATION_REQUIRED\b/.test(error);

interface AccountStatus {
  key: string;
  tone: BadgeTone;
  text: string;
  hint?: string;
}

const meterLevel = (remaining: number) =>
  remaining <= 0 ? 'empty' : remaining < 20 ? 'low' : 'ok';

function Meter({
  reading,
  label,
  locale,
  reset,
}: {
  reading: WindowReading | null;
  label: string;
  locale: string;
  /** Shows the window's reset under the meter: how long from `now`, and the time if there is room. */
  reset?: { now: number; exact: boolean; stacked?: boolean };
}) {
  const { t } = useTranslation();
  if (!reading) {
    return (
      <span className={styles.none}>
        <span aria-hidden="true">—</span>
        <span className="sr-only">{t('quota_accounts.no_reading')}</span>
      </span>
    );
  }
  const value = Math.round(reading.remaining);
  const text = t('quota_accounts.percent_left', { value: formatPoolPercent(value) });
  const meter = (
    <span
      className={styles.meter}
      data-level={meterLevel(value)}
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={value}
      aria-valuetext={text}
    >
      <span className={styles.track} aria-hidden="true">
        <span
          className={styles.fill}
          data-level={meterLevel(value)}
          style={{ width: `${value}%` }}
        />
      </span>
      <span className={styles.meterValue} aria-hidden="true">
        {formatPoolPercent(value)}
      </span>
    </span>
  );
  if (!reset || reading.resetsAt === null) return meter;
  const time = formatResetInstant(reading.resetsAt, reset.now, locale);
  const duration = formatDuration(reading.resetsAt - reset.now);
  return (
    <>
      {meter}
      <span className={styles.cellReset} title={time}>
        {reset.stacked
          ? t('quota_accounts.resets_at', { time })
          : reset.exact
            ? t('quota_accounts.resets_exact', { time, duration })
            : t('quota_accounts.resets_in', { duration })}
      </span>
      {/* A narrow column has no room for both on one line. */}
      {reset.stacked && <span className={styles.cellReset}>{duration}</span>}
    </>
  );
}

export function PoolAccountsTable({
  provider,
  providerLabel,
  rows,
  routing,
  windowColumns,
  resetColumns,
  now,
  locale,
  banked,
  redeeming,
  onUseReset,
  unansweredResets,
  renderDetail,
}: PoolAccountsTableProps) {
  const { t } = useTranslation();
  const [dragging, setDragging] = useState<string | null>(null);
  const [target, setTarget] = useState<string | null>(null);
  const cancelDrag = () => {
    setDragging(null);
    setTarget(null);
  };
  const move = (from: string, to?: string) => {
    if (!routing || routing.disabled || !to) return;
    const order = moveAccount(rows, from, to);
    if (order) routing.onChange(order);
  };
  const [open, setOpen] = useState<ReadonlySet<string>>(() => new Set());
  const toggle = (authIndex: string) =>
    setOpen((previous) => {
      const next = new Set(previous);
      if (!next.delete(authIndex)) next.add(authIndex);
      return next;
    });
  const labels = {
    fiveHour: t('quota_accounts.col_five_hour'),
    weekly: t('quota_accounts.col_weekly'),
  };
  const generic = windowColumns !== undefined;
  const showCredits = !generic && Boolean(banked);
  // Capacity in pool percent, against the heaviest enabled account (as the pool headline counts).
  const heaviest = Math.max(
    0,
    ...rows.filter((row) => !row.disabled && row.signIn !== 'required').map((row) => row.weight)
  );
  const capacityOf = (row: PoolAccountRow) => (heaviest > 0 ? (100 * row.weight) / heaviest : 100);
  // "Next" only means something when there is another account to pick instead.
  const showNext = rows.filter((row) => !row.disabled && row.signIn !== 'required').length > 1;
  // Windows that split into model groups get one heading per group over their periods. Each
  // group's reset then sits under the window it belongs to instead of in a column of its own.
  const groups: { name: string; span: number }[] = [];
  if (windowColumns?.length && windowColumns.every((column) => column.group && column.period)) {
    windowColumns.forEach((column) => {
      const last = groups[groups.length - 1];
      if (last?.name === column.group) last.span += 1;
      else groups.push({ name: column.group!, span: 1 });
    });
  }
  const grouped = groups.length > 0;
  const headRows = grouped ? 2 : undefined;
  const startsGroup = (key: string) => {
    const index = windowColumns!.findIndex((column) => column.key === key);
    return grouped && windowColumns![index - 1]?.group !== windowColumns![index]?.group;
  };
  // The window that orders accounts (each group's longest) always shows its reset. A shorter one
  // does once it is empty, because then it is what the account waits for.
  const resetKeys = new Set(generic ? resetColumns?.map((column) => column.key) : ['seven_day']);
  // Opening the row adds the others, in full, unless the details below list every limit anyway.
  const resetFor = (key: string, reading: WindowReading | null | undefined, expanded: boolean) =>
    resetKeys.has(key)
      ? { now, exact: !grouped }
      : reading?.remaining === 0 || (expanded && !listsLimitsByGroup(provider))
        ? { now, exact: !grouped, stacked: !grouped }
        : undefined;

  const columnCount = 3 + (generic ? windowColumns.length : 2) + (showCredits ? 1 : 0);

  /** Everything worth knowing about an account beyond its numbers, on one line under its name. */
  const statusesOf = (row: PoolAccountRow): AccountStatus[] => {
    const list: AccountStatus[] = [];
    const add = (key: string, tone: BadgeTone, text: string, hint?: string) =>
      list.push({ key, tone, text: t(`quota_accounts.${text}`), hint });
    if (row.disabled) add('disabled', 'neutral', 'badge_disabled');
    else if (row.signIn === 'required') add('sign-in', 'destructive', 'sign_in');
    else if (row.exhausted) add('exhausted', 'warning', 'badge_exhausted');
    else if (row.isNext && showNext)
      add(
        'next',
        'primary',
        'badge_next',
        t(routing?.manual ? 'quota_accounts.order_next_hint' : 'quota_accounts.next_hint')
      );
    if (!row.disabled && row.signIn === 'soon') add('soon', 'warning', 'sign_in_soon');
    if (row.signIn !== 'required' && row.error) {
      if (needsVerification(row.error))
        add('verify', 'destructive', 'badge_verify', t('quota_accounts.verify_hint'));
      else add('failed', 'destructive', 'badge_read_failed', row.error);
    }
    return list;
  };

  const renderCredits = (row: PoolAccountRow) => {
    const entry = banked?.[row.authIndex];
    const loading = !entry || (entry.status === 'loading' && entry.resets.length === 0);
    const resets = validResets(entry?.resets, now);
    const count = countResets(resets);
    const expiresAt = resets[0]?.expiresAt ?? null;
    // Retrying does not depend on the listing: the lost claim may have spent the last reset.
    const retry = unansweredResets?.has(row.authIndex) ?? false;
    return (
      <span className={styles.credits}>
        <span className={styles.creditInfo}>
          {loading ? (
            <span className={styles.muted}>{t('quota_accounts.credits_loading')}</span>
          ) : entry.status === 'error' ? (
            <span className={styles.muted} title={entry.error}>
              {t('quota_accounts.credits_unavailable')}
            </span>
          ) : (
            <>
              <span className={styles.creditCount}>{count}</span>
              {expiresAt !== null && (
                <span className={styles.muted}>
                  {t('quota_accounts.credit_expires', { date: formatMonthDay(expiresAt, locale) })}
                </span>
              )}
            </>
          )}
        </span>
        {(retry || count > 0) && onUseReset && (
          <Button
            variant="secondary"
            size="sm"
            disabled={row.disabled || (redeeming !== null && redeeming !== undefined)}
            loading={redeeming === row.authIndex}
            title={retry ? t('claude_reset.unknown') : undefined}
            onClick={() => onUseReset(row)}
          >
            {t(retry ? 'quota_accounts.retry_reset' : 'quota_accounts.use_reset')}
          </Button>
        )}
      </span>
    );
  };

  /** Without a column of its own, a banked reset shows only on the account that holds one. */
  const renderInlineReset = (row: PoolAccountRow) => {
    const entry = generic ? banked?.[row.authIndex] : undefined;
    // The row already says why an account that cannot be read at all has nothing to show.
    if (entry?.status === 'error' && !row.error && row.signIn !== 'required') {
      return <span title={entry.error}>{t('quota_accounts.banked_unavailable')}</span>;
    }
    const resets = validResets(entry?.resets, now);
    if (resets.length === 0) return null;
    const count = countResets(resets);
    const expiresAt = resets[0].expiresAt;
    const expiry =
      expiresAt === null
        ? undefined
        : t('quota_accounts.credit_expires', { date: formatMonthDay(expiresAt, locale) });
    return onUseReset && !row.disabled ? (
      <button
        type="button"
        className={styles.inlineReset}
        title={expiry}
        disabled={redeeming !== null && redeeming !== undefined}
        aria-busy={redeeming === row.authIndex || undefined}
        onClick={() => onUseReset(row)}
      >
        {t('quota_resets.use_reset', { count })}
      </button>
    ) : (
      <span title={expiry}>{t('quota_resets.banked', { count })}</span>
    );
  };

  return (
    <>
      {routing && (
        <div className={styles.orderBar}>
          <div>
            <strong aria-live="polite">
              {t(
                routing.saving
                  ? 'quota_accounts.order_saving'
                  : routing.manual
                    ? 'quota_accounts.order_manual'
                    : 'quota_accounts.order_default'
              )}
            </strong>
            <span>
              {t(routing.manual ? 'quota_accounts.order_active_hint' : 'quota_accounts.order_hint')}
            </span>
          </div>
          <Button
            variant="secondary"
            size="sm"
            disabled={routing.disabled || !routing.manual}
            onClick={() => routing.onChange([])}
          >
            {t('quota_accounts.order_restore')}
          </Button>
        </div>
      )}
      <div className={styles.container}>
        <Table
          className={grouped ? `${styles.table} ${styles.groupedTable}` : styles.table}
          cols={
            <>
              <col className={routing ? styles.colOrderedAccount : styles.colAccount} />
              <col className={styles.colPlan} />
              <col className={styles.colWeight} />
              {generic ? (
                windowColumns.map((column) => (
                  <col
                    key={column.key}
                    className={
                      resetKeys.has(column.key) && !grouped ? styles.colReset : styles.colWindow
                    }
                  />
                ))
              ) : (
                <>
                  <col className={styles.colWindow} />
                  <col className={styles.colReset} />
                </>
              )}
              {showCredits && <col className={styles.colCredits} />}
            </>
          }
          aria-label={t('quota_accounts.table_label', { provider: providerLabel })}
        >
          <TableHeader>
            <TableRow>
              <TableHead rowSpan={headRows}>{t('quota_accounts.col_account')}</TableHead>
              <TableHead rowSpan={headRows}>{t('quota_accounts.col_plan')}</TableHead>
              <TableHead alignRight rowSpan={headRows} title={t('quota_accounts.col_weight_hint')}>
                {t('quota_accounts.col_weight')}
              </TableHead>
              {grouped ? (
                groups.map((group) => (
                  <TableHead
                    key={group.name}
                    colSpan={group.span}
                    scope="colgroup"
                    className={styles.groupHead}
                  >
                    {group.name}
                  </TableHead>
                ))
              ) : generic ? (
                windowColumns.map((column) => (
                  <TableHead key={column.key} title={column.label}>
                    {column.label}
                  </TableHead>
                ))
              ) : (
                <>
                  <TableHead>{labels.fiveHour}</TableHead>
                  <TableHead>{labels.weekly}</TableHead>
                </>
              )}
              {showCredits && <TableHead>{t('quota_accounts.col_banked')}</TableHead>}
            </TableRow>
            {grouped && (
              <TableRow>
                {windowColumns!.map((column) => (
                  <TableHead
                    key={column.key}
                    scope="col"
                    title={column.label}
                    className={startsGroup(column.key) ? styles.periodFirst : styles.period}
                  >
                    {column.period}
                  </TableHead>
                ))}
              </TableRow>
            )}
          </TableHeader>
          <TableBody>
            {rows.map((row, index) => {
              const expanded = open.has(row.authIndex);
              const detailId = `pool-account-${provider}-${row.authIndex}`;
              const statuses = statusesOf(row);
              const inlineReset = renderInlineReset(row);
              return (
                <Fragment key={row.authIndex}>
                  <TableRow
                    onDragOver={(event) => {
                      if (!dragging || routing?.disabled) return;
                      event.preventDefault();
                      event.dataTransfer.dropEffect = 'move';
                      setTarget(row.authIndex);
                    }}
                    onDragLeave={(event) => {
                      if (!event.currentTarget.contains(event.relatedTarget as Node | null))
                        setTarget(null);
                    }}
                    onDrop={(event) => {
                      if (!dragging) return;
                      event.preventDefault();
                      move(dragging, row.authIndex);
                      cancelDrag();
                    }}
                    className={
                      [
                        row.disabled ? styles.disabledRow : '',
                        expanded ? styles.openRow : '',
                        dragging === row.authIndex ? styles.dragging : '',
                        target === row.authIndex && dragging !== target
                          ? rows.findIndex((item) => item.authIndex === dragging) > index
                            ? styles.dropBefore
                            : styles.dropAfter
                          : '',
                      ]
                        .filter(Boolean)
                        .join(' ') || undefined
                    }
                  >
                    <TableCell className={styles.accountCell}>
                      <div className={styles.account}>
                        {routing && (
                          <AccountGrip
                            label={row.label}
                            position={index}
                            count={rows.length}
                            disabled={routing.disabled || rows.length < 2}
                            onStart={() => setDragging(row.authIndex)}
                            onEnd={cancelDrag}
                            onStep={(delta) => move(row.authIndex, rows[index + delta]?.authIndex)}
                          />
                        )}
                        {renderDetail ? (
                          <button
                            type="button"
                            className={styles.disclosure}
                            aria-expanded={expanded}
                            aria-controls={expanded ? detailId : undefined}
                            title={row.label}
                            onClick={() => toggle(row.authIndex)}
                          >
                            <IconChevronDown
                              size={14}
                              aria-hidden="true"
                              className={expanded ? styles.chevronOpen : styles.chevron}
                            />
                            <span className={styles.label} data-sensitive>
                              {row.label}
                            </span>
                          </button>
                        ) : (
                          <span className={styles.label} data-sensitive title={row.label}>
                            {row.label}
                          </span>
                        )}
                      </div>
                      {(statuses.length > 0 || inlineReset) && (
                        <div className={routing ? styles.statusLineOrdered : styles.statusLine}>
                          {statuses.map((status) => (
                            <span key={status.key} className={styles.status} title={status.hint}>
                              <StatusDot
                                tone={status.tone}
                                className={styles.statusMark}
                                aria-hidden="true"
                              />
                              {status.text}
                            </span>
                          ))}
                          {inlineReset}
                        </div>
                      )}
                    </TableCell>
                    <TableCell className={styles.plan}>{formatPlanName(row.plan)}</TableCell>
                    <TableCell
                      alignRight
                      className={styles.weight}
                      title={t('quota_accounts.capacity_weight', {
                        weight: formatWeight(row.weight),
                      })}
                    >
                      {row.disabled || row.signIn === 'required'
                        ? '—'
                        : formatCapacity(capacityOf(row))}
                    </TableCell>
                    {generic ? (
                      windowColumns.map((column) => (
                        <TableCell
                          key={column.key}
                          className={startsGroup(column.key) ? styles.groupStart : undefined}
                        >
                          <Meter
                            reading={row.windows[column.key] ?? null}
                            label={column.label}
                            locale={locale}
                            reset={resetFor(column.key, row.windows[column.key], expanded)}
                          />
                        </TableCell>
                      ))
                    ) : (
                      <>
                        <TableCell>
                          <Meter
                            reading={row.fiveHour}
                            label={labels.fiveHour}
                            locale={locale}
                            reset={resetFor('five_hour', row.fiveHour, expanded)}
                          />
                        </TableCell>
                        <TableCell>
                          <Meter
                            reading={row.weekly}
                            label={labels.weekly}
                            locale={locale}
                            reset={resetFor('seven_day', row.weekly, expanded)}
                          />
                        </TableCell>
                      </>
                    )}
                    {showCredits && (
                      <TableCell className={styles.creditsCell}>{renderCredits(row)}</TableCell>
                    )}
                  </TableRow>
                  {expanded && renderDetail && (
                    <tr
                      className={routing ? styles.detailRowOrdered : styles.detailRow}
                      id={detailId}
                    >
                      <td colSpan={columnCount}>{renderDetail(row)}</td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </TableBody>
        </Table>
      </div>
    </>
  );
}
