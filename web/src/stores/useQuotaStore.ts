/**
 * Quota cache that survives route switches.
 */

import { create } from 'zustand';
import { getQuotaCacheFileName } from '@/utils/quota/identity';
import type {
  AntigravityQuotaState,
  ClaudeQuotaState,
  CodexCreditOverageEntry,
  CodexCreditOverageOperation,
  CodexQuotaState,
  DevinQuotaState,
  KimiQuotaState,
  MetaQuotaState,
  PluginQuotaState,
  XaiQuotaState,
} from '@/types';

type QuotaUpdater<T> = T | ((prev: T) => T);

/** An account's latest successful read, kept while it is read again and after a failed read. */
export interface QuotaRead {
  quota: object;
  /** When it was read. */
  at: number;
}

/** Key of `quotaReads`: a provider type and the account's cache key. */
export const quotaReadKey = (type: string, cacheKey: string): string => `${type}:${cacheKey}`;

interface QuotaStoreState {
  cacheGeneration: number;
  fileGenerations: Record<string, number>;
  antigravityQuota: Record<string, AntigravityQuotaState>;
  claudeQuota: Record<string, ClaudeQuotaState>;
  codexQuota: Record<string, CodexQuotaState>;
  /**
   * Account-level, keyed by codexCreditOverageKey(). Survives per-file invalidation
   * because removing one credential does not change the account setting.
   */
  codexCreditOverage: Record<string, CodexCreditOverageEntry>;
  /** A quota refresh must not release a pending or ambiguous mutation; auth resets it. */
  codexCreditOverageOperations: Record<string, CodexCreditOverageOperation>;
  devinQuota: Record<string, DevinQuotaState>;
  kimiQuota: Record<string, KimiQuotaState>;
  metaQuota: Record<string, MetaQuotaState>;
  pluginQuota: Record<string, PluginQuotaState>;
  xaiQuota: Record<string, XaiQuotaState>;
  quotaReads: Record<string, QuotaRead>;
  setCodexCreditOverage: (key: string, entry: CodexCreditOverageEntry | undefined) => void;
  setCodexCreditOverageOperation: (
    accountId: string,
    operation: CodexCreditOverageOperation | undefined
  ) => void;
  clearCodexCreditOverageOperations: () => void;
  setAntigravityQuota: (updater: QuotaUpdater<Record<string, AntigravityQuotaState>>) => void;
  setClaudeQuota: (updater: QuotaUpdater<Record<string, ClaudeQuotaState>>) => void;
  setCodexQuota: (updater: QuotaUpdater<Record<string, CodexQuotaState>>) => void;
  setDevinQuota: (updater: QuotaUpdater<Record<string, DevinQuotaState>>) => void;
  setKimiQuota: (updater: QuotaUpdater<Record<string, KimiQuotaState>>) => void;
  setMetaQuota: (updater: QuotaUpdater<Record<string, MetaQuotaState>>) => void;
  setPluginQuota: (updater: QuotaUpdater<Record<string, PluginQuotaState>>) => void;
  setXaiQuota: (updater: QuotaUpdater<Record<string, XaiQuotaState>>) => void;
  clearQuotaCache: (names?: string[]) => void;
}

const resolveUpdater = <T>(updater: QuotaUpdater<T>, prev: T): T => {
  if (typeof updater === 'function') {
    return (updater as (value: T) => T)(prev);
  }
  return updater;
};

/** Carry `quotaReads` along with one provider's cache: note new successes, forget removed accounts. */
function readsAfter(
  reads: Record<string, QuotaRead>,
  type: string,
  previous: Record<string, { status: string }>,
  next: Record<string, { status: string }>
): Record<string, QuotaRead> {
  let out = reads;
  const edit = () => (out === reads ? (out = { ...reads }) : out);
  Object.entries(next).forEach(([key, quota]) => {
    if (quota.status === 'success' && quota !== previous[key]) {
      edit()[quotaReadKey(type, key)] = { quota, at: Date.now() };
    }
  });
  Object.keys(previous).forEach((key) => {
    if (!(key in next)) delete edit()[quotaReadKey(type, key)];
  });
  return out;
}

