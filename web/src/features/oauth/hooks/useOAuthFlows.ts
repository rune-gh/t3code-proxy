import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useHubReturn } from '@/hooks/useHubReturn';
import { useLatestRequest } from '@/hooks/useLatestRequest';
import { useAuthStore, useNotificationStore } from '@/stores';
import { oauthApi, pluginsApi } from '@/services/api';
import { getErrorMessage, isRecord } from '@/utils/helpers';
import { notifyAuthFilesChanged } from '@/features/authFiles/authFilesEvents';
import { createOAuthAttempts, type OAuthAttempt } from '../oauthAttempts';
import { validateDevinCallback } from '../devinOAuth';
import { claudeCallbackMatches } from '../claudeRecovery';
import { resolveCallbackUrl } from '../callbackUrl';
import { isInvalidProxyUrlError, planLoginProxy } from '../loginProxy';
import {
  buildPluginOAuthProviderCards,
  type OAuthProviderCard,
  type PluginOAuthProviderCard,
} from '../providers';

export interface ProviderFlowState {
  url?: string;
  userCode?: string;
  state?: string;
  status?: 'waiting' | 'success' | 'error';
  error?: string;
  polling?: boolean;
  awaitingActivation?: boolean;
  cancelling?: boolean;
  cancelError?: string;
  callbackUrl?: string;
  callbackSubmitting?: boolean;
  callbackStatus?: 'success' | 'error';
  callbackError?: string;
  /** Local validation failure (not submitted to the backend), shown inline below the input. */
  callbackValidation?: string;
  /** Login proxy used by this attempt (raw value, memory only; must be masked when shown). */
  proxyUrl?: string;
}

interface UseOAuthFlowsOptions {
  providerCards: OAuthProviderCard[];
  /**
   * Whether this provider's dialog is open. When open, the result is shown inline in the dialog and no
   * toast is shown; the success state is also kept until the dialog closes instead of clearing after 5s.
   */
  isFocused: (provider: string) => boolean;
}

const SUCCESS_RESET_DELAY_MS = 5000;
const POLL_INTERVAL_MS = 3000;
/** Consecutive failed status reads tolerated: a minute, enough for a hub restart. */
const MAX_POLL_FAILURES = 20;

const getAuthKey = (provider: string, suffix: string) =>
  `auth_login.${provider.replace('-', '_')}_${suffix}`;

function getErrorStatus(error: unknown): number | undefined {
  if (!isRecord(error)) return undefined;
  return typeof error.status === 'number' ? error.status : undefined;
}

/** The hub was unreachable or restarting, which says nothing about the sign-in itself. */
export function isTransientPollError(error: unknown): boolean {
  const status = getErrorStatus(error);
  return status === undefined || status === 408 || status === 429 || status >= 500;
}

/** Enabled plugins that declare OAuth support are appended after the built-in providers. */
export function usePluginOAuthProviders(apiBase: string) {
  const [pluginProviders, setPluginProviders] = useState<PluginOAuthProviderCard[]>([]);
  const [failed, setFailed] = useState(false);
  const beginRequest = useLatestRequest();

  const load = useCallback(async () => {
    const isCurrent = beginRequest();
    try {
      const response = await pluginsApi.list();
      if (!isCurrent()) return;
      setPluginProviders(buildPluginOAuthProviderCards(response.plugins, apiBase));
      setFailed(false);
    } catch {
      if (!isCurrent()) return;
      setPluginProviders([]);
      setFailed(true);
    }
  }, [apiBase, beginRequest]);

  useEffect(() => {
    void load();
  }, [load]);

  useHubReturn(() => {
    if (failed) void load();
  });

  return pluginProviders;
}

/**
 * One independent login attempt per provider: start -> poll status -> success/failure, with optional
 * manual callback submission and Devin session cancellation. Once an attempt is invalidated, requests
 * already in flight no longer write state when they land.
 */
