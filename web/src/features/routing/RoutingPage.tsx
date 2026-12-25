/**
 * Routing: strategy, session affinity, retries, and CPA's priority tiers as one arrangement.
 *
 * Every move, weight and setting is a local draft until it is saved as one plan. Saving writes
 * credentials one by one, then the configuration once, and always reloads the board afterwards
 * so it shows what actually landed, including after a partial failure.
 */

import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import { useTranslation } from 'react-i18next';
import { AutocompleteInput } from '@/components/ui/AutocompleteInput';
import { Badge } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { EmptyState } from '@/components/ui/EmptyState';
import { PageHeader } from '@/components/ui/PageHeader';
import { Section } from '@/components/ui/Section';
import { Skeleton } from '@/components/ui/Skeleton';
import { useHubReturn } from '@/hooks/useHubReturn';
import { useUnsavedChangesGuard } from '@/hooks/useUnsavedChangesGuard';
import {
  RoutingConflictError,
  buildRoutingBoard,
  routingApi,
  type RoutingApplyResult,
} from '@/services/api/routing';
import { useAuthStore, useConfigStore, useNotificationStore, useThemeStore } from '@/stores';
import type { ResolvedTheme } from '@/types';
import type {
  RoutingBoard,
  RoutingDraft,
  RoutingDropTarget,
  RoutingModelCatalog,
  RoutingSettings,
  RoutingTier,
} from '@/types/routing';
import { getErrorMessage } from '@/utils/helpers';
import { createSharedClock } from '@/utils/time/sharedClock';
import {
  assignPriorities,
  RoutingPriorityError,
  buildRoutingPlan,
  collectModelOptions,
  draftFromBoard,
  moveMember,
  neededChannels,
  neededCredentialModels,
  resolveRoute,
  sameRoutingMembers,
  settingsErrors,
  stepMember,
} from './logic';
import { ChangeReviewDialog } from './components/ChangeReviewDialog';
import { ResetOrderPanel } from './components/ResetOrderPanel';
import { AffinitySection, RetrySection, StrategySection } from './components/RoutingSettings';
import { strategyKey } from './format';
import { RoutingSaveBar } from './components/RoutingSaveBar';
import { usePageTransitionLayer } from '@/components/common/PageTransitionLayer';
import { TierLadder } from './components/TierLadder';
import { WeightDialog } from './components/WeightDialog';
import { useResetOrder } from './useResetOrder';
import styles from './RoutingPage.module.scss';

// Cooldown chips count down coarsely; one shared timer for the whole board.
const cooldownClock = createSharedClock({ intervalMs: 5_000 });

const EMPTY_CATALOG: RoutingModelCatalog = { channels: {}, credentials: {} };

const withoutUnread = (lists: Record<string, string[] | null>) =>
  Object.fromEntries(Object.entries(lists).filter(([, models]) => models !== null));

interface ModelProgress {
  done: number;
  total: number;
}

