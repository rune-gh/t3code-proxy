import { useEffect, useRef, useState } from 'react';
import { recallLayoutNumber, rememberLayout } from '@/utils/lastLayout';

/** `narrow` or `wide`, so phone and desktop layouts remember their own sizes. */
export const layoutBreakpoint = (): 'narrow' | 'wide' =>
  typeof window !== 'undefined' && window.innerWidth < 768 ? 'narrow' : 'wide';

interface RememberedSizeOptions {
  /** Measure the ref's first match for this selector instead of the ref itself. */
  selector?: string;
  dimension?: 'height' | 'width';
}

/**
 * Remembers an element's rendered size while `record` is true, and returns the
 * size remembered from the last visit (read once, on mount) as `[ref, size]`.
 * A loading placeholder sized to it keeps its place when the content arrives.
 */
export function useRememberedSize<T extends HTMLElement>(
  name: string,
  record: boolean,
  { selector, dimension = 'height' }: RememberedSizeOptions = {}
) {
  const ref = useRef<T>(null);
  const [remembered] = useState(() => recallLayoutNumber(name, 0) || undefined);

  useEffect(() => {
    const root = ref.current;
    const element = selector ? root?.querySelector(selector) : root;
    if (!record || !element || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      const size = Math.round(element.getBoundingClientRect()[dimension]);
      if (size > 0) rememberLayout(name, size);
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, [dimension, name, record, selector]);

  return [ref, remembered] as const;
}