export function useOAuthFlows({ providerCards, isFocused }: UseOAuthFlowsOptions) {
  const { t } = useTranslation();
  const { showNotification } = useNotificationStore();
  const [states, setStates] = useState<Record<string, ProviderFlowState>>({});
  /** Credentials added in this session (including Vertex imports); reset when the connection changes. */
  const [addedCount, setAddedCount] = useState(0);
  const recordCredentialAdded = useCallback(() => setAddedCount((count) => count + 1), []);
  /**
   * Page-level login proxy for built-in and plugin provider logins started from this page. Memory
   * only, never written to storage or the URL; cleared on connection change or logout.
   */
  const [loginProxy, setLoginProxyValue] = useState('');
  /** The value used by the last start rejected because of the proxy (local check or backend 400), for the inline error. */
  const [loginProxyRejected, setLoginProxyRejected] = useState<string | null>(null);
  const setLoginProxy = useCallback((value: string) => {
    setLoginProxyValue(value);
    if (!value.trim()) setLoginProxyRejected(null);
  }, []);
  const attempts = useRef(
    createOAuthAttempts({
      setTimeout: (callback, delay) => window.setTimeout(callback, delay),
      clearTimeout: (timer) => window.clearTimeout(timer),
    })
  );

  const clearTimers = useCallback(() => {
    attempts.current.invalidateAll();
  }, []);

  useEffect(() => {
    // Invalidate synchronously on connection changes, including a new key on
    // the same server. Never send cleanup requests through the new connection.
    const unsubscribe = useAuthStore.subscribe((current, previous) => {
      if (
        current.apiBase !== previous.apiBase ||
        current.managementKey !== previous.managementKey ||
        current.isAuthenticated !== previous.isAuthenticated
      ) {
        clearTimers();
        setStates({});
        setAddedCount(0);
        setLoginProxyValue('');
        setLoginProxyRejected(null);
      }
    });
    return () => {
      unsubscribe();
      clearTimers();
    };
  }, [clearTimers]);

  const providerText = (provider: string, suffix: string) => {
    const card = providerCards.find((item) => item.id === provider);
    return card?.kind === 'plugin'
      ? t(`auth_login.plugin_${suffix}`, { name: card.title })
      : t(getAuthKey(provider, suffix));
  };

  /** When the dialog is closed, a toast is the only result feedback. */
  const notify = (provider: string, message: string, type: 'success' | 'error' | 'warning') => {
    if (!isFocused(provider)) showNotification(message, type);
  };

  const updateProviderState = (provider: string, next: Partial<ProviderFlowState>) => {
    setStates((prev) => ({
      ...prev,
      [provider]: { ...(prev[provider] ?? {}), ...next },
    }));
  };

  const resetProviderAttempt = (provider: string) => {
    attempts.current.get(provider)?.invalidate();
    setStates((prev) => ({ ...prev, [provider]: {} }));
  };

  const completeProviderAuth = (provider: string) => {
    const resetAttempt = attempts.current.begin(provider);
    notifyAuthFilesChanged();
    recordCredentialAdded();
    updateProviderState(provider, {
      url: undefined,
      state: undefined,
      status: 'success',
      awaitingActivation: false,
      error: undefined,
      polling: false,
      cancelling: false,
      cancelError: undefined,
      callbackUrl: '',
      callbackSubmitting: false,
      callbackStatus: undefined,
      callbackError: undefined,
      callbackValidation: undefined,
    });
    // When finished in the background the tile briefly shows "added"; with the dialog open the
    // success view stays until it closes.
    resetAttempt.schedule(() => {
      if (!isFocused(provider)) resetProviderAttempt(provider);
    }, SUCCESS_RESET_DELAY_MS);
  };

  const startPolling = (provider: string, state: string, attempt: OAuthAttempt) => {
    attempt.poll(
      () => oauthApi.getAuthStatus(state, attempt.signal),
      (res) => {
        if (res.status === 'ok') {
          // A completed exchange may precede adoption by the running hub.
          if (provider === 'anthropic' && res.saved && res.adopted === false) {
            updateProviderState(provider, {
              awaitingActivation: true,
              url: undefined,
              callbackUrl: '',
              callbackSubmitting: false,
            });
            return true;
          }
          completeProviderAuth(provider);
          notify(provider, providerText(provider, 'oauth_status_success'), 'success');
        } else if (res.status === 'error') {
          // A terminal provider result consumes the login: its link and callback no longer work.
          // Network failures below leave the active attempt available for manual submission.
          attempt.invalidate();
          updateProviderState(provider, {
            url: undefined,
            userCode: undefined,
            state: undefined,
            callbackUrl: '',
            callbackSubmitting: false,
            callbackStatus: undefined,
            callbackError: undefined,
            callbackValidation: undefined,
          });
          const error =
            provider === 'anthropic' && res.target_mismatch
              ? t(
                  res.target_mismatch === 'organization'
                    ? 'auth_login.claude_wrong_workspace'
                    : res.target_mismatch === 'incomplete'
                      ? 'auth_login.claude_incomplete_identity'
                      : 'auth_login.claude_wrong_account'
                )
              : res.error;
          updateProviderState(provider, { status: 'error', error, polling: false });
          notify(
            provider,
            `${providerText(provider, 'oauth_status_error')} ${error || ''}`,
            'error'
          );
        }
        return res.status === 'wait';
      },
      (err, failures) => {
        if (isTransientPollError(err) && failures < MAX_POLL_FAILURES) return true;
        updateProviderState(provider, {
          status: 'error',
          error: getErrorMessage(err),
          polling: false,
        });
        return false;
      },
      POLL_INTERVAL_MS
    );
  };

  const cancelAuth = async (provider: string) => {
    const state = states[provider]?.state;
    if (provider !== 'devin' || !state || states[provider]?.cancelling) return;
    // Replace the attempt before DELETE so late polls/callback submissions cannot
    // overwrite the cancellation result or a subsequent login.
    const attempt = attempts.current.begin(provider);
    updateProviderState(provider, {
      cancelling: true,
      cancelError: undefined,
      polling: true,
      callbackSubmitting: false,
      callbackStatus: undefined,
      callbackError: undefined,
      callbackValidation: undefined,
    });
    try {
      const result = await oauthApi.cancelSession(state, attempt.signal);
      if (!attempt.isCurrent()) return;
      if (result.cancelled) {
        resetProviderAttempt(provider);
        notify(provider, t('auth_login.devin_oauth_cancelled'), 'success');
        return;
      }
      // A completed or expired session returns cancelled=false. Read its real
      // status rather than claiming cancellation or losing a completed login.
    } catch (err: unknown) {
      if (!attempt.isCurrent()) return;
      const message = getErrorMessage(err);
      updateProviderState(provider, { cancelError: message });
      notify(provider, `${t('auth_login.devin_oauth_cancel_error')} ${message}`, 'error');
    }
    updateProviderState(provider, {
      cancelling: false,
      status: 'waiting',
      error: undefined,
    });
    startPolling(provider, state, attempt);
  };

  const startAuth = async (provider: string, authIndex?: string) => {
    // A network error can stop polling while the server is still waiting. Require
    // explicit cancellation before replacing that Devin session.
    if (provider === 'devin' && states[provider]?.state) return;
    const attempt = attempts.current.begin(provider);
    const proxyPlan = planLoginProxy(loginProxy);
    const resetFields: Partial<ProviderFlowState> = {
      awaitingActivation: false,
      url: undefined,
      userCode: undefined,
      state: undefined,
      cancelling: false,
      cancelError: undefined,
      callbackStatus: undefined,
      callbackError: undefined,
      callbackValidation: undefined,
      callbackUrl: '',
      callbackSubmitting: false,
      proxyUrl: proxyPlan.kind === 'proxy' ? proxyPlan.url : undefined,
    };
    if (proxyPlan.kind === 'invalid') {
      // Never fall back to a login without the requested proxy: fail before any request.
      const message = t('auth_login.login_proxy_invalid');
      setLoginProxyRejected(loginProxy.trim());
      updateProviderState(provider, {
        ...resetFields,
        status: 'error',
        error: message,
        polling: false,
      });
      notify(provider, `${providerText(provider, 'oauth_start_error')} ${message}`, 'error');
      return;
    }
    updateProviderState(provider, {
      ...resetFields,
      status: 'waiting',
      polling: true,
      error: undefined,
    });
    try {
      const res = await oauthApi.startAuth(
        provider,
        attempt.signal,
        proxyPlan.kind === 'proxy'
          ? { proxyUrl: proxyPlan.url, authIndex }
          : authIndex
            ? { authIndex }
            : undefined
      );
      if (!attempt.isCurrent()) return;
      if (!res.state) {
        const message = t('auth_login.missing_state');
        updateProviderState(provider, {
          url: res.url,
          state: undefined,
          status: 'error',
          error: message,
          polling: false,
        });
        notify(provider, message, 'error');
        return;
      }
      updateProviderState(provider, {
        url: res.url,
        userCode: res.user_code,
        state: res.state,
        status: 'waiting',
        polling: true,
      });
      startPolling(provider, res.state, attempt);
    } catch (err: unknown) {
      if (!attempt.isCurrent()) return;
      const proxyRejected = proxyPlan.kind === 'proxy' && isInvalidProxyUrlError(err);
      if (proxyRejected) setLoginProxyRejected(proxyPlan.url);
      const message = proxyRejected ? t('auth_login.login_proxy_invalid') : getErrorMessage(err);
      updateProviderState(provider, { status: 'error', error: message, polling: false });
      notify(
        provider,
        `${providerText(provider, 'oauth_start_error')}${message ? ` ${message}` : ''}`,
        'error'
      );
    }
  };

  const setCallbackInput = (provider: string, value: string) => {
    updateProviderState(provider, {
      callbackUrl: value,
      callbackStatus: undefined,
      callbackError: undefined,
      callbackValidation: undefined,
    });
  };

  const submitCallback = async (provider: string) => {
    const attempt = attempts.current.get(provider);
    if (!attempt?.isCurrent()) return;
    if (
      provider === 'devin' &&
      (states[provider]?.cancelling || states[provider]?.status !== 'waiting')
    ) {
      return;
    }
    const rejectInput = (key: string) =>
      updateProviderState(provider, { callbackValidation: t(key) });
    const callbackInput = (states[provider]?.callbackUrl || '').trim();
    if (!callbackInput) {
      rejectInput(
        provider === 'xai'
          ? 'auth_login.xai_callback_required'
          : 'auth_login.oauth_callback_required'
      );
      return;
    }
    if (provider === 'anthropic') {
      if (states[provider]?.callbackSubmitting || states[provider]?.callbackStatus === 'success')
        return;
      if (!claudeCallbackMatches(callbackInput, states[provider]?.state)) {
        rejectInput('auth_login.claude_stale_callback');
        return;
      }
    }
    if (provider === 'devin') {
      const callbackError = validateDevinCallback(callbackInput, states[provider]?.state);
      if (callbackError) {
        rejectInput(`auth_login.devin_callback_${callbackError}`);
        return;
      }
    }
    const redirectUrl = resolveCallbackUrl(provider, callbackInput, states[provider]?.state);
    if (!redirectUrl) {
      rejectInput(
        provider === 'xai' ? 'auth_login.xai_callback_state_missing' : 'auth_login.missing_state'
      );
      return;
    }
    updateProviderState(provider, {
      callbackSubmitting: true,
      callbackStatus: undefined,
      callbackError: undefined,
      callbackValidation: undefined,
    });
    try {
      await oauthApi.submitCallback(provider, redirectUrl, attempt.signal);
      if (!attempt.isCurrent()) return;
      updateProviderState(provider, {
        callbackSubmitting: false,
        callbackStatus: 'success',
        ...(provider === 'anthropic' ? { callbackUrl: '' } : {}),
      });
      notify(provider, t('auth_login.oauth_callback_success'), 'success');
      // The backend only accepts callbacks for pending logins. If a failed status
      // request stopped polling, resume it so the card can report the outcome.
      const loginState = states[provider]?.state;
      if (loginState && !attempt.isPolling()) {
        updateProviderState(provider, { status: 'waiting', error: undefined, polling: true });
        startPolling(provider, loginState, attempt);
      }
    } catch (err: unknown) {
      if (!attempt.isCurrent()) return;
      const status = getErrorStatus(err);
      const message = getErrorMessage(err);
      const errorMessage =
        status === 404
          ? t('auth_login.oauth_callback_upgrade_hint', {
              defaultValue: 'Please update t3code-proxy or check the connection.',
            })
          : message || undefined;
      updateProviderState(provider, {
        callbackSubmitting: false,
        callbackStatus: 'error',
        callbackError: errorMessage,
      });
      notify(
        provider,
        errorMessage
          ? `${t('auth_login.oauth_callback_error')} ${errorMessage}`
          : t('auth_login.oauth_callback_error'),
        'error'
      );
    }
  };

  /** Closing the dialog dismisses the success view and returns the tile to its initial state. */
  const dismissSuccess = (provider: string) => {
    if (states[provider]?.status === 'success') resetProviderAttempt(provider);
  };

  return {
    states,
    addedCount,
    recordCredentialAdded,
    loginProxy,
    loginProxyRejected,
    setLoginProxy,
    providerText,
    startAuth,
    cancelAuth,
    submitCallback,
    setCallbackInput,
    dismissSuccess,
  };
}
