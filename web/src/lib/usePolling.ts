/**
 * Visibility-aware, in-flight guarded polling hook (`web/src/lib/usePolling.ts`) (P2-5, P2-6).
 * Prevents overlapping slow requests, pauses when the tab/flyout is hidden, and runs an
 * immediate refresh when the document transitions back to visible.
 */

import { useEffect, useRef } from 'react';

export interface UsePollingOptions {
  intervalMs: number;
  enabled?: boolean;
  visibleOnly?: boolean;
  immediate?: boolean;
  refreshOnVisible?: boolean;
}

export function usePolling(
  fn: (seq: number) => Promise<void> | void,
  {
    intervalMs,
    enabled = true,
    visibleOnly = true,
    immediate = false,
    refreshOnVisible = true,
  }: UsePollingOptions,
): void {
  const fnRef = useRef(fn);
  fnRef.current = fn;
  const seqRef = useRef(0);

  useEffect(() => {
    if (!enabled || intervalMs <= 0 || typeof window === 'undefined') {
      return;
    }
    let disposed = false;
    let inFlight = false;
    let activeSeq = 0;

    const tick = () => {
      if (disposed || inFlight) return;
      if (visibleOnly && typeof document !== 'undefined' && document.visibilityState !== 'visible') {
        return;
      }
      const seq = ++seqRef.current;
      activeSeq = seq;
      inFlight = true;
      void (async () => {
        try {
          await fnRef.current(seq);
        } catch {
          // Swallow polling callback errors so polling continues on subsequent ticks
        } finally {
          if (activeSeq === seq) {
            inFlight = false;
          }
        }
      })();
    };

    if (immediate) {
      tick();
    }
    const timer = window.setInterval(tick, intervalMs);
    const onVisChange = () => {
      if (refreshOnVisible && document.visibilityState === 'visible') {
        tick();
      }
    };
    if (visibleOnly && typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisChange);
    }
    return () => {
      disposed = true;
      activeSeq = -1;
      inFlight = false;
      window.clearInterval(timer);
      if (visibleOnly && typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisChange);
      }
    };
  }, [enabled, intervalMs, visibleOnly, immediate, refreshOnVisible]);
}
