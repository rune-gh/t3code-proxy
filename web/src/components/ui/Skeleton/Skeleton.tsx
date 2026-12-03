import type { CSSProperties, HTMLAttributes } from 'react';
import styles from './Skeleton.module.scss';

interface SkeletonProps extends HTMLAttributes<HTMLDivElement> {
  width?: number | string;
  height?: number | string;
  rounded?: number | string;
  /** Sit inside a line of text (label, value) so the line keeps its text height. */
  inline?: boolean;
}

export function Skeleton({
  width,
  height,
  rounded,
  inline = false,
  className,
  style,
  ...rest
}: SkeletonProps) {
  const merged: CSSProperties = {
    ...style,
    width: width ?? style?.width,
    height: height ?? style?.height,
    borderRadius: rounded ?? style?.borderRadius,
  };
  const cls = [styles.skeleton, inline && styles.inline, className].filter(Boolean).join(' ');
  return <div className={cls} style={merged} aria-hidden="true" {...rest} />;
}
