import { useEffect } from 'react';
import type { AnthropicResetGrantStatus } from '@/services/api/claudeResetGrants';
import type { AuthFileItem } from '@/types';
import { useClaudeResetGrants } from './ClaudeResetGrants';
import { ClaudeResetGrantDialog } from './ClaudeResetGrantDialog';

interface ClaudeUseResetProps {
  file: AuthFileItem;
  /** The listing the account's "Use reset" was offered from; a claim still checks afresh. */
  status: AnthropicResetGrantStatus;
  name: string;
  onClose: () => void;
  /** A claim was answered, or may have been. */
  onSettled: () => void;
}

/** The Claude grant dialog, open for as long as this is mounted. */
export function ClaudeUseReset({ file, status, name, onClose, onSettled }: ClaudeUseResetProps) {
  const reset = useClaudeResetGrants(file, true, false, null, onSettled, status);
  const { open } = reset;
  useEffect(() => {
    if (!open) onClose();
  }, [open, onClose]);
  return (
    <ClaudeResetGrantDialog
      open={open}
      grants={reset.grants}
      selected={reset.selected}
      canRedeemGrant={reset.canRedeemGrant}
      onSelect={reset.selectGrant}
      busy={reset.busy}
      loading={reset.loading}
      pendingGrantId={reset.pendingGrantId}
      message={reset.message}
      name={name}
      onConfirm={() => void reset.confirm()}
      onClose={reset.closeDialog}
    />
  );
}
