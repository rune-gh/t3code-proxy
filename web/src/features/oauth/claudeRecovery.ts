/** A pasted redirect must belong to the currently displayed attempt. */
export function claudeCallbackMatches(input: string, state?: string): boolean {
  if (!state) return false;
  try {
    const values = new URL(input).searchParams.getAll('state');
    return values.length === 1 && values[0] === state;
  } catch {
    return false;
  }
}
