/**
 * What happens when the hub goes away and comes back: a page that never got an answer is worth
 * opening again, any other page is not, and nothing hammers a hub that is struggling.
 */
import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import type { AxiosAdapter } from 'axios';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import '../src/i18n/index';
import { SidebarFooter } from '../src/components/layout/SidebarFooter';
import { apiClient } from '../src/services/api/client';
import { createHubLink, hubLink, type HubLinkEnv } from '../src/services/api/hubLink';
import { useAuthStore } from '../src/stores';

const BASE = 'https://proxy.invalid/gateway/v8/management';
const PROBE_TIMEOUT_MS = 3000;

/** A hub, a browser tab and a clock that only moves when the test says so. */
function simulate({ random = () => 0.5 }: { random?: () => number } = {}) {
  let now = 1_000_000;
  let nextId = 1;
  const timers = new Map<number, { at: number; run: () => void }>();
  const probes: { at: number; url: string }[] = [];
  const whenVisible: (() => void)[] = [];
  const hub = { link: 'up' as 'up' | 'refused' | 'silent', hidden: false };

  const env: HubLinkEnv = {
    now: () => now,
    random,
    setTimer: (run, ms) => {
      timers.set(nextId, { at: now + ms, run });
      return nextId++;
    },
    clearTimer: (id) => void timers.delete(id as number),
    visible: () =>
      hub.hidden ? new Promise((resolve) => whenVisible.push(resolve)) : Promise.resolve(),
    probe: (url) => {
      probes.push({ at: now, url });
      if (hub.link !== 'silent') return Promise.resolve(hub.link === 'up');
      return new Promise((resolve) => env.setTimer(() => resolve(false), PROBE_TIMEOUT_MS));
    },
  };
  const settle = async () => {
    for (let i = 0; i < 20; i += 1) await Promise.resolve();
  };
  const advance = async (ms: number) => {
    const end = now + ms;
    await settle();
    for (;;) {
      const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
      if (!due) break;
      timers.delete(due[0]);
      now = Math.max(now, due[1].at);
      due[1].run();
      await settle();
    }
    now = end;
  };
  const show = () => {
    hub.hidden = false;
    whenVisible.splice(0).forEach((resolve) => resolve());
  };

  const link = createHubLink(env);
  link.connect(BASE);
  const returns: number[] = [];
  link.onReturn(() => returns.push(now));
  /** Sends a request and reports how it ended. */
  const ask = (ended: 'answered' | 'unanswered', method = 'get') => {
    const request = { method };
    link.sent(request);
    link[ended](request);
  };
  return { link, ask, hub, probes, returns, advance, show, now: () => now };
}

