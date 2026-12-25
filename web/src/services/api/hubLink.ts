/**
 * Notices when the hub stops answering, and when it answers again.
 *
 * A request without an answer, or a read that is still waiting after a few seconds, starts a probe
 * of `/healthz`. When the hub is back:
 * - loaders whose last read failed run again (`useHubReturn`), so pages keep all their state;
 * - reads still waiting on the dead link are sent again (`read`).
 *
 * Only reads are ever repeated. Timers and the probe are injectable so tests need no real clock.
 */

import axios, { AxiosHeaders, type AxiosRequestConfig } from 'axios';
import { CPA_VERSION_HEADER_KEYS, MANAGEMENT_API_PREFIX } from '@/utils/constants';

/** Gap between probes while the hub is away. */
const PROBE_INTERVAL_MS = 1000;
const PROBE_TIMEOUT_MS = 3000;
/** A read waiting this long is worth a probe. Being slow alone never aborts it. */
const OVERDUE_MS = 3000;
/** Longest wait before loaders retry a hub that answers probes but keeps failing reads. */
const MAX_RETRY_WAIT_MS = 30_000;
/** Quiet this long, the next failure starts from the short wait again. */
const SETTLED_MS = 60_000;

/** What a reverse proxy answers while the hub behind it is down. */
const GATEWAY_STATUSES = [502, 503, 504];

export interface HubLinkEnv {
  /** Resolves to whether anything answered; never rejects. */
  probe: (url: string) => Promise<boolean>;
  /** Resolves once the tab is visible, at once if it already is. */
  visible: () => Promise<void>;
  now: () => number;
  random: () => number;
  setTimer: (run: () => void, ms: number) => unknown;
  clearTimer: (id: unknown) => void;
}

export type WatchedRequest = Required<Pick<AxiosRequestConfig, 'signal' | 'onDownloadProgress'>>;

interface PendingRead {
  /** A probe went unanswered while this read waited, and nothing has arrived for it since. */
  stalled: boolean;
  sendAgain: () => void;
}

const browserEnv: HubLinkEnv = {
  probe: async (url) => {
    try {
      const response = await fetch(url, {
        cache: 'no-store',
        // Browsers keep separate connections for requests without credentials, so stuck reads
        // that use up the per-host limit cannot hold the probe back.
        credentials: 'omit',
        redirect: 'manual',
        signal: AbortSignal.timeout(PROBE_TIMEOUT_MS),
      });
      return !GATEWAY_STATUSES.includes(response.status);
    } catch {
      return false;
    }
  },
  visible: () =>
    typeof document === 'undefined' || document.visibilityState !== 'hidden'
      ? Promise.resolve()
      : new Promise((resolve) => {
          document.addEventListener('visibilitychange', () => resolve(), { once: true });
        }),
  now: () => Date.now(),
  random: () => Math.random(),
  setTimer: (run, ms) => setTimeout(run, ms),
  clearTimer: (id) => clearTimeout(id as ReturnType<typeof setTimeout>),
};

