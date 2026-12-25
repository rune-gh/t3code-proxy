/**
 * Notices when the hub stops answering, and when it answers again.
 *
 * A request without an answer starts a probe of `/healthz`, once a second until something answers.
 * Nothing here repeats a request: listeners are told that the hub is back and decide themselves.
 * Timers and the probe are injectable so tests need no real clock.
 */

import axios, { AxiosHeaders } from 'axios';
import { CPA_VERSION_HEADER_KEYS, MANAGEMENT_API_PREFIX } from '@/utils/constants';

const PROBE_INTERVAL_MS = 1000;
const PROBE_TIMEOUT_MS = 3000;
/** Returns that led to no answer make the next one wait longer, up to this. */
const MAX_ANNOUNCE_WAIT_MS = 10_000;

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

const browserEnv: HubLinkEnv = {
  probe: async (url) => {
    try {
      const response = await fetch(url, {
        cache: 'no-store',
        // Browsers keep separate connections for requests without credentials, so waiting requests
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
  let healthUrl = '';
  /** Changes with the connection, so work started for an earlier hub stops. */
  let session = 0;
  let reachable = true;
  let timer: unknown = null;
  /** From the first request without an answer until its return is announced. */
  let watching = false;
  /** How long the next return waits before it is announced. */
  let wait = 0;
  let page = { answered: false, failedRead: false };
  /** The page each request was sent from: answers to an earlier page may still arrive. */
  const pageOf = new WeakMap<object, typeof page>();

  const setReachable = (next: boolean) => {
    if (reachable === next) return;
    reachable = next;
    reachableListeners.forEach((listener) => listener());
  };

  const later = (run: () => void, ms: number) => {
    const current = session;
    timer = env.setTimer(() => {
      void env.visible().then(() => {
        if (current === session) run();
      });
    }, ms);
  };

  const announce = () => {
    watching = false;
    returnListeners.forEach((listener) => listener());
  };

  const probe = async (): Promise<void> => {
    const current = session;
    const startedAt = env.now();
    const answered = await env.probe(healthUrl);
    if (current !== session) return;
    setReachable(answered);
    if (!answered) {
      later(() => void probe(), Math.max(0, PROBE_INTERVAL_MS - (env.now() - startedAt)));
      return;
    }
    later(announce, wait);
    // The hub may answer probes and still fail reads: slow down until it answers one.
    wait = Math.min(Math.max(wait * 2, PROBE_INTERVAL_MS), MAX_ANNOUNCE_WAIT_MS);
  };

  return {
    /** Follows a new connection; an empty base stops everything. */
    connect(apiBase: string) {
      session += 1;
      if (timer !== null) env.clearTimer(timer);
      timer = null;
      watching = false;
      wait = 0;
      page = { answered: false, failedRead: false };
      healthUrl = apiBase
        ? `${apiBase.slice(0, apiBase.lastIndexOf(MANAGEMENT_API_PREFIX))}/healthz`
        : '';
      setReachable(true);
    },

    /** A request leaves for the hub. */
    sent(request: object) {
      pageOf.set(request, page);
    },

    /** The hub answered a request, with data or with an error of its own. */
    answered(request: object) {
      const from = pageOf.get(request);
      if (from) from.answered = true;
      wait = 0;
      setReachable(true);
    },

    /** A request ended without an answer from the hub. */
    unanswered(request: { method?: string }) {
      const from = pageOf.get(request);
      if (from && request.method?.toLowerCase() === 'get') from.failedRead = true;
      if (watching || !healthUrl) return;
      watching = true;
      // Random, so tabs that lost the hub at the same moment do not all come back at once.
      later(() => void probe(), PROBE_INTERVAL_MS * env.random());
    },

    /** A page starts loading: nothing on it has been answered yet. */
    pageOpened() {
      page = { answered: false, failedRead: false };
    },

    /** The open page asked the hub for something and never got a single answer. */
    pageHasNothing: () => page.failedRead && !page.answered,

    /** Calls the listener when the hub answers again. */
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
  const { config = {}, response } = error;
  // The hub sends 502 and 503 itself when a provider or plugin fails; those carry its version.
  const fromProxy =
    response !== undefined &&
    GATEWAY_STATUSES.includes(response.status) &&
    !CPA_VERSION_HEADER_KEYS.some((key) =>
      AxiosHeaders.from(response.headers as AxiosHeaders | undefined).has(key)
    );
  if (!response || fromProxy) hubLink.unanswered(config);
  else hubLink.answered(config);
}