describe('after a request got no answer', () => {
  test('the return is announced soon after the hub is back, once', async () => {
    const { link, ask, hub, returns, advance, now } = simulate();
    hub.link = 'refused';
    ask('unanswered');
    await advance(20_000);
    expect(link.isReachable()).toBe(false);
    expect(returns).toEqual([]);

    hub.link = 'up';
    const back = now();
    await advance(60_000);
    expect(link.isReachable()).toBe(true);
    expect(returns).toHaveLength(1);
    expect(returns[0] - back).toBeLessThanOrEqual(1000);
  });

  test('a silent link is noticed as soon as the probe under way has timed out', async () => {
    const { ask, hub, returns, advance, now } = simulate();
    hub.link = 'silent';
    ask('unanswered');
    await advance(20_000);
    hub.link = 'up';
    const back = now();
    await advance(10_000);
    expect(returns[0] - back).toBeLessThanOrEqual(PROBE_TIMEOUT_MS + 1000);
  });

  test('the probe goes to /healthz beside the API, also behind a path prefix', async () => {
    const { ask, probes, advance } = simulate();
    ask('unanswered');
    await advance(2000);
    expect(probes.map((probe) => probe.url)).toEqual(['https://proxy.invalid/gateway/healthz']);
  });

  test('a hub that answers probes but keeps failing reads is retried ever more slowly', async () => {
    const { link, ask, returns, advance, now } = simulate();
    link.onReturn(() => ask('unanswered'));
    const start = now();
    ask('unanswered');
    await advance(10 * 60_000);
    const gaps = returns.slice(1).map((at, index) => at - returns[index]);
    expect(returns[0] - start).toBeLessThanOrEqual(1000);
    expect(gaps.slice(0, 5)).toEqual([...gaps.slice(0, 5)].sort((a, b) => a - b));
    // It never settles into a loop faster than this, and never gives up either.
    expect(Math.min(...gaps.slice(4))).toBeGreaterThanOrEqual(10_000);
    expect(Math.max(...gaps)).toBeLessThanOrEqual(11_000);
  });

  test('a second outage is recovered from as fast as the first, once the hub had answered', async () => {
    const { ask, hub, returns, advance, now } = simulate();
    for (let outage = 0; outage < 4; outage += 1) {
      hub.link = 'refused';
      ask('unanswered');
      await advance(3000);
      hub.link = 'up';
      const back = now();
      await advance(3000);
      expect(returns).toHaveLength(outage + 1);
      expect(returns[outage] - back).toBeLessThanOrEqual(1000);
      ask('answered');
    }
  });

  test('a hub that keeps going away is not met by a page load every time it blinks', async () => {
    const { ask, hub, returns, advance } = simulate();
    for (let blink = 0; blink < 100; blink += 1) {
      hub.link = 'refused';
      ask('unanswered');
      await advance(1500);
      hub.link = 'up';
      await advance(1500);
    }
    // 100 blinks in five minutes.
    expect(returns.length).toBeGreaterThan(0);
    expect(returns.length).toBeLessThan(40);
  });

  test('tabs that lost the hub together do not come back together', async () => {
    let seed = 7;
    const random = () => (seed = (seed * 16_807) % 2_147_483_647) / 2_147_483_647;
    const tabs = Array.from({ length: 40 }, () => simulate({ random }));
    for (const tab of tabs) {
      tab.hub.link = 'refused';
      tab.ask('unanswered');
      await tab.advance(10_000);
      tab.hub.link = 'up';
      await tab.advance(10_000);
    }
    const times = tabs.map((tab) => tab.returns[0]);
    const perTenth = new Map<number, number>();
    times.forEach((at) => {
      const slot = Math.floor(at / 100);
      perTenth.set(slot, (perTenth.get(slot) ?? 0) + 1);
    });
    expect(Math.max(...times) - Math.min(...times)).toBeGreaterThan(700);
    expect(Math.max(...perTenth.values())).toBeLessThanOrEqual(12);
  });

  test('a hidden tab stays quiet and checks as soon as it is shown', async () => {
    const { ask, hub, probes, returns, advance, show } = simulate();
    hub.hidden = true;
    hub.link = 'refused';
    ask('unanswered');
    await advance(30 * 60_000);
    expect(probes).toEqual([]);

    hub.link = 'up';
    show();
    await advance(1500);
    expect(returns).toHaveLength(1);
  });

  test('a changed connection or sign-out ends it', async () => {
    const { link, ask, hub, probes, returns, advance } = simulate();
    hub.link = 'silent';
    ask('unanswered');
    await advance(5000);
    expect(link.isReachable()).toBe(false);

    link.connect('https://other.invalid/v8/management');
    expect(link.isReachable()).toBe(true);
    expect(link.pageHasNothing()).toBe(false);
    hub.link = 'up';
    await advance(10_000);
    expect(returns).toEqual([]);

    // Signed out: nothing is left to probe.
    link.connect('');
    probes.length = 0;
    ask('unanswered');
    await advance(60_000);
    expect(probes).toEqual([]);
  });
});

describe('a page is worth opening again', () => {
  test('only when it asked for something and nothing was answered', () => {
    const { link, ask } = simulate();
    link.pageOpened();
    expect(link.pageHasNothing()).toBe(false);
    ask('unanswered');
    expect(link.pageHasNothing()).toBe(true);
  });

  test('not when any request was answered, before or after the failure', () => {
    const { link, ask } = simulate();
    link.pageOpened();
    ask('answered');
    ask('unanswered');
    expect(link.pageHasNothing()).toBe(false);

    link.pageOpened();
    ask('unanswered');
    ask('answered');
    expect(link.pageHasNothing()).toBe(false);
  });

  test('not saved by a late answer to the page before it', () => {
    const { link, ask } = simulate();
    link.pageOpened();
    const late = { method: 'get' };
    link.sent(late);
    link.pageOpened();
    ask('unanswered');
    link.answered(late);
    expect(link.pageHasNothing()).toBe(true);
  });

  test('not because a write failed', () => {
    const { link, ask } = simulate();
    link.pageOpened();
    ask('unanswered', 'put');
    expect(link.pageHasNothing()).toBe(false);
  });
});

