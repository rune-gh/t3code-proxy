import { expect, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';
import { createInstance } from 'i18next';
import en from '@/i18n/locales/en.json';
import { claudeCallbackMatches } from '@/features/oauth/claudeRecovery';
import { OAuthFlowDialog } from '@/features/oauth/components/OAuthFlowDialog';

test('Claude callbacks must belong to the current sign-in attempt', () => {
  const callback = 'http://localhost:54545/callback?code=test&state=current';
  expect(claudeCallbackMatches(callback, 'current')).toBe(true);
  expect(claudeCallbackMatches(callback, 'new')).toBe(false);
  expect(claudeCallbackMatches(callback + '&state=other', 'current')).toBe(false);
  expect(claudeCallbackMatches(callback, undefined)).toBe(false);
  expect(claudeCallbackMatches('unrelated text', 'current')).toBe(false);
});

test('failed Claude recovery identifies the selected account and offers a fresh login', async () => {
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: { en: { translation: en } } });
  const markup = renderToStaticMarkup(
    createElement(
      I18nextProvider,
      { i18n },
      createElement(OAuthFlowDialog, {
        open: true,
        providerId: 'anthropic',
        heading: { title: 'Claude', caption: 'Sign in', icon: '' },
        state: { status: 'error', error: en.auth_login.claude_wrong_workspace },
        recovery: { label: 'selected@example.test', startSeparate: () => {} },
        text: (suffix: string) => i18n.t(`auth_login.anthropic_${suffix}`),
        supportsCallback: true,
        onStart: () => {},
        onCancel: () => {},
        onCallbackChange: () => {},
        onCallbackSubmit: () => {},
        onViewAuthFiles: () => {},
        onClose: () => {},
      })
    )
  );
  expect(markup).toContain('selected@example.test');
  expect(markup).toContain(en.auth_login.claude_wrong_workspace);
  expect(markup).toContain(en.auth_login.restart_login);
  expect(markup).toContain(en.auth_login.claude_separate);
  expect(markup).not.toContain('<input');
});
