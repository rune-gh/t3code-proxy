/** Polling reads only new samples, and what it returns always equals reading the whole range. */

import { afterEach, beforeEach, describe, expect, spyOn, test } from 'bun:test';
import { apiClient } from '../src/services/api/client';
import { quotaHistoryApi, type QuotaHistory } from '../src/services/api/quotaHistory';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const WEEK = 7 * DAY;
const START = Date.UTC(2026, 11, 25, 12);

interface StoredSample {
  t: number;
  auth_index: string;
  windows: Record<string, object>;
  error: string;
}
interface HubAccount {
  auth_index: string;
  provider: string;
  label: string;
  plan: string;
  weight: number;
  disabled: boolean;
}

const account = (auth_index: string, provider = 'claude'): HubAccount => ({
  auth_index,
  provider,
  label: `${auth_index}@example.com`,
  plan: 'max',
  weight: 1,
  disabled: false,
});

/** Follows `Recorder.History` and `Store` in internal/quotahistory. */
class FakeHub {
  static opened = 0;
  accounts = [account('a'), account('b'), account('m', 'mistral')];
  hidden = new Set<string>();
  samples: StoredSample[] = [];
  enabled = true;
  maxSamples = 2000;
  intervalSeconds = 600;
  /** False for a hub that predates `delta`. */
  sendsDelta = true;
  ignoresSince = false;
  private opened = ++FakeHub.opened;
  private rewrites = 0;

  restart(samples = this.samples) {
    this.samples = samples;
    this.opened = ++FakeHub.opened;
    this.rewrites = 0;
  }

  put(t: number, auth_index: string, used = (t / MINUTE) % 100) {
    const month = { used_percent: used, resets_at: START + WEEK, period_hours: 744 };
    const windows: Record<string, object> =
      auth_index === 'm'
        ? {
            vibe_monthly: { ...month, label: 'Vibe Code', budget: 150, currency: 'USD' },
            api_monthly: { ...month, label: 'API usage', budget: 15, currency: 'USD' },
          }
        : { five_hour: { used_percent: used, resets_at: t + HOUR, period_hours: 5 } };
    if (t < (this.samples.at(-1)?.t ?? 0)) this.rewrites += 1;
    this.samples = [
      ...this.samples.filter((s) => s.t !== t || s.auth_index !== auth_index),
      { t, auth_index, windows, error: '' },
    ].sort((x, y) => x.t - y.t || (x.auth_index < y.auth_index ? -1 : 1));
  }

  /** One recorder round: the accounts are read one after another. */
  round(t: number) {
    this.accounts.forEach(({ auth_index }, index) => this.put(t + index * 3000, auth_index));
  }

  rounds(from: number, to: number, step = HOUR) {
    for (let t = from; t < to; t += step) this.round(t);
  }

  prune(before: number) {
    this.samples = this.samples.filter(({ t }) => t >= before);
  }

  answer(since: number, until: number, now: number) {
    const base = { enabled: this.enabled, interval_seconds: this.intervalSeconds, now };
    if (!this.enabled) return { ...base, accounts: [], samples: [] };
    const stored = this.samples.filter(
      ({ t, auth_index }) =>
        (this.ignoresSince || t >= since) && t <= until && !this.hidden.has(auth_index)
    );
    const samples = this.thin(stored);
    const revision = `${this.opened}.${this.rewrites}.${[...this.hidden].sort().join()}`;
    const delta = {
      revision,
      oldest: this.samples[0]?.t ?? null,
      max_samples: this.maxSamples,
    };
    return {
      ...base,
      accounts: this.accounts.filter(({ auth_index }) => !this.hidden.has(auth_index)),
      samples,
      ...(this.sendsDelta && samples.length === stored.length ? { delta } : {}),
    };
  }

  private thin(samples: StoredSample[]) {
    const counts = new Map<string, number>();
    samples.forEach((s) => counts.set(s.auth_index, (counts.get(s.auth_index) ?? 0) + 1));
    const seen = new Map<string, number>();
    return samples.filter(({ auth_index }) => {
      const count = counts.get(auth_index)!;
      const i = seen.get(auth_index) ?? 0;
      seen.set(auth_index, i + 1);
      const stride = Math.ceil((count - 1) / (this.maxSamples - 1));
      return count <= this.maxSamples || i % stride === 0 || i === count - 1;
    });
  }
}

let hub: FakeHub;
let now: number;
/** `since` of every request, as an age before `now`. */
let asked: number[];
/** Lets a test hold answers back; each is computed when its request arrives. */
let transport: (answer: unknown) => Promise<unknown>;
let get: ReturnType<typeof spyOn>;
let read: ReturnType<typeof quotaHistoryApi.createReader>;

beforeEach(() => {
  now = START;
  hub = new FakeHub();
  hub.rounds(now - 8 * DAY + 30 * MINUTE, now);
  asked = [];
  transport = async (answer) => answer;
  get = spyOn(apiClient, 'get').mockImplementation((async (
    _path: string,
    { params }: { params: { since: number; until: number } }
  ) => {
    if (params.since > params.until) throw new Error('since must not be after until');
    asked.push(now - params.since);
    return transport(structuredClone(hub.answer(params.since, params.until, now)));
  }) as never);
  read = quotaHistoryApi.createReader();
});
afterEach(() => get.mockRestore());

