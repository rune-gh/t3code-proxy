import { apiClient } from './client';
import { guardConfigConnection } from './configValue';

export interface AccountOrder {
  enabled: boolean;
  orders: Record<string, string[]>;
}

export async function readAccountOrder(): Promise<AccountOrder> {
  return apiClient.get<AccountOrder>('/routing/account-order');
}

export async function saveAccountOrder(
  provider: string,
  order: string[],
  previous: readonly string[]
) {
  const guard = guardConfigConnection();
  const current = await readAccountOrder();
  guard();
  if (
    !current.enabled ||
    JSON.stringify(current.orders[provider] ?? []) !== JSON.stringify(previous)
  ) {
    return { current, saved: false };
  }
  const path = '/config/routing/account-order/' + encodeURIComponent(provider);
  if (order.length) await apiClient.put(path, order);
  else await apiClient.delete(path);
  guard();
  const updated = await readAccountOrder();
  guard();
  return {
    current: updated,
    saved:
      updated.enabled && JSON.stringify(updated.orders[provider] ?? []) === JSON.stringify(order),
  };
}
