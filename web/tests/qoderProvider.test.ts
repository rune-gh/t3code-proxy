import { describe, expect, test } from 'bun:test';
import { getAuthFileIcon } from '@/features/authFiles/constants';
import { HISTORY_ONLY_PROVIDERS } from '@/features/quota/constants';
import { formatPlanName } from '@/features/quota/poolPrefs';
import enLocale from '@/i18n/locales/en.json';
import { TYPE_COLORS } from '@/utils/quota/constants';

describe('Qoder provider', () => {
  test('is a quota tab fed by the recorded history alone', () => {
    // Qoder accounts are personal access tokens the panel cannot read live.
    expect(HISTORY_ONLY_PROVIDERS).toContain('qoder');
    expect(enLocale.auth_files.filter_qoder).toBe('Qoder');
  });

  test('has inlined light and dark icons and quota colors', () => {
    const light = getAuthFileIcon('qoder', 'light');
    const dark = getAuthFileIcon('qoder', 'dark');
    expect(light).toBeTruthy();
    expect(dark).toBeTruthy();
    expect(dark).not.toBe(light);
    expect(String(light)).not.toContain('cdn.agentclientprotocol.com');
    expect(TYPE_COLORS.qoder.light).toBeDefined();
    expect(TYPE_COLORS.qoder.dark).toBeDefined();
  });

  test('names Qoder plans as Qoder does', () => {
    expect(formatPlanName('Ultra')).toBe('Ultra');
    expect(formatPlanName('Pro+')).toBe('Pro+');
  });
});
