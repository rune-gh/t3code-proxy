/** Keep unlisted accounts in their normal relative order, after any manual choices. */
export function orderedAccounts<T extends { authIndex: string }>(
  rows: T[],
  order: readonly string[]
) {
  if (!order.length) return rows;
  const ranks = new Map(order.map((id, index) => [id, index]));
  return [...rows].sort(
    (a, b) => (ranks.get(a.authIndex) ?? order.length) - (ranks.get(b.authIndex) ?? order.length)
  );
}

export function moveAccount(rows: readonly { authIndex: string }[], from: string, to: string) {
  const ids = rows.map((row) => row.authIndex);
  const start = ids.indexOf(from);
  const end = ids.indexOf(to);
  if (start < 0 || end < 0 || start === end) return null;
  ids.splice(start, 1);
  ids.splice(end, 0, from);
  return ids;
}