export function RoutingPage() {
  const { t } = useTranslation();
  const connectionStatus = useAuthStore((state) => state.connectionStatus);
  const fetchConfig = useConfigStore((state) => state.fetchConfig);
  const showNotification = useNotificationStore((state) => state.showNotification);
  const resolvedTheme: ResolvedTheme = useThemeStore((state) => state.resolvedTheme);
  const nowMs = useSyncExternalStore(
    cooldownClock.subscribe,
    cooldownClock.getSnapshot,
    cooldownClock.getSnapshot
  );
  const layoutRef = useRef<HTMLDivElement>(null);
  const pageTransitionLayer = usePageTransitionLayer();
  // A page sliding out must not leave its portalled save bar behind.
  const isCurrentLayer = pageTransitionLayer ? pageTransitionLayer.isCurrentLayer : true;

  const [board, setBoard] = useState<RoutingBoard | null>(null);
  const [draft, setDraft] = useState<RoutingDraft | null>(null);
  const [catalog, setCatalog] = useState<RoutingModelCatalog>(EMPTY_CATALOG);
  const [modelProgress, setModelProgress] = useState<ModelProgress | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [model, setModel] = useState('');
  const [reviewOpen, setReviewOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const [weightEdit, setWeightEdit] = useState<{ key: string; session: number } | null>(null);
  const [weightOpen, setWeightOpen] = useState(false);
  const [dragKey, setDragKey] = useState<string | null>(null);
  const requestRef = useRef(0);
  const catalogRef = useRef<RoutingModelCatalog>(EMPTY_CATALOG);

  const connected = connectionStatus === 'connected';

  const loadModels = useCallback((next: RoutingBoard, requestId: number) => {
    const isCurrent = () => requestId === requestRef.current;
    const known = catalogRef.current;
    const channels = neededChannels(next).filter((channel) => !(channel in known.channels));
    const credentials = neededCredentialModels(next).filter((name) => !(name in known.credentials));
    const total = channels.length + credentials.length;
    if (total === 0) {
      setModelProgress(null);
      return;
    }
    let done = 0;
    setModelProgress({ done, total });
    const record = (kind: 'channels' | 'credentials', id: string, models: string[] | null) => {
      if (!isCurrent()) return;
      done += 1;
      catalogRef.current = {
        ...catalogRef.current,
        [kind]: { ...catalogRef.current[kind], [id]: models },
      };
      setCatalog(catalogRef.current);
      setModelProgress(done >= total ? null : { done, total });
    };
    void routingApi.loadChannelModels(channels, (id, models) => record('channels', id, models));
    void routingApi.loadCredentialModels(credentials, (id, models) =>
      record('credentials', id, models)
    );
  }, []);

  const load = useCallback(
    async (keepFrom?: { board: RoutingBoard; draft: RoutingDraft }) => {
      const requestId = ++requestRef.current;
      const isCurrent = () => requestId === requestRef.current;
      if (!connected) {
        setLoading(false);
        return;
      }
      setLoading(true);
      setError(null);
      try {
        const [config, files] = await Promise.all([
          fetchConfig(true),
          routingApi.listCredentials(),
        ]);
        if (!isCurrent()) return;
        const next = buildRoutingBoard(config.raw ?? {}, files);
        setBoard(next);
        setDraft(
          keepFrom && sameRoutingMembers(keepFrom.board, next)
            ? keepFrom.draft
            : draftFromBoard(next)
        );
        loadModels(next, requestId);
      } catch (err) {
        if (!isCurrent()) return;
        setError(getErrorMessage(err));
      } finally {
        if (isCurrent()) setLoading(false);
      }
    },
    [connected, fetchConfig, loadModels]
  );

  useEffect(() => {
    void load();
    return () => {
      // Late responses from this mount must not land on a later one.
      requestRef.current += 1;
    };
  }, [load]);

  useEffect(() => {
    // A new connection is a new backend: model lists are not shared across it.
    catalogRef.current = EMPTY_CATALOG;
    setCatalog(EMPTY_CATALOG);
  }, [connectionStatus]);

  const plan = useMemo(
    () => (board && draft ? buildRoutingPlan(board, draft) : null),
    [board, draft]
  );
  const dirty = Boolean(plan && plan.changes.length > 0);
  useHubReturn(() => {
    if (error !== null) {
      if (!dirty) void load();
      return;
    }
    if (!board || modelProgress) return;
    // A model list that could not be read is recorded as null; ask for those again.
    catalogRef.current = {
      channels: withoutUnread(catalogRef.current.channels),
      credentials: withoutUnread(catalogRef.current.credentials),
    };
    loadModels(board, requestRef.current);
  });
  const invalid = draft ? Object.keys(settingsErrors(draft.settings)).length > 0 : false;
  const strategy = draft?.settings.strategy ?? null;
  const resetOrder = useResetOrder(connected && strategy === 'soonest-reset-first');

  const { allowNextNavigation } = useUnsavedChangesGuard({
    shouldBlock: dirty,
    dialog: {
      title: t('routing.unsaved_title'),
      message: t('routing.unsaved_message'),
      confirmText: t('routing.unsaved_confirm'),
      cancelText: t('routing.unsaved_cancel'),
      variant: 'danger',
    },
  });

  const members = useMemo(
    () => new Map((board?.members ?? []).map((member) => [member.key, member])),
    [board]
  );
  const priorities = useMemo(
    () => (board && draft ? assignPriorities(draft.tiers, board.members) : {}),
    [board, draft]
  );
  const selectedModel = model.trim() || null;
  const preview = useMemo(
    () => (board && draft ? resolveRoute(board, draft, catalog, selectedModel, nowMs) : null),
    [board, draft, catalog, selectedModel, nowMs]
  );
  const modelOptions = useMemo(
    () => (board ? collectModelOptions(board, catalog) : []),
    [board, catalog]
  );

  const applyTiers = useCallback(
    (tiers: RoutingTier[]) => {
      if (!board || !draft) return;
      try {
        assignPriorities(tiers, board.members);
        setDraft({ ...draft, tiers });
      } catch (err) {
        if (!(err instanceof RoutingPriorityError)) throw err;
        showNotification(t('routing.locked_priority_conflict'), 'warning');
      }
    },
    [board, draft, showNotification, t]
  );

  const handleMove = useCallback(
    (key: string, target: RoutingDropTarget) => {
      if (draft) applyTiers(moveMember(draft.tiers, key, target));
    },
    [draft, applyTiers]
  );

  const handleStep = useCallback(
    (key: string, direction: 'up' | 'down') => {
      if (draft) applyTiers(stepMember(draft.tiers, key, direction));
      // Keep keyboard focus on the moved card after it re-renders in its new tier.
      requestAnimationFrame(() => {
        const card = document.querySelector<HTMLElement>(
          `[data-member-key="${CSS.escape(key)}"] button`
        );
        card?.focus();
      });
    },
    [draft, applyTiers]
  );

  const handleEditWeights = useCallback((key: string) => {
    setWeightEdit((current) => ({ key, session: (current?.session ?? 0) + 1 }));
    setWeightOpen(true);
  }, []);

  const handleApplyWeights = useCallback((key: string, weights: (number | null)[]) => {
    setDraft((current) =>
      current ? { ...current, weights: { ...current.weights, [key]: weights } } : current
    );
  }, []);

  const handleSettings = useCallback((settings: RoutingSettings) => {
    setDraft((current) => (current ? { ...current, settings } : current));
  }, []);

  const discard = () => {
    if (board) setDraft(draftFromBoard(board));
    setSaveError(null);
  };

  const reportResult = (result: RoutingApplyResult) => {
    if (!result.failed) {
      setSaveError(null);
      showNotification(t('routing.save_success'), 'success');
      return;
    }
    if (result.failed.error instanceof RoutingConflictError) {
      setSaveError(t('routing.save_conflict'));
      return;
    }
    const failedKey = result.failed.key;
    const name =
      failedKey === 'config'
        ? t('routing.config_target')
        : (members.get(failedKey)?.name ?? failedKey);
    setSaveError(
      t('routing.save_partial', {
        name,
        message: getErrorMessage(result.failed.error, t('common.unknown_error')),
        applied: result.applied.length,
        skipped: result.notAttempted.length,
      })
    );
  };

  const save = async () => {
    if (!board || !draft || !plan || saving || invalid) return;
    setSaving(true);
    let saved = false;
    try {
      const result = await routingApi.applyPlan(board, plan);
      saved = !result.failed;
      reportResult(result);
    } catch (err) {
      setSaveError(getErrorMessage(err, t('common.unknown_error')));
    } finally {
      setSaving(false);
      setReviewOpen(false);
      if (saved) allowNextNavigation();
      // After a failure the arrangement stays: only what is still unsaved shows as a change.
      await load(saved ? undefined : { board, draft });
    }
  };

  const entryControl = (
    <div className={styles.modelPicker}>
      <AutocompleteInput
        value={model}
        onChange={setModel}
        options={modelOptions}
        placeholder={t('routing.model_placeholder')}
        wrapperClassName={styles.modelInput}
        className={styles.modelField}
        id="routing-model-preview"
      />
      {/* Always one line: progress while sources load, then the model count, so the
          tiers below never move when loading ends. */}
      <span className={styles.modelProgress} role="status">
        {modelProgress
          ? t('routing.models_loading', { done: modelProgress.done, total: modelProgress.total })
          : modelOptions.length > 0
            ? t('routing.models_count', { count: modelOptions.length })
            : '\u00a0'}
      </span>
    </div>
  );

  const renderOrder = () => {
    if (!board || !draft || !preview) return null;
    return (
      <Section
        title={t('routing.order_section')}
        description={t('routing.order_section_desc')}
        actions={
          draft.settings.strategy === 'soonest-reset-first' ? (
            <Badge tone="neutral" outline>
              {t('routing.order_weights_unused')}
            </Badge>
          ) : null
        }
      >
        <p className={styles.strategyNote} data-strategy={draft.settings.strategy}>
          {t(`routing.order_note_${strategyKey(draft.settings.strategy)}`)}
        </p>
        {board.members.length === 0 ? (
          <EmptyState title={t('routing.empty_title')} description={t('routing.empty_desc')} />
        ) : (
          <div className={styles.board}>
            <TierLadder
              members={members}
              draft={draft}
              preview={preview}
              priorities={priorities}
              model={selectedModel}
              nowMs={nowMs}
              theme={resolvedTheme}
              entryControl={entryControl}
              dragKey={dragKey}
              onDragKeyChange={setDragKey}
              onMove={handleMove}
              onStep={handleStep}
              onEditWeights={handleEditWeights}
            />
            <p className={styles.footnote}>{t('routing.footnote')}</p>
          </div>
        )}
      </Section>
    );
  };

  const renderBody = () => {
    if (loading && !board) {
      return (
        <div className={styles.skeletons} aria-busy="true" aria-label={t('routing.loading')}>
          <Skeleton height={20} width={160} />
          <Skeleton height={148} />
          <Skeleton height={20} width={160} />
          <Skeleton height={112} />
          <Skeleton height={240} />
        </div>
      );
    }
    if (error !== null && !board) {
      return (
        <div className={`error-box ${styles.inlineError}`} role="alert">
          <span>{t('routing.load_failed', { message: error || t('common.unknown_error') })}</span>
          <Button variant="secondary" size="sm" onClick={() => void load()}>
            {t('routing.retry')}
          </Button>
        </div>
      );
    }
    if (!board || !draft) return null;
    const busy = saving || !connected;
    return (
      <>
        <StrategySection
          settings={draft.settings}
          disabled={busy}
          onChange={handleSettings}
          soonestResetDetails={
            <ResetOrderPanel data={resetOrder.data} onRetry={resetOrder.reload} />
          }
        />
        <div className={styles.settingsGrid}>
          <AffinitySection settings={draft.settings} disabled={busy} onChange={handleSettings} />
          <RetrySection settings={draft.settings} disabled={busy} onChange={handleSettings} />
        </div>
        {renderOrder()}
      </>
    );
  };

  const editingMember = weightEdit ? (members.get(weightEdit.key) ?? null) : null;

  return (
    <div className={styles.page} ref={layoutRef}>
      <PageHeader
        title={t('routing.title')}
        description={t('routing.description')}
        meta={
          dirty ? (
            <Badge tone="warning" dot>
              {t('routing.unsaved_badge')}
            </Badge>
          ) : null
        }
      />

      {saveError ? (
        <div className="error-box" role="alert">
          {saveError}
        </div>
      ) : null}

      {error !== null && board ? (
        <div className={`error-box ${styles.inlineError}`} role="alert">
          <span>{t('routing.load_failed', { message: error || t('common.unknown_error') })}</span>
          <Button
            variant="secondary"
            size="sm"
            onClick={() => void load(draft ? { board, draft } : undefined)}
          >
            {t('routing.retry')}
          </Button>
        </div>
      ) : null}

      {renderBody()}

      <RoutingSaveBar
        visible={isCurrentLayer && dirty}
        count={plan?.changes.length ?? 0}
        saving={saving}
        saveDisabled={!connected || invalid}
        dragging={dragKey !== null}
        blockedMessage={invalid ? t('routing.save_blocked') : null}
        onSave={() => setReviewOpen(true)}
        onDiscard={discard}
        layoutRef={layoutRef}
      />

      {plan ? (
        <ChangeReviewDialog
          open={reviewOpen}
          changes={plan.changes}
          members={members}
          saving={saving}
          onConfirm={() => void save()}
          onClose={() => setReviewOpen(false)}
        />
      ) : null}

      {weightEdit && draft ? (
        <WeightDialog
          key={weightEdit.session}
          open={weightOpen}
          member={editingMember}
          weights={draft.weights[weightEdit.key] ?? []}
          strategy={draft.settings.strategy}
          onApply={handleApplyWeights}
          onClose={() => setWeightOpen(false)}
        />
      ) : null}
    </div>
  );
}
