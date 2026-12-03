/**
 * Layout facts from the viewer's last visit (row counts, whether an optional
 * row was shown), so skeletons take the size the loaded page will have instead
 * of a guess. Per browser, best effort: every read has a fallback.
 */

const STORAGE_KEY = 't3code-proxy.last-layout';

type LastLayout = Record<string, number | boolean>;

const read = (): LastLayout => {
  try {
    const parsed = JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}');
    return parsed && typeof parsed === 'object' ? (parsed as LastLayout) : {};
  } catch {
    return {};
  }
};

export function recallLayoutNumber(name: string, fallback: number): number {
  const value = read()[name];
  return typeof value === 'number' && Number.isFinite(value) ? value : fallback;
}

export function recallLayoutFlag(name: string, fallback: boolean): boolean {
  const value = read()[name];
  return typeof value === 'boolean' ? value : fallback;
}

export function rememberLayout(name: string, value: number | boolean): void {
  try {
    const current = read();
    if (current[name] === value) return;
    current[name] = value;
    localStorage.setItem(STORAGE_KEY, JSON.stringify(current));
  } catch {
    // Storage is a convenience; skeletons fall back to their defaults.
  }
}