export const useQuotaStore = create<QuotaStoreState>((set) => ({
  cacheGeneration: 0,
  fileGenerations: {},
  antigravityQuota: {},
  claudeQuota: {},
  codexQuota: {},
  codexCreditOverage: {},
  codexCreditOverageOperations: {},
  devinQuota: {},
  kimiQuota: {},
  metaQuota: {},
  pluginQuota: {},
  xaiQuota: {},
  quotaReads: {},
  setCodexCreditOverage: (key, entry) =>
    set((state) => {
      if (state.codexCreditOverage[key] === entry) return state;
      const codexCreditOverage = { ...state.codexCreditOverage };
      if (entry) {
        codexCreditOverage[key] = entry;
      } else {
        delete codexCreditOverage[key];
      }
      return { codexCreditOverage };
    }),
  setCodexCreditOverageOperation: (accountId, operation) =>
    set((state) => {
      const codexCreditOverageOperations = { ...state.codexCreditOverageOperations };
      if (operation) {
        codexCreditOverageOperations[accountId] = operation;
      } else {
        delete codexCreditOverageOperations[accountId];
      }
      return { codexCreditOverageOperations };
    }),
  clearCodexCreditOverageOperations: () => set({ codexCreditOverageOperations: {} }),
  setAntigravityQuota: (updater) =>
    set((state) => {
      const antigravityQuota = resolveUpdater(updater, state.antigravityQuota);
      return {
        antigravityQuota,
        quotaReads: readsAfter(
          state.quotaReads,
          'antigravity',
          state.antigravityQuota,
          antigravityQuota
        ),
      };
    }),
  setClaudeQuota: (updater) =>
    set((state) => {
      const next = resolveUpdater(updater, state.claudeQuota);
      let retained = next;
      for (const [key, quota] of Object.entries(next)) {
        const previous = state.claudeQuota[key];
        if (
          previous &&
          quota !== previous &&
          (quota.status === 'loading' || quota.status === 'error') &&
          !quota.observedAt &&
          (previous.observedAt ||
            previous.windows.length ||
            previous.extraUsage ||
            previous.dollarWindows?.length)
        ) {
          if (retained === next) retained = { ...next };
          retained[key] = {
            ...quota,
            windows: previous.windows,
            extraUsage: previous.extraUsage,
            dollarWindows: previous.dollarWindows,
            observedAt: previous.observedAt,
            planType: previous.planType,
            stale: quota.status === 'error' || previous.stale,
          };
        }
      }
      return {
        claudeQuota: retained,
        quotaReads: readsAfter(state.quotaReads, 'claude', state.claudeQuota, retained),
      };
    }),
  setCodexQuota: (updater) =>
    set((state) => {
      const codexQuota = resolveUpdater(updater, state.codexQuota);
      return {
        codexQuota,
        quotaReads: readsAfter(state.quotaReads, 'codex', state.codexQuota, codexQuota),
      };
    }),
  setDevinQuota: (updater) =>
    set((state) => {
      const devinQuota = resolveUpdater(updater, state.devinQuota);
      return {
        devinQuota,
        quotaReads: readsAfter(state.quotaReads, 'devin', state.devinQuota, devinQuota),
      };
    }),
  setKimiQuota: (updater) =>
    set((state) => {
      const kimiQuota = resolveUpdater(updater, state.kimiQuota);
      return {
        kimiQuota,
        quotaReads: readsAfter(state.quotaReads, 'kimi', state.kimiQuota, kimiQuota),
      };
    }),
  setMetaQuota: (updater) =>
    set((state) => {
      const metaQuota = resolveUpdater(updater, state.metaQuota);
      return {
        metaQuota,
        quotaReads: readsAfter(state.quotaReads, 'meta', state.metaQuota, metaQuota),
      };
    }),
  setPluginQuota: (updater) =>
    set((state) => {
      const pluginQuota = resolveUpdater(updater, state.pluginQuota);
      return {
        pluginQuota,
        quotaReads: readsAfter(state.quotaReads, 'plugin', state.pluginQuota, pluginQuota),
      };
    }),
  setXaiQuota: (updater) =>
    set((state) => {
      const xaiQuota = resolveUpdater(updater, state.xaiQuota);
      return {
        xaiQuota,
        quotaReads: readsAfter(state.quotaReads, 'xai', state.xaiQuota, xaiQuota),
      };
    }),
  clearQuotaCache: (names) =>
    set((state) => {
      if (names) {
        if (names.length === 0) return state;
        const fileGenerations = { ...state.fileGenerations };
        names.forEach((name) => {
          fileGenerations[name] = (fileGenerations[name] ?? 0) + 1;
        });
        const invalidatedNames = new Set(names);
        const omitNames = <T>(cache: Record<string, T>): Record<string, T> => {
          const keysToDelete = Object.keys(cache).filter((key) =>
            invalidatedNames.has(getQuotaCacheFileName(key))
          );
          if (keysToDelete.length === 0) return cache;
          const next = { ...cache };
          keysToDelete.forEach((key) => delete next[key]);
          return next;
        };
        const quotaReads = Object.fromEntries(
          Object.entries(state.quotaReads).filter(
            ([key]) => !invalidatedNames.has(getQuotaCacheFileName(key.slice(key.indexOf(':') + 1)))
          )
        );
        return {
          quotaReads,
          fileGenerations,
          antigravityQuota: omitNames(state.antigravityQuota),
          claudeQuota: omitNames(state.claudeQuota),
          codexQuota: omitNames(state.codexQuota),
          devinQuota: omitNames(state.devinQuota),
          kimiQuota: omitNames(state.kimiQuota),
          metaQuota: omitNames(state.metaQuota),
          pluginQuota: omitNames(state.pluginQuota),
          xaiQuota: omitNames(state.xaiQuota),
        };
      }
      return {
        cacheGeneration: state.cacheGeneration + 1,
        fileGenerations: {},
        antigravityQuota: {},
        claudeQuota: {},
        codexQuota: {},
        codexCreditOverage: {},
        devinQuota: {},
        kimiQuota: {},
        metaQuota: {},
        pluginQuota: {},
        xaiQuota: {},
        quotaReads: {},
      };
    }),
}));

export const captureQuotaCacheGeneration = (name?: string) => {
  const { cacheGeneration, fileGenerations } = useQuotaStore.getState();
  return { cacheGeneration, fileGenerations, name };
};

export const commitIfQuotaCacheCurrent = (
  generation: ReturnType<typeof captureQuotaCacheGeneration>,
  commit: () => void,
  name: string | undefined = generation.name
): boolean => {
  const current = useQuotaStore.getState();
  if (current.cacheGeneration !== generation.cacheGeneration) return false;
  // File-scoped requests survive mutations to unrelated credentials.
  if (name !== undefined) {
    if ((current.fileGenerations[name] ?? 0) !== (generation.fileGenerations[name] ?? 0)) {
      return false;
    }
  } else if (current.fileGenerations !== generation.fileGenerations) {
    return false;
  }
  commit();
  return true;
};
