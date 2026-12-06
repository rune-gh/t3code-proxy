import { useState } from 'react';
import { apiClient } from '@/services/api/client';

/** Reports whether the request it was issued for may still write state. */
export type IsCurrentRequest = () => boolean;

/**
 * Creates a gate for one kind of request. Each `begin()` starts a new request and returns
 * `isCurrent()`, which stays true only while no later request has begun and the connection
 * revision is unchanged. Check it after every await so a slow, older response or a response
 * from a previous hub connection cannot overwrite newer state.
 */
export function createLatestRequestGate(
  getRevision: () => number = () => apiClient.getConnectionRevision()
): () => IsCurrentRequest {
  let latest = 0;
  return () => {
    const id = ++latest;
    const revision = getRevision();
    return () => id === latest && revision === getRevision();
  };
}

/** Component-scoped `createLatestRequestGate()`; the returned `begin` is stable. */
export function useLatestRequest(): () => IsCurrentRequest {
  const [begin] = useState(() => createLatestRequestGate());
  return begin;
}
