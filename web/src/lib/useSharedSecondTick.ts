/**
 * Shared singleton 1-second clock hook (`web/src/lib/useSharedSecondTick.ts`).
 *
 * Replaces dozens of per-card / per-clock `window.setInterval(..., 1000)` timers
 * across Workbench, Grab Queue, and ElapsedClock with a single visibility-aware
 * interval that automatically stops when the page is hidden or has 0 subscribers.
 */

import { useEffect, useState } from 'react';

type Listener = (nowMs: number) => void;

const listeners = new Set<Listener>();
let timerId: number | null = null;
let visBound = false;
let currentNowMs = Date.now();

function broadcastTick() {
  if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
    return;
  }
  currentNowMs = Date.now();
  listeners.forEach((fn) => {
    try {
      fn(currentNowMs);
    } catch {
      // Isolate individual subscriber errors
    }
  });
}

function handleVisibilityChange() {
  if (typeof document === 'undefined') return;
  if (document.visibilityState === 'visible') {
    if (listeners.size > 0 && timerId === null) {
      broadcastTick();
      timerId = window.setInterval(broadcastTick, 1000);
    }
  } else if (timerId !== null) {
    window.clearInterval(timerId);
    timerId = null;
  }
}

function ensureRunning() {
  if (typeof window === 'undefined') return;
  if (!visBound && typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', handleVisibilityChange);
    visBound = true;
  }
  if (
    timerId === null &&
    (typeof document === 'undefined' || document.visibilityState === 'visible')
  ) {
    timerId = window.setInterval(broadcastTick, 1000);
  }
}

function maybeStop() {
  if (listeners.size > 0) return;
  if (timerId !== null && typeof window !== 'undefined') {
    window.clearInterval(timerId);
    timerId = null;
  }
  if (visBound && typeof document !== 'undefined') {
    document.removeEventListener('visibilitychange', handleVisibilityChange);
    visBound = false;
  }
}

export function useSharedSecondTick(active: boolean): number {
  const [nowMs, setNowMs] = useState<number>(() => Date.now());

  useEffect(() => {
    if (!active || typeof window === 'undefined') return;
    setNowMs(Date.now());
    const listener: Listener = (ts) => setNowMs(ts);
    listeners.add(listener);
    ensureRunning();
    return () => {
      listeners.delete(listener);
      maybeStop();
    };
  }, [active]);

  return nowMs;
}
