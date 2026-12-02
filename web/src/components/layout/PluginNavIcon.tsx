import { useState } from 'react';
import { IconSidebarPlugins } from '@/components/ui/icons';

export function PluginNavIcon({ src, size }: { src: string; size: number }) {
  const [failed, setFailed] = useState(false);
  return src && !failed ? (
    <img src={src} alt="" onError={() => setFailed(true)} />
  ) : (
    <IconSidebarPlugins size={size} />
  );
}
