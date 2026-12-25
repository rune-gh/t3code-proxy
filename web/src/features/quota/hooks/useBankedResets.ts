/**
 * Banked resets for every account whose provider has them, read once per
 * account when the list settles and again on demand. A failed listing marks
 * only that account; responses from an older request or connection are dropped.
 */

import { useCallback, useEffect, useRef, useState } from 'react';
import { useHubReturn } from '@/hooks/useHubReturn';
import { apiClient } from '@/services/api';
import type { BankedResetsByAccount } from '../bankedResets/model';
import { hasBankedResets, listBankedResets } from '../bankedResets/sources';
import { historyAuthIndex, type QuotaFileEntry } from '../logic';

const readable = (entries: readonly QuotaFileEntry[]) =>
  entries.filter(
    ({ type, file }) => hasBankedResets(type) && !file.disabled && historyAuthIndex(file)
  );

export function useBankedResets(entries: readonly QuotaFileEntry[], active: boolean) {
  const [byAccount, setByAccount] = useState<BankedResetsByAccount>({});
  const requestRef = useRef<Record<string, number>>({});
  const entriesRef = useRef(entries);
  const readRef = useRef<ReadonlySet<string>>(new Set());
  useEffect(() => {
    entriesRef.current = entries;
  }, [entries]);

  const load = useCallback(async (targets: readonly QuotaFileEntry[]) => {
    const revision = apiClient.getConnectionRevision();
    await Promise.all(
      targets.map(async ({ type, file }) => {
        const key = historyAuthIndex(file);
        const requestId = (requestRef.current[key] ?? 0) + 1;
        requestRef.current[key] = requestId;
        setByAccount((previous) => ({
          ...previous,
          [key]: {
            ...previous[key],
            status: 'loading',
            resets: previous[key]?.resets ?? [],
            error: '',
          },
        }));
        const listing = await listBankedResets(type, file);
        if (
          requestRef.current[key] !== requestId ||
          revision !== apiClient.getConnectionRevision()
        ) {
          return;
        }
        setByAccount((previous) => ({
          ...previous,
          [key]: { ...listing, status: listing.error ? 'error' : 'ready' },
        }));
      })
    );
  }, []);

  const signature = readable(entries)
    .map(({ file }) => historyAuthIndex(file))
    .join(',');

  // Providers settle one after another: read only the accounts that are new.
  useEffect(() => {
    if (!active) return;
    const targets = readable(entriesRef.current);
    const fresh = targets.filter(({ file }) => !readRef.current.has(historyAuthIndex(file)));
    readRef.current = new Set(targets.map(({ file }) => historyAuthIndex(file)));
    void load(fresh);
  }, [active, load, signature]);

  // A new connection must not show the old hub's resets.
  useEffect(() => {
    if (active) return;
    readRef.current = new Set();
    setByAccount({});
  }, [active]);

  const refresh = useCallback(
    (entry?: QuotaFileEntry) => load(entry ? [entry] : readable(entriesRef.current)),
    [load]
  );

  useHubReturn(() => {
    void load(
      readable(entries).filter(({ file }) => byAccount[historyAuthIndex(file)]?.status === 'error')
    );
  });

  return { byAccount, refresh };
}