/** `now` only says when the hub answered, and an unchanged history keeps its object. */
const content = (history: QuotaHistory) => ({ ...history, now: 0 });

/** Polls and compares with a full read. Returns the history and how far back each request went. */
const poll = async (span = WEEK, until = now) => {
  asked = [];
  const history = await read(now - span, until);
  const requests = [...asked];
  expect(content(history)).toEqual(content(await quotaHistoryApi.get(now - span, until)));
  return { history, requests };
};

describe('polling the quota history', () => {
  test('nothing new keeps the same object and asks only from the newest sample on', async () => {
    const first = await poll();
    expect(first.requests).toEqual([WEEK]);
    now += MINUTE;
    const second = await poll();
    expect(second.history).toBe(first.history);
    expect(second.requests).toEqual([now - hub.samples.at(-1)!.t]);
  });

  test('new samples are added in one small request, however long the tab slept', async () => {
    await poll();
    for (const gap of [10 * MINUTE, 40 * MINUTE, 9 * HOUR, 3 * DAY]) {
      hub.rounds(now, now + gap, 10 * MINUTE);
      now += gap;
      const { requests } = await poll();
      expect(requests).toHaveLength(1);
      expect(requests[0]).toBeLessThanOrEqual(gap + HOUR);
    }
  });

  test('a round read halfway is completed by the next poll', async () => {
    hub.put(now, 'a');
    await poll();
    hub.put(now + 3000, 'b');
    hub.put(now + 6000, 'm');
    now += MINUTE;
    expect((await poll()).requests).toHaveLength(1);
  });

  test('a sample with the newest timestamp is added or corrected', async () => {
    hub.put(now, 'a', 10);
    await poll();
    hub.put(now, 'b', 20);
    await poll();
    hub.put(now, 'a', 30);
    expect((await poll()).requests).toHaveLength(1);
  });

  test('samples stored behind the newest one are picked up, however old', async () => {
    await poll();
    for (const age of [MINUTE, 2 * HOUR, 3 * DAY]) {
      hub.put(now - age, 'b', 77);
      now += MINUTE;
      await poll();
    }
  });

  test('samples leave with the window, so an open tab does not grow', async () => {
    const { history } = await poll();
    for (let day = 0; day < 30; day += 1) {
      hub.rounds(now, now + DAY);
      now += DAY;
      expect((await poll()).history.samples.length).toBe(history.samples.length);
    }
  });

  test('an empty history, and one that empties while the hub records nothing', async () => {
    hub.restart([]);
    await poll();
    hub.round(now);
    now += MINUTE;
    expect((await poll()).history.samples).not.toHaveLength(0);
    now += 2 * WEEK;
    expect((await poll()).history.samples).toHaveLength(0);
    hub.round(now - MINUTE);
    await poll();
  });

  test('samples the hub pruned go too', async () => {
    await poll();
    hub.prune(now - DAY);
    expect((await poll()).requests).toHaveLength(1);
    hub.prune(now);
    expect((await poll()).history.samples).toHaveLength(0);
  });

  test('a longer window is read in full, a shorter one is cut', async () => {
    const { history } = await poll();
    expect((await poll(8 * DAY)).requests.at(-1)).toBe(8 * DAY);
    expect(content((await poll()).history)).toEqual(content(history));
    now += MINUTE;
    expect((await poll(DAY)).requests).toHaveLength(1);
    await poll();
  });

  test('accounts added, removed, renamed, disabled or replanned', async () => {
    await poll();
    const changes: (() => void)[] = [
      () => hub.accounts.push(account('c')),
      () => hub.round(now),
      () => hub.accounts.splice(1, 1),
      () => hub.accounts.splice(1, 0, account('b')),
      () => (hub.accounts[0] = { ...hub.accounts[0], label: 'renamed@example.com' }),
      () => (hub.accounts[0] = { ...hub.accounts[0], disabled: true }),
      () => (hub.accounts[0] = { ...hub.accounts[0], plan: 'pro', weight: 0.2 }),
      () => (hub.intervalSeconds = 300),
    ];
    for (const change of changes) {
      const { history } = await poll();
      change();
      now += MINUTE;
      const { history: changed, requests } = await poll();
      expect(requests).toHaveLength(1);
      expect(changed).not.toBe(history);
    }
  });

  test('a duplicate login hides and shows its older samples', async () => {
    await poll();
    hub.hidden.add('m');
    await poll();
    hub.hidden.clear();
    await poll();
    // The duplicate was never listed, so the account list alone does not tell.
    hub.accounts = [account('a')];
    hub.hidden.add('b');
    await poll();
    hub.hidden.clear();
    await poll();
  });

  test('a hub restart, also with another history file', async () => {
    await poll();
    hub.restart();
    await poll();
    hub.restart(hub.samples.filter(({ t }) => t < now - 2 * DAY || t > now - HOUR));
    await poll();
    hub.restart(hub.samples.filter(({ t }) => t < now - DAY));
    await poll();
  });

  test('recording switched off and on', async () => {
    await poll();
    hub.enabled = false;
    expect((await poll()).history.enabled).toBe(false);
    hub.enabled = true;
    hub.restart();
    expect((await poll()).history.enabled).toBe(true);
  });

  test('another hub', async () => {
    await poll();
    hub = new FakeHub();
    hub.accounts = [account('z')];
    hub.rounds(now - DAY, now, 7 * MINUTE);
    const { history } = await poll();
    expect(new Set(history.samples.map(({ authIndex }) => authIndex))).toEqual(new Set(['z']));
  });

  test("the browser's clock set back, and back again", async () => {
    await poll();
    now -= 3 * HOUR;
    await poll();
    await poll(WEEK - 4 * HOUR);
    now += 3 * HOUR;
    await poll();
  });

  test("the hub's clock set back", async () => {
    await poll();
    hub.rounds(now - 3 * HOUR, now + HOUR, 10 * MINUTE);
    await poll();
    now += HOUR;
    await poll();
  });

  test.each([false, true])('an older hub gets full reads (ignores since: %p)', async (ignores) => {
    hub.sendsDelta = false;
    hub.ignoresSince = ignores;
    await poll();
    hub.round(now);
    now += MINUTE;
    expect((await poll()).requests).toEqual([WEEK]);
  });

  test('a history the hub thins out is read in full until it fits again', async () => {
    hub.maxSamples = WEEK / HOUR + 2;
    await poll();
    hub.rounds(now + MINUTE, now + 30 * MINUTE, 5 * MINUTE);
    now += 30 * MINUTE;
    const { requests } = await poll();
    expect(requests.at(-1)).toBe(WEEK);
    now += MINUTE;
    expect((await poll()).requests).toEqual([WEEK]);
    now += DAY;
    await poll();
    expect((await poll()).requests).not.toContain(WEEK);
  });
});

