import { useTranslation } from 'react-i18next';
import { DropdownMenu, DropdownMenuItem } from '@/components/ui/DropdownMenu';
import { IconGripVertical } from '@/components/ui/icons';
import styles from './PoolAccountsTable.module.scss';

interface AccountGripProps {
  label: string;
  position: number;
  count: number;
  disabled: boolean;
  onStart: () => void;
  onEnd: () => void;
  onStep: (delta: number) => void;
}

export function AccountGrip({
  label,
  position,
  count,
  disabled,
  onStart,
  onEnd,
  onStep,
}: AccountGripProps) {
  const { t } = useTranslation();
  const hint = t('quota_accounts.order_handle', { label, position: position + 1, count });
  return (
    <DropdownMenu
      align="start"
      ariaLabel={hint}
      trigger={
        <button
          type="button"
          className={styles.handle}
          draggable={!disabled}
          disabled={disabled}
          aria-label={hint}
          title={hint}
          aria-keyshortcuts="ArrowUp ArrowDown"
          onDragStart={(event) => {
            event.dataTransfer.effectAllowed = 'move';
            event.dataTransfer.setData('text/plain', String(position + 1));
            const row = event.currentTarget.closest('tr');
            if (row) event.dataTransfer.setDragImage(row, 20, row.offsetHeight / 2);
            onStart();
          }}
          onDragEnd={onEnd}
          onKeyDown={(event) => {
            if (event.key === 'ArrowUp' || event.key === 'ArrowDown') {
              event.preventDefault();
              onStep(event.key === 'ArrowUp' ? -1 : 1);
            }
          }}
        >
          <IconGripVertical size={16} aria-hidden="true" />
        </button>
      }
    >
      <DropdownMenuItem disabled={disabled || position === 0} onSelect={() => onStep(-1)}>
        {t('quota_accounts.order_up')}
      </DropdownMenuItem>
      <DropdownMenuItem disabled={disabled || position === count - 1} onSelect={() => onStep(1)}>
        {t('quota_accounts.order_down')}
      </DropdownMenuItem>
    </DropdownMenu>
  );
}
