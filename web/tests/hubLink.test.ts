/**
 * What a page can rely on when the hub goes away: failed reads get another try once it is back,
 * waiting reads are sent again, writes never are, and nothing hammers a hub that is struggling.
 */
import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import type { AxiosAdapter } from 'axios';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import '../src/i18n/index';
import { SidebarFooter } from '../src/components/layout/SidebarFooter';
import { apiClient } from '../src/services/api/client';
import {
  createHubLink,
  hubLink,
  type HubLinkEnv,
  type WatchedRequest,
} from '../src/services/api/hubLink';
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
  return { link, hub, probes, returns, advance, show, now: () => now, timers };
}

/** A GET whose answer the test controls; aborting it rejects, as axios does. */
function controlledRead() {
  const sent: { watch: WatchedRequest; answer: (value: string) => void }[] = [];
  const send = (watch: WatchedRequest) =>
    new Promise<string>((resolve, reject) => {
      sent.push({ watch, answer: resolve });
      (watch.signal as AbortSignal).addEventListener('abort', () => reject(new Error('canceled')));
    });
  return { sent, send };
}
const progress = {} as Parameters<WatchedRequest['onDownloadProgress']>[0];

describe('after a request got no answer', () => {
  test('failed reads get another try soon after the hub is back, once', async () => {
    const { link, hub, returns, advance, now } = simulate();
    hub.link = 'refused';
    link.noAnswer();
    await advance(20_000);
    expect(link.isReachable()).toBe(false);
    expect(returns).toEqual([]);

    hub.link = 'up';
    const back = now();
    await advance(60_000);
    expect(link.isReachable()).toBe(true);
    expect(returns).toHaveLength(1);
    expect(returns[0] - back).toBeLessThanOrEqual(1500);
  });

  test('a blip that is over before the first probe still gets a retry', async () => {
    const { link, returns, advance } = simulate();
    link.noAnswer();
    await advance(3000);
    expect(link.isReachable()).toBe(true);
    expect(returns).toHaveLength(1);
  });

  test('the probe goes to /healthz beside the API, also behind a path prefix', async () => {
    const { link, probes, advance } = simulate();
    link.noAnswer();
    await advance(2000);
    expect(probes[0].url).toBe('https://proxy.invalid/gateway/healthz');
  });

  test('a hub that answers probes but keeps failing reads is retried ever more slowly', async () => {
    const { link, returns, advance, now } = simulate();
    link.onReturn(() => link.noAnswer());
    const start = now();
    link.noAnswer();
    await advance(10 * 60_000);
    // Quick at first, then about twice a minute instead of once a second.
    expect(returns[0] - start).toBeLessThan(3000);
    expect(returns.length).toBeLessThan(30);
    const gaps = returns.slice(1).map((at, index) => at - returns[index]);
    expect(gaps.at(-1)).toBeGreaterThanOrEqual(30_000);
    expect(link.isReachable()).toBe(true);
  });

  test('tabs that lost the hub together do not come back together', async () => {
    let seed = 7;
    const random = () => (seed = (seed * 16_807) % 2_147_483_647) / 2_147_483_647;
    const tabs = Array.from({ length: 40 }, () => simulate({ random }));
    for (const tab of tabs) {
      tab.hub.link = 'refused';
      tab.link.noAnswer();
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
    const { link, hub, probes, returns, advance, show } = simulate();
    hub.hidden = true;
    hub.link = 'refused';
    link.noAnswer();
    await advance(30 * 60_000);
    expect(probes).toEqual([]);

    hub.link = 'up';
    show();
    await advance(1500);
    expect(returns).toHaveLength(1);
  });

  test('any answer from the hub ends the outage without waiting for a probe', async () => {
    const { link, hub, returns, advance } = simulate();
    hub.link = 'silent';
    link.noAnswer();
    await advance(5000);
    expect(link.isReachable()).toBe(false);
    link.heard();
    expect(link.isReachable()).toBe(true);
    expect(returns).toHaveLength(1);
  });
});

describe('a read that is still waiting', () => {
  test('is sent again when the link was dead and works again', async () => {
    const { link, hub, advance, now } = simulate();
    hub.link = 'silent';
    const { sent, send } = controlledRead();
    const result = link.read(send);
    await advance(9000);
    expect(link.isReachable()).toBe(false);
    expect(sent).toHaveLength(1);

    hub.link = 'up';
    const back = now();
    while (sent.length < 2 && now() - back < 10_000) await advance(100);
    expect(now() - back).toBeLessThanOrEqual(4600);
    sent[1].answer('fresh');
    expect(await result).toBe('fresh');
  });

  test('is left alone however slow it is while the hub answers probes', async () => {
    const { link, returns, advance, timers } = simulate();
    const { sent, send } = controlledRead();
    const result = link.read(send);
    await advance(29_000);
    expect(sent).toHaveLength(1);
    expect(returns).toEqual([]);
    sent[0].answer('slow');
    expect(await result).toBe('slow');
    await advance(5000);
    expect(timers.size).toBe(0);
  });

  test('is left alone while its own bytes keep arriving on a link too slow for probes', async () => {
    const { link, hub, advance } = simulate();
    hub.link = 'silent';
    const { sent, send } = controlledRead();
    const result = link.read(send);
    for (let i = 0; i < 20; i += 1) {
      await advance(1000);
      sent[0].watch.onDownloadProgress(progress);
    }
    expect(link.isReachable()).toBe(true);
    hub.link = 'up';
    await advance(5000);
    expect(sent).toHaveLength(1);
    sent[0].answer('big');
    expect(await result).toBe('big');
  });

  test('is left alone when its own bytes arrive again after an outage', async () => {
    const { link, hub, advance } = simulate();
    hub.link = 'silent';
    const { sent, send } = controlledRead();
    const result = link.read(send);
    await advance(9000);
    expect(link.isReachable()).toBe(false);
    hub.link = 'up';
    sent[0].watch.onDownloadProgress(progress);
    expect(link.isReachable()).toBe(true);
    await advance(10_000);
    expect(sent).toHaveLength(1);
    sent[0].answer('resumed');
    expect(await result).toBe('resumed');
  });

  test('is not moved to another hub when the connection changes during the outage', async () => {
    const { link, hub, probes, returns, advance } = simulate();
    hub.link = 'silent';
    const { sent, send } = controlledRead();
    void link.read(send).catch(() => {});
    link.noAnswer();
    await advance(9000);
    expect(link.isReachable()).toBe(false);

    link.connect('https://other.invalid/v8/management');
    expect(link.isReachable()).toBe(true);
    hub.link = 'up';
    await advance(10_000);
    expect(sent).toHaveLength(1);
    expect(returns).toEqual([]);

    // Signed out: nothing is left to probe.
    link.connect('');
    probes.length = 0;
    link.noAnswer();
    await advance(60_000);
    expect(probes).toEqual([]);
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
    const noAnswer = spyOn(hubLink, 'noAnswer').mockImplementation(() => {});
    const heard = spyOn(hubLink, 'heard').mockImplementation(() => {});
    const read = spyOn(hubLink, 'read');
    spies.push(noAnswer, heard, read);
    return { noAnswer, heard, read };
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
    const { noAnswer, heard } = connect();
    const outages = [
      failing(),
      failing(undefined, 'ECONNABORTED'),
      ...[502, 503, 504].map((status) => failing({ status, headers: {} })),
    ];
    for (const adapter of outages) await apiClient.get('/config', { adapter }).catch(() => {});
    expect(noAnswer).toHaveBeenCalledTimes(outages.length);
    expect(heard).not.toHaveBeenCalled();

    noAnswer.mockClear();
    const answers = [
      failing({ status: 500 }),
      failing({ status: 404 }),
      // The hub's own 502, for example when a plugin registry is down.
      failing({ status: 502, headers: { 'x-cpa-version': 'v8.0.3' } }),
    ];
    for (const adapter of answers) await apiClient.get('/config', { adapter }).catch(() => {});
    expect(noAnswer).not.toHaveBeenCalled();
    expect(heard).toHaveBeenCalledTimes(answers.length);
  });

  test('never sends a write, or a request its caller manages, a second time', async () => {
    const { read } = connect();
    const adapter: AxiosAdapter = async (config) => ({
      data: {},
      status: 200,
      statusText: 'OK',
      config,
      headers: {},
    });
    await apiClient.post('/a', {}, { adapter });
    await apiClient.put('/a', {}, { adapter });
    await apiClient.patch('/a', {}, { adapter });
    await apiClient.delete('/a', { adapter });
    await apiClient.get('/oauth/auth-url', { adapter, signal: new AbortController().signal });
    expect(read).not.toHaveBeenCalled();
    await apiClient.get('/a', { adapter });
    await apiClient.getRaw('/a', { adapter });
    expect(read).toHaveBeenCalledTimes(2);
  });

  test('an answer to an earlier connection says nothing about the new one', async () => {
    const { noAnswer } = connect();
    const stale = apiClient.captureConnection();
    apiClient.setConfig({ apiBase: 'https://other.invalid', managementKey: 'fixture-only' });
    await stale.get('/config', { adapter: failing() }).catch(() => {});
    expect(noAnswer).not.toHaveBeenCalled();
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
