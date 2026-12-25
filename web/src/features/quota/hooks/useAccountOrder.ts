import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useHubReturn } from '@/hooks/useHubReturn';
import { apiClient } from '@/services/api/client';
import { readAccountOrder, saveAccountOrder, type AccountOrder } from '@/services/api/accountOrder';
import { useNotificationStore } from '@/stores';

type Orders = Record<string, string[]>;

export function useAccountOrder(active: boolean, generation: number) {
  const { t } = useTranslation();
  const notify = useNotificationStore((s) => s.showNotification);
  const [state, setState] = useState<{ data: AccountOrder; generation: number }>();
  // Orders the user chose that the hub has not confirmed yet. They show at once, so a dropped row
  // stays where it was dropped, and give way to the hub's answer when their write settles.
  const [chosen, setChosen] = useState<{ orders: Orders; generation: number }>();
  const [pending, setPending] = useState<{ provider: string; generation: number } | null>(null);
  const saving = pending?.generation === generation ? pending.provider : null;
  const serial = useRef(0);
  const writing = useRef(false);
  const failed = useRef(false);
  const queue = useRef(new Map<string, string[]>());
  const data = active && state?.generation === generation ? state.data : undefined;

  const load = useCallback(async () => {
    if (!active || writing.current) return;
    const request = ++serial.current;
    const revision = apiClient.getConnectionRevision();
    try {
      const result = await readAccountOrder();
      if (request === serial.current && revision === apiClient.getConnectionRevision()) {
        failed.current = false;
        setState({ data: result, generation });
      }
    } catch {
      // Older hubs do not offer this control. Never simulate a local priority.
      if (request !== serial.current) return;
      failed.current = true;
      setState(undefined);
    }
  }, [active, generation]);

  useEffect(() => {
    const queued = queue.current;
    void load();
    window.addEventListener('focus', load);
    return () => {
      serial.current += 1;
      writing.current = false;
      queued.clear();
      setChosen(undefined);
      window.removeEventListener('focus', load);
    };
  }, [load]);

  useHubReturn(() => {
    if (failed.current) void load();
  });

  const settle = (provider: string) =>
    setChosen((current) => {
      if (!current || queue.current.has(provider)) return current;
      const orders = { ...current.orders };
      delete orders[provider];
      return { ...current, orders };
    });

  const save = async (provider: string, order: string[]) => {
    if (!data?.enabled) return;
    // Moves made while a write is under way collapse into one follow-up write per provider.
    queue.current.set(provider, order);
    setChosen((current) => ({
      orders: {
        ...(current?.generation === generation ? current.orders : {}),
        [provider]: order,
      },
      generation,
    }));
    if (writing.current) return;

    const request = ++serial.current;
    writing.current = true;
    let confirmed = data.orders;
    let recheck = false;
    try {
      while (queue.current.size > 0) {
        const [nextProvider, nextOrder] = [...queue.current][0];
        queue.current.delete(nextProvider);
        setPending({ provider: nextProvider, generation });
        const { current, saved } = await saveAccountOrder(
          nextProvider,
          nextOrder,
          confirmed[nextProvider] ?? []
        );
        if (request !== serial.current) return;
        confirmed = current.orders;
        setState({ data: current, generation });
        if (!saved) {
          queue.current.delete(nextProvider);
          notify(t('quota_accounts.order_conflict'), 'warning');
        }
        settle(nextProvider);
      }
    } catch {
      if (request === serial.current) {
        queue.current.clear();
        setChosen(undefined);
        notify(t('quota_accounts.order_failed'), 'error');
        recheck = true;
      }
    } finally {
      if (request === serial.current) {
        writing.current = false;
        setPending(null);
        if (recheck) void load();
      }
    }
  };

  const orders = useMemo(() => {
    if (!data?.enabled) return undefined;
    return chosen?.generation === generation ? { ...data.orders, ...chosen.orders } : data.orders;
  }, [chosen, data, generation]);

  return { orders, saving, save, reload: load };
}
