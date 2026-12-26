import { describe, expect, test } from 'bun:test';
import {
  applyAuthFileWebsockets,
  readAuthFileWebsockets,
} from '../src/features/authFiles/constants';
import {
  buildAuthFileFieldsPatch,
  type PrefixProxyEditorState,
} from '../src/features/authFiles/hooks/useAuthFilesPrefixProxyEditor';

const patchAfterSwitching = (
  providerKey: string,
  json: Record<string, unknown>,
  websockets: boolean
) =>
  buildAuthFileFieldsPatch(
    {
      json,
      providerKey,
      prefix: '',
      proxyUrl: '',
      priority: '',
      weight: '',
      note: '',
      excludedModelsText: '',
      headersText: '',
      websockets,
      websocketsTouched: true,
    } as PrefixProxyEditorState,
    (key) => key
  ).websockets;

describe('auth-file WebSockets switch', () => {
  test('shows what the hub does, not only what the file says', () => {
    expect(readAuthFileWebsockets('codex', {})).toBe(true);
    expect(readAuthFileWebsockets('codex', { websockets: null })).toBe(true);
    expect(readAuthFileWebsockets('codex', { websockets: false })).toBe(false);
    expect(readAuthFileWebsockets('codex', { websockets: 'true' })).toBe(true);
    expect(readAuthFileWebsockets('codex', { use_siwc: true })).toBe(false);
    expect(readAuthFileWebsockets('codex', { base_url: 'https://gateway.example' })).toBe(false);
    expect(readAuthFileWebsockets('xai', {})).toBe(false);
    expect(readAuthFileWebsockets('xai', { websockets: true })).toBe(true);
  });

  test('off is written down, and on returns a Codex login to the default', () => {
    expect(patchAfterSwitching('codex', {}, false)).toBe(false);
    expect(patchAfterSwitching('codex', { websockets: true }, false)).toBe(false);
    expect(patchAfterSwitching('codex', { websockets: false }, true)).toBeNull();
    expect(patchAfterSwitching('codex', { websockets: true }, true)).toBeUndefined();
    expect(patchAfterSwitching('codex', {}, true)).toBeUndefined();
  });

  test('accounts without the default keep an explicit value', () => {
    expect(patchAfterSwitching('xai', {}, true)).toBe(true);
    expect(patchAfterSwitching('xai', { websockets: true }, false)).toBe(false);
    expect(patchAfterSwitching('codex', { use_siwc: true }, true)).toBe(true);
  });

  test('null removes the field from the previewed file', () => {
    expect(applyAuthFileWebsockets({ websocket: true, websockets: false }, null)).toEqual({});
    expect(applyAuthFileWebsockets({}, false)).toEqual({ websockets: false });
  });
});