export function createHubLink(env: HubLinkEnv = browserEnv) {
  const returnListeners = new Set<() => void>();
  const reachableListeners = new Set<() => void>();
  const pending = new Set<PendingRead>();
  let healthUrl = '';
  /** Changes with the connection, so work started for an earlier hub stops. */
  let session = 0;
  let checking = false;
  let reachable = true;
  let missed = false;
  let heardAt = -Infinity;
  let announcedAt = -Infinity;
  let retryWait = PROBE_INTERVAL_MS;
  let probeTimer: unknown = null;
  let retryTimer: unknown = null;

  const clearTimers = () => {
    if (probeTimer !== null) env.clearTimer(probeTimer);
    if (retryTimer !== null) env.clearTimer(retryTimer);
    probeTimer = null;
    retryTimer = null;
  };

  const setReachable = (next: boolean) => {
    if (reachable === next) return;
    reachable = next;
    reachableListeners.forEach((listener) => listener());
  };

  const announceReturn = () => {
    if (retryTimer !== null) env.clearTimer(retryTimer);
    retryTimer = null;
    missed = false;
    announcedAt = env.now();
    returnListeners.forEach((listener) => listener());
  };

  /** The hub answers probes, yet a read failed: retry, waiting longer each time in a row. */
  const announceLater = () => {
    if (retryTimer !== null) return;
    retryWait =
      env.now() - announcedAt > SETTLED_MS
        ? PROBE_INTERVAL_MS
        : Math.min(retryWait * 2, MAX_RETRY_WAIT_MS);
    const current = session;
    retryTimer = env.setTimer(() => {
      void env.visible().then(() => {
        if (current === session && missed) announceReturn();
      });
    }, retryWait);
  };

  const scheduleProbe = (ms: number) => {
    probeTimer = env.setTimer(() => void probe(), ms);
  };

  const probe = async (): Promise<void> => {
    const current = session;
    await env.visible();
    if (current !== session) return;
    const startedAt = env.now();
    const answered = await env.probe(healthUrl);
    if (current !== session) return;

    if (!answered && heardAt < startedAt) {
      setReachable(false);
      pending.forEach((read) => (read.stalled = true));
      scheduleProbe(Math.max(0, PROBE_INTERVAL_MS - (env.now() - startedAt)));
      return;
    }

    checking = false;
    pending.forEach((read) => {
      if (read.stalled) read.sendAgain();
    });
    if (!reachable) {
      setReachable(true);
      announceReturn();
    } else if (missed) {
      announceLater();
    }
  };

  const check = () => {
    if (checking || !healthUrl) return;
    checking = true;
    // Random, so tabs that lost the hub at the same moment do not all come back at once.
    scheduleProbe(PROBE_INTERVAL_MS * env.random());
  };

  const heard = () => {
    heardAt = env.now();
    if (reachable) return;
    setReachable(true);
    announceReturn();
  };

  return {
    /** Follows a new connection; an empty base stops everything. */
    connect(apiBase: string) {
      session += 1;
      clearTimers();
      pending.clear();
      checking = false;
      missed = false;
      heardAt = -Infinity;
      announcedAt = -Infinity;
      healthUrl = apiBase
        ? `${apiBase.slice(0, apiBase.lastIndexOf(MANAGEMENT_API_PREFIX))}/healthz`
        : '';
      setReachable(true);
    },

    /** The hub sent something. */
    heard,

    /** A request ended without an answer from the hub. */
    noAnswer() {
      missed = true;
      check();
    },

    /** Runs a GET, and sends it again if the hub went away and came back while it waited. */
    async read<T>(send: (watch: WatchedRequest) => Promise<T>): Promise<T> {
      for (;;) {
        const controller = new AbortController();
        const entry: PendingRead = { stalled: false, sendAgain: () => controller.abort() };
        pending.add(entry);
        let timer: unknown = null;
        const watch = () => {
          timer = env.setTimer(() => {
            check();
            watch();
          }, OVERDUE_MS);
        };
        watch();
        try {
          return await send({
            signal: controller.signal,
            onDownloadProgress: () => {
              // A read from an earlier connection says nothing about this one.
              if (!pending.has(entry)) return;
              entry.stalled = false;
              heard();
            },
          });
        } catch (error) {
          if (!controller.signal.aborted) throw error;
        } finally {
          env.clearTimer(timer);
          pending.delete(entry);
        }
      }
    },

    /** Calls the listener each time failed reads are worth another try. */
    onReturn(listener: () => void): () => void {
      returnListeners.add(listener);
      return () => {
        returnListeners.delete(listener);
      };
    },

    subscribeReachable(listener: () => void): () => void {
      reachableListeners.add(listener);
      return () => {
        reachableListeners.delete(listener);
      };
    },

    isReachable: () => reachable,
  };
}

export const hubLink = createHubLink();

/** Tells an outage from an error the hub itself answered with, and passes it on to the link. */
export function noteHubFailure(error: unknown): void {
  if (!axios.isAxiosError(error) || axios.isCancel(error)) return;
  const { response } = error;
  // The hub sends 502 and 503 itself when a provider or plugin fails; those carry its version.
  const fromProxy =
    response !== undefined &&
    GATEWAY_STATUSES.includes(response.status) &&
    !CPA_VERSION_HEADER_KEYS.some((key) =>
      AxiosHeaders.from(response.headers as AxiosHeaders | undefined).has(key)
    );
  if (!response || fromProxy) hubLink.noAnswer();
  else hubLink.heard();
}
