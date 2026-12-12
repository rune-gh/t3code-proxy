/**
 * One provider's pooled quota: a section holding the headline (or, with
 * several windows, one stats row per window), the chart with one coloured
 * line per window, the legend, then the per-account table. All numbers come
 * from the pure pool model (poolModel.ts).
 *
 * Pools are capacity-weighted by plan and read in percent of the heaviest plan
 * in the pool: with a Max 5x and a Pro account, Max 5x is 100% and Pro 20%, so
 * the pool holds 120% ("38% of 120%"); each account's share is the table's
 * Capacity column. Weights come from the hub when it serves them and the
 * editor behind the card's sliders button writes them back; on an older hub
 * they stay in this browser.
 */

import {
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type FormEvent,
  type ReactNode,
} from 'react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/Badge';
import { Button, IconButton } from '@/components/ui/Button';
import { IconSlidersHorizontal } from '@/components/ui/icons';
import { Section } from '@/components/ui/Section';
import { Skeleton } from '@/components/ui/Skeleton';
import { Stat } from '@/components/ui/Stat';
import { layoutBreakpoint, useRememberedSize } from '@/hooks/useRememberedSize';
import type { QuotaHistory } from '@/services/api';
import type { ResolvedTheme } from '@/types';
import { getAuthFileIcon, getTypeColor, getTypeLabel } from '@/features/authFiles/constants';
import { isValidPlanWeight, PLAN_WEIGHT_MAX, PLAN_WEIGHT_MIN } from '@/services/api/planWeights';
import {
  buildPoolView,
  isLivePoolProvider,
  type FutureUsage,
  type PlanWeights,
  type PoolProvider,
  type PoolView,
  type PoolWindowChoice,
} from '../poolModel';
import { formatDuration, formatMonthDay, formatResetInstant, POOL_UNITS } from '../poolFormat';
import { formatPlanName, formatWeight, planKey } from '../poolPrefs';
import { windowLabel } from '../poolWindowLabels';
import type { PlanWeightsMode } from '../hooks/usePlanWeights';
import { PoolChart, type PoolChartSeries } from './PoolChart';
import styles from './QuotaPoolCard.module.scss';

export interface QuotaPoolCardProps {
  provider: PoolProvider;
  history: QuotaHistory;
  /** Windows drawn as lines, the provider's main window first. */
  windows: readonly PoolWindowChoice[];
  /** Names the provider gives its own windows, by window key. */
  windowLabels?: Record<string, string>;
  /** Effective plan weights (plan → weight). */
  weights: PlanWeights;
  /** Hub defaults per plan; empty when the hub does not report them. */
  defaultWeights?: PlanWeights;
  /** Plans with a saved override. */
  configuredWeights?: PlanWeights;
  /** Where weights come from: the hub, this browser (older hub), or still loading. */
  weightsMode: PlanWeightsMode;
  weightsError?: string;
  /** Save edits: a weight, or null to go back to the default. Rejects on failure. */
  onSaveWeights: (changes: Record<string, number | null>) => Promise<void>;
  showAccounts: boolean;
  spanStart: number;
  spanEnd: number;
  now: number;
  burnWindowHours: number;
  futureUsage: FutureUsage;
  resolvedTheme: ResolvedTheme;
  locale: string;
  /** Number of signed-in accounts for this provider (shown before readings arrive). */
  accountCount: number;
  signInRequired?: boolean;
  /** First load: history still on its way and no live reading yet. */
  loading?: boolean;
  /** Newest recorded reading; null hides the line (live-only view). */
  lastReadAt?: number | null;
  stale?: boolean;
  /** A line under a window's figure, e.g. money spent in a window with a budget. */
  headlineHint?: (window: PoolWindowChoice) => string | undefined;
  /** Codex: banked resets over all accounts; null while unknown. */
  bankedResets?: number | null;
  /** Per-account table. */
  table?: ReactNode;
  /** Read every account's quota now; offered while the card has no reading. */
  onReadNow?: () => void;
  /** A read started from this card is running. */
  reading?: boolean;
}

/** Line colour by position: the provider colour first, then the panel's series palette. */
const seriesColor = (index: number) =>
  index === 0 ? 'var(--pool-color)' : `var(--pool-series-${Math.min(index, 4)})`;

type StatItem = { key: string; label: string; value: ReactNode };

const formatClock = (ms: number, locale: string) =>
  new Date(ms).toLocaleTimeString(locale, { hour: 'numeric', minute: '2-digit' });

