import type { ReactNode } from 'react';

interface StableLabelProps {
  /** Every label this control can show; the widest sets its width. */
  labels: readonly string[];
  /** The label to show now (one of `labels`). */
  active: string;
  /** Optional element before the label (an icon), outside the stacked text. */
  icon?: ReactNode;
}

/**
 * A label that swaps text in place ("Hide emails" / "Show emails", "Copy" /
 * "Copied") without changing the control's width: every alternative is laid
 * out in the same grid cell and only the active one is visible, so nothing
 * next to the control moves when it is clicked.
 */
export function StableLabel({ labels, active, icon }: StableLabelProps) {
  return (
    <>
      {icon}
      <span className="stable-label">
        {labels.map((label) => (
          <span
            key={label}
            className={label === active ? undefined : 'stable-label-ghost'}
            aria-hidden={label === active ? undefined : true}
          >
            {label}
          </span>
        ))}
      </span>
    </>
  );
}