describe('the panel client', () => {
  const spies: { mockRestore: () => void }[] = [];
  afterEach(() => {
    spies.splice(0).forEach((spy) => spy.mockRestore());
    apiClient.setConfig({ apiBase: '', managementKey: '' });
  });
  const connect = () => {
    apiClient.setConfig({ apiBase: 'https://proxy.invalid', managementKey: 'fixture-only' });
    const unanswered = spyOn(hubLink, 'unanswered').mockImplementation(() => {});
    const answered = spyOn(hubLink, 'answered').mockImplementation(() => {});
    spies.push(unanswered, answered);
    return { unanswered, answered };
  };
  const failing =
    (
      response?: { status: number; headers?: Record<string, string> },
      code = 'ERR_NETWORK'
    ): AxiosAdapter =>
    async (config) => {
      throw { isAxiosError: true, message: 'failed', code, config, response };
    };

  test('tells an outage from an error the hub answered with', async () => {
    const { unanswered, answered } = connect();
    const outages = [
      failing(),
      failing(undefined, 'ECONNABORTED'),
      ...[502, 503, 504].map((status) => failing({ status, headers: {} })),
    ];
    for (const adapter of outages) await apiClient.get('/config', { adapter }).catch(() => {});
    expect(unanswered).toHaveBeenCalledTimes(outages.length);
    expect(answered).not.toHaveBeenCalled();

    unanswered.mockClear();
    const answers = [
      failing({ status: 500 }),
      failing({ status: 404 }),
      // The hub's own 502, for example when a plugin registry is down.
      failing({ status: 502, headers: { 'x-cpa-version': 'v8.0.3' } }),
    ];
    for (const adapter of answers) await apiClient.get('/config', { adapter }).catch(() => {});
    expect(unanswered).not.toHaveBeenCalled();
    expect(answered).toHaveBeenCalledTimes(answers.length);
  });

  test('only a failed read makes a page worth opening again', async () => {
    apiClient.setConfig({ apiBase: 'https://proxy.invalid', managementKey: 'fixture-only' });
    try {
      hubLink.pageOpened();
      await apiClient.put('/config.yaml', '', { adapter: failing() }).catch(() => {});
      expect(hubLink.pageHasNothing()).toBe(false);
      await apiClient.get('/config', { adapter: failing() }).catch(() => {});
      expect(hubLink.pageHasNothing()).toBe(true);
      await apiClient.get('/config', { adapter: failing({ status: 404 }) }).catch(() => {});
      expect(hubLink.pageHasNothing()).toBe(false);
    } finally {
      apiClient.setConfig({ apiBase: '', managementKey: '' });
    }
  });

  test('an answer to an earlier connection says nothing about the new one', async () => {
    const { unanswered } = connect();
    const stale = apiClient.captureConnection();
    apiClient.setConfig({ apiBase: 'https://other.invalid', managementKey: 'fixture-only' });
    await stale.get('/config', { adapter: failing() }).catch(() => {});
    expect(unanswered).not.toHaveBeenCalled();
  });
});

test('the sidebar stops saying Connected while the hub is away', () => {
  const footer = () => renderToStaticMarkup(createElement(SidebarFooter, { collapsed: false }));
  // Static rendering reads the store's initial state.
  const initial = useAuthStore.getInitialState();
  const { apiBase, connectionStatus } = initial;
  Object.assign(initial, { apiBase: 'https://proxy.invalid', connectionStatus: 'connected' });
  const reachable = spyOn(hubLink, 'isReachable');
  try {
    expect(footer()).toContain('Connected');
    reachable.mockReturnValue(false);
    expect(footer()).toContain('Disconnected');
  } finally {
    reachable.mockRestore();
    Object.assign(initial, { apiBase, connectionStatus });
  }
});
