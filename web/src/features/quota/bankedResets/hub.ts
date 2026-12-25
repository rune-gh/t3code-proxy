/** Hub calls every provider's reset redemption shares. */

import type { AuthFileItem } from '@/types';
import { authFilesApi } from '@/services/api';
import { normalizeAuthIndex } from '@/utils/authIndex';

export const requireAuthIndex = (file: AuthFileItem): string => {
  const authIndex = normalizeAuthIndex(file['auth_index'] ?? file.authIndex);
  if (!authIndex) throw new Error('This account has no auth index; reload the account list.');
  return authIndex;
};

/**
 * After a reset is spent, let the hub route to the account again. False when it
 * could not, including when the connection changed: another hub's cooldown is
 * never touched.
 */
export async function clearHubCooldown(
  authIndex: string,
  assertConnection: () => void
): Promise<boolean> {
  try {
    assertConnection();
    const cleared = await authFilesApi.resetCooldown(authIndex);
    assertConnection();
    return cleared.status === 'ok' && cleared.auth_index === authIndex;
  } catch {
    return false;
  }
}