describe('reads that fail or overlap', () => {
  test('a failed poll rejects and the next one fills the gap', async () => {
    await poll();
    hub.round(now);
    transport = () => Promise.reject(new Error('Network Error'));
    await expect(read(now - WEEK, now)).rejects.toThrow('Network Error');
    transport = async (answer) => answer;
    now += 20 * MINUTE;
    hub.round(now - MINUTE);
    expect((await poll()).requests).toHaveLength(1);
  });

  test('a failure of the full read after a restart leaves nothing behind', async () => {
    await poll();
    hub.restart(hub.samples.filter(({ t }) => t < now - DAY));
    let calls = 0;
    transport = async (answer) => {
      if (++calls === 2) throw new Error('Network Error');
      return answer;
    };
    await expect(read(now - WEEK, now)).rejects.toThrow('Network Error');
    transport = async (answer) => answer;
    await poll();
  });

  test.each([
    ['in order', [0, 1]],
    ['the older one last', [1, 0]],
  ])('two polls answered %s', async (_name, order) => {
    await poll();
    const answers: (() => void)[] = [];
    transport = (answer) => new Promise((resolve) => answers.push(() => resolve(answer)));
    hub.round(now);
    now += MINUTE;
    const older = read(now - WEEK, now);
    hub.round(now);
    now += MINUTE;
    const newer = read(now - WEEK, now);
    for (const index of order) {
      answers[index]();
      await [older, newer][index];
    }
    transport = async (answer) => answer;
    expect((await poll()).history).toBe(await newer);
  });
});

test('any order of events equals a full read', async () => {
  let seed = 20261225;
  const random = (below: number) => {
    seed = (Math.imul(seed, 1103515245) + 12345) & 0x7fffffff;
    return Math.floor((seed / 0x80000000) * below);
  };
  hub.maxSamples = 230;
  const spans = [WEEK, WEEK, WEEK, 8 * DAY, 3 * DAY];
  const events: (() => void)[] = [
    () => hub.round(now),
    () => hub.round(now),
    () => hub.put(now - random(3 * DAY), 'a', random(100)),
    () => hub.prune(now - 2 * DAY - random(8 * DAY)),
    () => hub.restart(),
    () => hub.restart(hub.samples.filter(() => random(20) > 0)),
    () => (hub.hidden = new Set(random(2) ? ['b'] : [])),
    () => (hub.accounts = ['a', 'b', 'c'].slice(random(3)).map((id) => account(id))),
    () => (now += random(12 * HOUR)),
    () => (now -= random(2 * HOUR)),
    () => (hub.enabled = random(4) > 0),
    () => {
      transport = () => Promise.reject(new Error('Network Error'));
    },
  ];
  let small = 0;
  for (let step = 0; step < 600; step += 1) {
    events[random(events.length)]();
    now += random(10) * MINUTE;
    const span = spans[random(spans.length)];
    await read(now - span, now).catch(() => null);
    transport = async (answer) => answer;
    const { requests } = await poll(span);
    if (requests.length === 1 && requests[0] < span) small += 1;
  }
  expect(small).toBeGreaterThan(100);
});
