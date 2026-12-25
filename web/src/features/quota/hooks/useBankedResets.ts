/**
 * Banked resets for every account whose provider has them, read once per
 * account when the list settles and again on demand. A failed listing marks
 * only that account; responses from an older request or connection are dropped.
 */

import { useCallback, useEffect, useRef, useState } from 'react';
import { apiClient } from '@/services/api';
import type { BankedResetsByAccount, BankedResetsListing } from '../bankedResets/model';
import { hasBankedResets, listBankedResets } from '../bankedResets/sources';
import { historyAuthIndex, type QuotaFileEntry } from '../logic';

/** Listings arrive one by one, and each update draws the whole page: show them in groups. */
const SHOW_EVERY_MS = 100;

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
    if (targets.length === 0) return;
    const revision = apiClient.getConnectionRevision();
    const requests = targets.map(({ type, file }) => {
      const key = historyAuthIndex(file);
      const requestId = (requestRef.current[key] ?? 0) + 1;
      requestRef.current[key] = requestId;
      return { type, file, key, requestId };
    });
    setByAccount((previous) => ({
      ...previous,
      ...Object.fromEntries(
        requests.map(({ key }) => [
          key,
          {
            ...previous[key],
            status: 'loading' as const,
            resets: previous[key]?.resets ?? [],
            error: '',
          },
        ])
      ),
    }));

    let arrived: { key: string; requestId: number; listing: BankedResetsListing }[] = [];
    const showArrived = () => {
      const current = arrived.filter(
        ({ key, requestId }) =>
          requestRef.current[key] === requestId && revision === apiClient.getConnectionRevision()
      );
      arrived = [];
      if (current.length === 0) return;
      setByAccount((previous) => ({
        ...previous,
        ...Object.fromEntries(
          current.map(({ key, listing }) => [
            key,
            { ...listing, status: listing.error ? ('error' as const) : ('ready' as const) },
          ])
        ),
      }));
    };
    await Promise.all(
      requests.map(async ({ type, file, key, requestId }) => {
        const listing = await listBankedResets(type, file);
        if (arrived.push({ key, requestId, listing }) === 1) setTimeout(showArrived, SHOW_EVERY_MS);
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

  return { byAccount, refresh };
}
