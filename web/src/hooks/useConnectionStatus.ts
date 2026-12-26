import { useSyncExternalStore } from 'react';
import { hubLink } from '@/services/api/hubLink';
import { useAuthStore } from '@/stores';
import type { ConnectionStatus } from '@/types';

/**
 * The connection to show: signed in, but "disconnected" while the hub does not answer. Use the auth
 * store's own status to enable controls or load data; it does not change during a short outage.
 */
export function useConnectionStatus(): ConnectionStatus {
  const signedInStatus = useAuthStore((state) => state.connectionStatus);
  const reachable = useSyncExternalStore(
    hubLink.subscribeReachable,
    hubLink.isReachable,
    hubLink.isReachable
  );
  return reachable ? signedInStatus : 'disconnected';
}
