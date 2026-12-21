/**
 * Isolated 1-second leaf clock components (`web/src/components/terminal/ElapsedClock.tsx`) (P2-8).
 * Keeps ticking timers out of heavy page roots (`WorkbenchPage`) so the 3000-line
 * workbench tree never reconciles every second!
 */

import { useEffect, useState } from 'react';
import { formatWarmPoolPillLabel } from '../../lib/providers';
import { useSharedSecondTick } from '../../lib/useSharedSecondTick';

function useSecondTick(active: boolean): number {
  return useSharedSecondTick(active);
}

export function formatElapsedClock(totalSeconds: number): string {
  const safe = Math.max(0, Math.floor(totalSeconds));
  const hrs = Math.floor(safe / 3600);
  const mins = Math.floor((safe % 3600) / 60);
  const secs = safe % 60;
  if (hrs > 0) {
    return `${hrs}h ${String(mins).padStart(2, '0')}m ${String(secs).padStart(2, '0')}s`;
  }
  return `${String(mins).padStart(2, '0')}m ${String(secs).padStart(2, '0')}s`;
}

export function ElapsedClock({
  createdAt,
  uptimeSec,
  stopped = false,
}: {
  createdAt?: string;
  uptimeSec: number;
  stopped?: boolean;
}) {
  const nowMs = useSecondTick(!stopped);
  let sec = uptimeSec;
  if (!stopped && createdAt) {
    const createdMs = Date.parse(createdAt);
    if (!Number.isNaN(createdMs)) {
      sec = Math.max(uptimeSec, Math.floor((nowMs - createdMs) / 1000));
    }
  }
  return <>{formatElapsedClock(sec)}</>;
}

export function KeepaliveAgoText({
  lastKeepaliveAt,
  isOfflineDemo = false,
  zh = false,
}: {
  lastKeepaliveAt?: string;
  isOfflineDemo?: boolean;
  zh?: boolean;
}) {
  const nowMs = useSecondTick(Boolean(lastKeepaliveAt));
  if (!lastKeepaliveAt) {
    return <>{zh ? '未知' : 'Unknown'}</>;
  }
  const parsed = Date.parse(lastKeepaliveAt);
  if (Number.isNaN(parsed)) {
    return <>{zh ? '未知' : 'Unknown'}</>;
  }
  let diff = Math.max(0, Math.round((nowMs - parsed) / 1000));
  if (isOfflineDemo) {
    diff = diff % 8;
  }
  return <>{zh ? `${diff}s 前` : `${diff}s ago`}</>;
}

export function WarmPoolCountdownLabel({
  untilIso,
  zh,
}: {
  untilIso?: string;
  zh: boolean;
}) {
  const [nowMs, setNowMs] = useState(() => Date.now());
  useEffect(() => {
    if (!untilIso || typeof window === 'undefined') return;
    setNowMs(Date.now());
    const id = window.setInterval(() => {
      if (typeof document === 'undefined' || document.visibilityState === 'visible') {
        setNowMs(Date.now());
      }
    }, 15_000);
    return () => window.clearInterval(id);
  }, [untilIso]);
  return <>{formatWarmPoolPillLabel(untilIso, zh, nowMs)}</>;
}