export function QuotaPoolCard(props: QuotaPoolCardProps) {
  const {
    provider,
    history,
    windows,
    windowLabels,
    weights,
    defaultWeights = {},
    configuredWeights = {},
    weightsMode,
    weightsError = '',
    onSaveWeights,
    showAccounts,
    spanStart,
    spanEnd,
    now,
    burnWindowHours,
    futureUsage,
    resolvedTheme,
    locale,
    accountCount,
    loading = false,
    lastReadAt = null,
    stale = false,
    bankedResets,
    headlineHint,
    table,
    onReadNow,
    reading = false,
  } = props;
  const { t } = useTranslation();
  const [weightsOpen, setWeightsOpen] = useState(false);
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState('');
  const weightsRef = useRef<HTMLDivElement>(null);

  const lines = useMemo(() => {
    const built = windows.map((window) => ({
      window,
      view: buildPoolView(history, {
        provider,
        window,
        weights,
        now,
        spanStart,
        spanEnd,
        burnWindowHours,
        futureUsage,
      }),
    }));
    // A window no account draws on (Fable on a Pro-only pool) gets no line.
    const drawn = built.filter((line) => line.view.tracks.length > 0);
    return drawn.length > 0 ? drawn : built.slice(0, 1);
  }, [burnWindowHours, futureUsage, history, now, provider, spanEnd, spanStart, weights, windows]);

  const plans = useMemo(() => {
    const set = new Set<string>();
    history.accounts
      .filter((account) => account.provider === provider && !account.disabled && account.plan)
      .forEach((account) => set.add(planKey(account.plan as string)));
    return [...set].sort();
  }, [history.accounts, provider]);

  const units = POOL_UNITS;
  const series: PoolChartSeries[] = lines.map((line, index) => ({
    key: line.window,
    label: windowLabel(t, line.window, windowLabels),
    color: seriesColor(index),
    view: line.view,
  }));
  const primary = series[0];
  const multi = series.length > 1;

  const currentWeight = (plan: string) => weights[plan] ?? defaultWeights[plan] ?? 1;
  const openWeights = () => {
    setDraft(Object.fromEntries(plans.map((plan) => [plan, String(currentWeight(plan))])));
    setSaveError('');
    setWeightsOpen(true);
  };
  const changes: Record<string, number | null> = {};
  let draftInvalid = false;
  plans.forEach((plan) => {
    const raw = draft[plan];
    if (raw === undefined) return;
    const value = Number(raw);
    if (raw.trim() === '' || !isValidPlanWeight(value)) {
      draftInvalid = true;
      return;
    }
    if (value === currentWeight(plan)) return;
    changes[plan] =
      defaultWeights[plan] !== undefined && value === defaultWeights[plan] ? null : value;
  });
  const dirty = Object.keys(changes).length > 0;
  const overridden = plans.filter((plan) => configuredWeights[plan] !== undefined);
  const editable = weightsMode === 'hub' || weightsMode === 'local';

  const runSave = async (next: Record<string, number | null>) => {
    setSaving(true);
    setSaveError('');
    try {
      await onSaveWeights(next);
      setWeightsOpen(false);
    } catch (error: unknown) {
      setSaveError(error instanceof Error ? error.message : String(error));
    } finally {
      setSaving(false);
    }
  };
  const submitWeights = (event: FormEvent) => {
    event.preventDefault();
    if (!dirty || draftInvalid || saving) return;
    void runSave(changes);
  };

  useEffect(() => {
    if (!weightsOpen) return;
    const onPointerDown = (event: PointerEvent) => {
      if (!weightsRef.current?.contains(event.target as Node)) setWeightsOpen(false);
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setWeightsOpen(false);
    };
    document.addEventListener('pointerdown', onPointerDown);
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('pointerdown', onPointerDown);
      document.removeEventListener('keydown', onKeyDown);
    };
  }, [weightsOpen]);

  const icon = getAuthFileIcon(provider, resolvedTheme);
  // Claude and Codex colours live in the stylesheet; other providers use their brand colour.
  const poolStyle = isLivePoolProvider(provider)
    ? undefined
    : ({ '--pool-color': getTypeColor(provider, resolvedTheme).text } as CSSProperties);
  const providerLabel = getTypeLabel(t, provider);
  const notBy = t('quota_pool.not_by', { date: formatMonthDay(spanEnd, locale) });

  const hasData = series.some((line) => line.view.tracks.length > 0);
  // While loading, the panel takes the height it had last visit, so the chart,
  // legend and the table below stay put when the history arrives.
  const [panelRef, rememberedPanelHeight] = useRememberedSize<HTMLDivElement>(
    `quota-pool.${provider}.${layoutBreakpoint()}`,
    !loading && hasData
  );
  const firstEmptyValue = (view: PoolView): ReactNode =>
    view.firstEmpty ? (
      <>
        <span className={styles.label} data-sensitive title={view.firstEmpty.label}>
          {view.firstEmpty.label}
        </span>{' '}
        {view.firstEmpty.at <= now
          ? t('quota_pool.empty_now')
          : t('quota_pool.in_duration', { duration: formatDuration(view.firstEmpty.at - now) })}
      </>
    ) : (
      notBy
    );

  // The projection leans on the 7-day average further out, so show it when it differs.
  const burnValue = (view: PoolView): ReactNode => {
    const recent = units.rate(view.burnRate);
    const sustained = units.rate(view.burnEstimate.sustainedRate);
    if (sustained === recent) return recent;
    return (
      <>
        {recent}
        <span className={styles.burnAverage}>
          {t('quota_pool.burn_week_average', { rate: sustained })}
        </span>
      </>
    );
  };

  // Labels follow the main window; every line uses the same burn window.
  const limited = primary?.view.burnEstimate.confidence === 'limited';
  const statsFor = (view: PoolView): StatItem[] => {
    const hasTracks = view.tracks.length > 0;
    const collecting = !view.burnEstimate.ready && futureUsage !== 'none';
    return [
      {
        key: 'pool-empty',
        label: t(limited ? 'quota_pool.stat_pool_empty_limited' : 'quota_pool.stat_pool_empty'),
        value: !hasTracks
          ? '—'
          : collecting
            ? t('quota_pool.collecting_data')
            : view.poolEmptyAt !== null
              ? view.poolEmptyAt <= now
                ? t('quota_pool.pool_empty_now')
                : formatResetInstant(view.poolEmptyAt, now, locale)
              : notBy,
      },
      {
        key: 'first-empty',
        label: t('quota_pool.stat_first_empty'),
        // With one account the first account to run dry is the pool itself.
        value:
          view.tracks.length < 2
            ? '—'
            : collecting
              ? t('quota_pool.collecting_data')
              : firstEmptyValue(view),
      },
      {
        key: 'next-reset',
        label: t('quota_pool.stat_next_reset'),
        value: view.nextReset
          ? // A reset that restores nothing (an untouched window) shows just when it comes.
            units.signed(view.nextReset.amount) === units.signed(0)
            ? formatResetInstant(view.nextReset.at, now, locale)
            : `${units.signed(view.nextReset.amount)}, ${formatResetInstant(view.nextReset.at, now, locale)}`
          : '—',
      },
      {
        key: 'burn',
        label: t(limited ? 'quota_pool.stat_burn_limited' : 'quota_pool.stat_burn', {
          hours: Number((primary?.view.burnEstimate.windowHours ?? burnWindowHours).toFixed(1)),
        }),
        value: !hasTracks
          ? '—'
          : view.burnEstimate.ready
            ? burnValue(view)
            : t('quota_pool.collecting_data'),
      },
    ];
  };
  // The first-empty stat only means something when a line pools several accounts.
  const showFirstEmpty = series.some((line) => line.view.tracks.length > 1);
  const shownStats = (view: PoolView) =>
    statsFor(view).filter((stat) => stat.key !== 'first-empty' || showFirstEmpty);
  const banked: StatItem | null =
    bankedResets === undefined
      ? null
      : {
          key: 'banked',
          label: t('quota_pool.stat_banked'),
          value: bankedResets === null ? '—' : String(bankedResets),
        };

  const description = (
    <span className={styles.meta}>
      <span>{t('quota_pool.accounts_count', { count: accountCount })}</span>
      {/* One line: a stale badge stands in for the reading time (kept in its tooltip),
          so the header never wraps when the history arrives. */}
      {lastReadAt !== null && stale ? (
        <Badge
          tone="warning"
          title={`${t('quota_pool.last_reading', { time: formatClock(lastReadAt, locale) })}. ${t('quota_pool.stale_hint')}`}
        >
          {t('quota_pool.stale', { duration: formatDuration(now - lastReadAt) })}
        </Badge>
      ) : lastReadAt !== null ? (
        <span className={styles.metaText}>
          {t('quota_pool.last_reading', { time: formatClock(lastReadAt, locale) })}
        </span>
      ) : null}
    </span>
  );

  let summary: ReactNode = null;
  if (loading) {
    summary = (
      <div className={styles.stats}>
        <Stat
          size="lg"
          className={styles.headline}
          label={t('quota_pool.headline_label', { window: primary?.label ?? '' })}
          value={<Skeleton width={96} height={32} />}
        />
      </div>
    );
  } else if (hasData && primary && !multi) {
    summary = (
      <div className={styles.stats}>
        <Stat
          size="lg"
          className={styles.headline}
          label={t('quota_pool.headline_label', { window: primary.label })}
          value={units.value(primary.view.current)}
          unit={
            // One account: "38%" says it all; "of 100%" adds nothing.
            primary.view.tracks.length === 1
              ? undefined
              : t('quota_pool.of_max', { max: units.value(primary.view.max) })
          }
          hint={headlineHint?.(primary.key)}
        />
        <div className={styles.statRow}>
          {[...shownStats(primary.view), ...(banked ? [banked] : [])].map((stat) => (
            <Stat key={stat.key} label={stat.label} value={stat.value} className={styles.stat} />
          ))}
        </div>
      </div>
    );
  } else if (hasData && primary) {
    summary = (
      <div className={styles.seriesTableWrap}>
        <table className={styles.seriesTable}>
          <thead>
            <tr>
              <th scope="col">{t('quota_pool.series_window')}</th>
              <th scope="col">{t('quota_pool.series_left')}</th>
              {shownStats(primary.view).map((stat) => (
                <th key={stat.key} scope="col">
                  {stat.label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {series.map((line) => {
              const hint = headlineHint?.(line.key);
              return (
                <tr key={line.key} style={{ '--series-color': line.color } as CSSProperties}>
                  <th scope="row">
                    <span className={styles.seriesName}>
                      <span className={styles.seriesSwatch} aria-hidden="true" />
                      {line.label}
                    </span>
                  </th>
                  <td>
                    <span className={styles.seriesValue}>{units.value(line.view.current)}</span>
                    {line.view.tracks.length > 1 && (
                      <span className={styles.seriesMax}>
                        {t('quota_pool.of_max', { max: units.value(line.view.max) })}
                      </span>
                    )}
                    {hint && <span className={styles.seriesHint}>{hint}</span>}
                  </td>
                  {shownStats(line.view).map((stat) => (
                    <td key={stat.key}>{stat.value}</td>
                  ))}
                </tr>
              );
            })}
          </tbody>
        </table>
        {banked && (
          <div className={styles.statRow}>
            <Stat label={banked.label} value={banked.value} className={styles.stat} />
          </div>
        )}
      </div>
    );
  }

  return (
    <Section
      className={styles.pool}
      title={
        <span className={styles.title}>
          {icon && <img src={icon} alt="" className={styles.icon} />}
          {providerLabel}
        </span>
      }
      description={description}
      actions={
        <div className={styles.headControls}>
          <div className={styles.weightsAnchor} ref={weightsRef}>
            <IconButton
              size="sm"
              aria-label={t('quota_pool.plan_weights_for', { provider: providerLabel })}
              title={t('quota_pool.plan_weights')}
              aria-expanded={weightsOpen}
              aria-haspopup="dialog"
              icon={<IconSlidersHorizontal size={16} />}
              onClick={() => (weightsOpen ? setWeightsOpen(false) : openWeights())}
            />
            {weightsOpen && (
              <form
                className={styles.weightsPopover}
                role="dialog"
                aria-label={t('quota_pool.plan_weights_for', { provider: providerLabel })}
                onSubmit={submitWeights}
              >
                <div className={styles.weightsTitle}>{t('quota_pool.plan_weights')}</div>
                <p className={styles.weightsHint}>
                  {t('quota_pool.plan_weights_hint')}{' '}
                  {weightsMode === 'local'
                    ? t('quota_pool.plan_weights_local')
                    : t('quota_pool.plan_weights_hub')}
                </p>
                {weightsMode === 'error' && (
                  <p className={styles.weightsError} role="alert">
                    {t('quota_pool.plan_weights_load_failed', { message: weightsError })}
                  </p>
                )}
                {weightsMode === 'loading' && (
                  <p className={styles.weightsHint}>{t('quota_pool.plan_weights_loading')}</p>
                )}
                {plans.length === 0 ? (
                  <p className={styles.weightsHint}>{t('quota_pool.plan_weights_empty')}</p>
                ) : (
                  plans.map((plan) => {
                    const fallback = defaultWeights[plan];
                    const inputId = `pool-weight-${provider}-${plan}`;
                    const raw = draft[plan] ?? String(currentWeight(plan));
                    const invalid = raw.trim() === '' || !isValidPlanWeight(Number(raw));
                    return (
                      <div key={plan} className={styles.weightRow}>
                        <label htmlFor={inputId} className={styles.weightPlan}>
                          <span>{formatPlanName(plan)}</span>
                          {fallback !== undefined && (
                            <span className={styles.weightDefault}>
                              {t('quota_pool.plan_weight_default', {
                                weight: formatWeight(fallback),
                              })}
                            </span>
                          )}
                        </label>
                        <span className={styles.weightInputWrap}>
                          <input
                            id={inputId}
                            type="number"
                            inputMode="decimal"
                            min={PLAN_WEIGHT_MIN}
                            max={PLAN_WEIGHT_MAX}
                            step="any"
                            className={`input ${styles.weightInput}`}
                            value={raw}
                            disabled={!editable || saving}
                            aria-invalid={invalid || undefined}
                            onChange={(event) =>
                              setDraft((previous) => ({ ...previous, [plan]: event.target.value }))
                            }
                          />
                          <span aria-hidden="true">×</span>
                        </span>
                      </div>
                    );
                  })
                )}
                {draftInvalid && (
                  <p className={styles.weightsError} role="alert">
                    {t('quota_pool.plan_weights_invalid', {
                      min: PLAN_WEIGHT_MIN,
                      max: PLAN_WEIGHT_MAX,
                    })}
                  </p>
                )}
                {saveError && (
                  <p className={styles.weightsError} role="alert">
                    {t('quota_pool.plan_weights_save_failed', { message: saveError })}
                  </p>
                )}
                {editable && plans.length > 0 && (
                  <div className={styles.weightsActions}>
                    {overridden.length > 0 && (
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={saving}
                        onClick={() =>
                          void runSave(Object.fromEntries(overridden.map((plan) => [plan, null])))
                        }
                      >
                        {weightsMode === 'hub'
                          ? t('quota_pool.plan_weights_reset_defaults')
                          : t('quota_pool.plan_weights_reset')}
                      </Button>
                    )}
                    <Button
                      type="submit"
                      variant="primary"
                      size="sm"
                      disabled={!dirty || draftInvalid}
                      loading={saving}
                    >
                      {t('quota_pool.plan_weights_save')}
                    </Button>
                  </div>
                )}
              </form>
            )}
          </div>
        </div>
      }
    >
      <div
        ref={panelRef}
        className={styles.panel}
        data-provider={provider}
        style={
          loading && rememberedPanelHeight
            ? { ...poolStyle, height: rememberedPanelHeight }
            : poolStyle
        }
        role="group"
        aria-label={t('quota_pool.card_label', { provider: providerLabel })}
      >
        {/* Nothing read yet: the empty-state panel alone, no row of dashes. */}
        {summary}

        {loading ? (
          <Skeleton
            className={rememberedPanelHeight ? styles.fillSkeleton : undefined}
            height={rememberedPanelHeight ? undefined : 280}
            rounded={6}
          />
        ) : !hasData ? (
          <div className={styles.noData}>
            <span>
              {props.signInRequired
                ? t('quota_accounts.pool_sign_in')
                : onReadNow
                  ? t('quota_pool.no_reading')
                  : t('quota_pool.no_samples')}
            </span>
            {onReadNow && (
              <Button variant="secondary" size="sm" loading={reading} onClick={onReadNow}>
                {t('quota_pool.read_now')}
              </Button>
            )}
          </div>
        ) : (
          <PoolChart
            series={series}
            showAccounts={showAccounts}
            spanStart={spanStart}
            spanEnd={spanEnd}
            now={now}
            locale={locale}
            units={units}
          />
        )}

        {hasData && !loading && (
          <ul className={styles.legend} aria-label={t('quota_pool.legend_label')}>
            <li className={styles.legendItem}>
              <span className={styles.swatchSolid} aria-hidden="true" />
              {t('quota_pool.legend_recorded')}
            </li>
            <li className={styles.legendItem}>
              <span className={styles.swatchDashed} aria-hidden="true" />
              {t('quota_pool.legend_projected')}
            </li>
            {showAccounts && (
              <li className={styles.legendItem}>
                <span className={styles.swatchThin} aria-hidden="true" />
                {t('quota_pool.legend_accounts')}
              </li>
            )}
          </ul>
        )}
      </div>

      {table}
    </Section>
  );
}
