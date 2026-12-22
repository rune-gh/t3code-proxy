import { useCallback, useEffect, useRef } from 'react';

const openDialogs: object[] = [];

/**
 * Registers an open Modal or Sheet. Every open dialog listens for keys on the document, so only
 * the one on top may act: otherwise Escape in a "discard changes?" prompt also reaches the sheet
 * beneath it, which asks again and the prompt can never be dismissed.
 */
export function useDialogStack(open: boolean): () => boolean {
  const tokenRef = useRef<object | null>(null);
  useEffect(() => {
    if (!open) return;
    const token = {};
    tokenRef.current = token;
    openDialogs.push(token);
    return () => {
      openDialogs.splice(openDialogs.indexOf(token), 1);
      tokenRef.current = null;
    };
  }, [open]);
  return useCallback(
    () => tokenRef.current !== null && openDialogs[openDialogs.length - 1] === tokenRef.current,
    []
  );
}
