import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { apiClient } from '@/services/api/client';
import { readAccountOrder, saveAccountOrder, type AccountOrder } from '@/services/api/accountOrder';
import { useNotificationStore } from '@/stores';

export function useAccountOrder(active: boolean, generation: number) {
  const { t } = useTranslation();
  const notify = useNotificationStore((s) => s.showNotification);
  const [state, setState] = useState<{ data: AccountOrder; generation: number }>();
  const [pending, setPending] = useState<{ provider: string; generation: number } | null>(null);
  const saving = pending?.generation === generation ? pending.provider : null;
  const serial = useRef(0);
  const writing = useRef(false);
  const data = active && state?.generation === generation ? state.data : undefined;

  const load = useCallback(async () => {
    if (!active || writing.current) return;
    const request = ++serial.current;
    const revision = apiClient.getConnectionRevision();
    try {
      const result = await readAccountOrder();
      if (request === serial.current && revision === apiClient.getConnectionRevision()) {
        setState({ data: result, generation });
      }
    } catch {
      // Older hubs do not offer this control. Never simulate a local priority.
      if (request === serial.current) setState(undefined);
    }
  }, [active, generation]);

  useEffect(() => {
    void load();
    window.addEventListener('focus', load);
    return () => {
      serial.current += 1;
      writing.current = false;
      window.removeEventListener('focus', load);
    };
  }, [load]);

  const save = async (provider: string, order: string[]) => {
    if (!data?.enabled || writing.current) return;
    const request = ++serial.current;
    writing.current = true;
    setPending({ provider, generation });
    let recheck = false;
    try {
      const { current, saved } = await saveAccountOrder(
        provider,
        order,
        data.orders[provider] ?? []
      );
      if (request !== serial.current) return;
      setState({ data: current, generation });
      if (!saved) notify(t('quota_accounts.order_conflict'), 'warning');
    } catch {
      if (request === serial.current) {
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

  return { orders: data?.enabled ? data.orders : undefined, saving, save, reload: load };
}
