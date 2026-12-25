import { useEffect, useEffectEvent } from 'react';
import { hubLink } from '@/services/api/hubLink';

/**
 * Runs when the hub answers again after a request got no answer. Loaders use it to repeat a read
 * that failed, and only then: `useHubReturn(() => { if (error) void load(); })`.
 */
export function useHubReturn(onReturn: () => void) {
  const run = useEffectEvent(onReturn);
  useEffect(() => hubLink.onReturn(() => run()), []);
}
