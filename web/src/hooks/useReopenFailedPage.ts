import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { hubLink } from '@/services/api/hubLink';

/** Someone is writing in the page, or has a dialog open. */
const isInUse = () =>
  document.querySelector('[role="dialog"], [role="alertdialog"]') !== null ||
  (document.activeElement?.matches('input, textarea, [contenteditable="true"]') ?? false);

/**
 * Opens a page again when the hub returns, if it was opened while the hub was away and so shows
 * nothing but its error. A page that got any answer, or in which something was typed, is left as
 * it is: there it could throw work away. Use the returned number as the page's React key.
 */
export function useReopenFailedPage(pathname: string): number {
  const [attempt, setAttempt] = useState(0);
  const typedRef = useRef(false);

  // Before the page's own effects, which send its first reads.
  useLayoutEffect(() => {
    typedRef.current = false;
    hubLink.pageOpened();
  }, [pathname]);

  useEffect(() => {
    const onInput = () => {
      typedRef.current = true;
    };
    document.addEventListener('input', onInput, true);
    const unsubscribe = hubLink.onReturn(() => {
      if (!hubLink.pageHasNothing() || typedRef.current || isInUse()) return;
      hubLink.pageOpened();
      setAttempt((count) => count + 1);
    });
    return () => {
      document.removeEventListener('input', onInput, true);
      unsubscribe();
    };
  }, []);

  return attempt;
}
