/**
 * Account Pool display ordering & scheduling visibility helpers.
 *
 * Guarantees three invariants:
 *   1. Scheduling-active accounts ALWAYS appear ahead of paused/disabled/critical
 *      non-scheduling accounts (cancelled accounts automatically sink to the bottom).
 *   2. Users can drag-and-drop cards to customize their display order (persisted in
 *      localStorage, preserving hidden/filtered accounts' relative positions).
 *   3. Users can toggle hiding non-scheduling accounts cleanly (persisted in localStorage).
 */

import type { Account } from '../types';
import { getAccountProvider, getSSHRentalExpiryStatus, isAccountHealthCritical } from './providers';

const ORDER_STORAGE_KEY = 'colabhive.accountPool.cardOrder.v1';
const HIDE_NON_SCHEDULING_KEY = 'colabhive.accountPool.hideNonScheduling.v1';

/** Pure helper checking client-side SSH rental expiry without treating busy GPUs as disabled. */
export function isSSHRentalExpired(acc: Account, nowMs: number = Date.now()): boolean {
  if (getAccountProvider(acc) !== 'ssh') return false;
  const iso = acc.provider_meta?.rental_expires_at;
  if (!iso) return false;
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return false;
  return ts <= nowMs;
}

/**
 * Returns true when an account's scheduling toggle is ON (`acc.enabled === true`).
 *
 * Enabled accounts ALWAYS remain in the primary Account Pool partition and are
 * never hidden by "Hide non-scheduling accounts" — even when temporarily reporting
 * full load (`MAX_CONCURRENCY`), rate-limit cooldown, proxy errors (`PROXY_ERROR`),
 * or sign-in expiration (`AUTH_EXPIRED`), so users can immediately see and resolve
 * issues rather than having active accounts disappear from view.
 */
export function isAccountEnabledInPool(acc: Account): boolean {
  return Boolean(acc.enabled);
}

/**
 * Returns true when an account is currently healthy & ready to accept new scheduling probes:
 * - Enabled switch is ON (`acc.enabled === true`)
 * - Not manually/cap/window paused
 * - Not in a critical error health state (expired/revoked/quarantined/unreachable/etc.)
 * - For SSH nodes, rental has not expired client-side (note: "all GPUs busy" remains scheduling!)
 *
 * Accounts in `ACTIVE_WORKING`, `HEALTHY`, `MAX_CONCURRENCY`, `COOLDOWN_RATE_LIMIT`,
 * or `QUOTA_LOW_FREE_ONLY` while enabled are still actively participating in the pool.
 */
export function isAccountScheduling(acc: Account): boolean {
  if (!acc.enabled) return false;
  const h = String(acc.health || '').toUpperCase();
  if (
    h === 'PAUSED_MANUAL' ||
    h === 'PAUSED_CAP_REACHED' ||
    h === 'PAUSED_SCHEDULE_WINDOW'
  ) {
    return false;
  }
  if (isAccountHealthCritical(h)) return false;
  if (getAccountProvider(acc) === 'ssh') {
    const expiry = getSSHRentalExpiryStatus(acc.provider_meta?.rental_expires_at, false);
    if (expiry.expired) return false;
  }
  return true;
}

export function loadAccountOrder(): string[] {
  if (typeof window === 'undefined') return [];
  try {
    const raw = window.localStorage.getItem(ORDER_STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    const seen = new Set<string>();
    const out: string[] = [];
    for (const item of parsed) {
      if (typeof item === 'string' && item.trim() && !seen.has(item)) {
        seen.add(item);
        out.push(item);
      }
    }
    return out;
  } catch {
    return [];
  }
}

export function saveAccountOrder(orderIds: string[]): void {
  if (typeof window === 'undefined') return;
  try {
    if (orderIds.length === 0) {
      window.localStorage.removeItem(ORDER_STORAGE_KEY);
    } else {
      window.localStorage.setItem(ORDER_STORAGE_KEY, JSON.stringify(orderIds));
    }
  } catch {
    // Ignore storage quota / privacy mode errors
  }
}

export function loadHideNonScheduling(): boolean {
  if (typeof window === 'undefined') return false;
  try {
    return window.localStorage.getItem(HIDE_NON_SCHEDULING_KEY) === '1';
  } catch {
    return false;
  }
}

export function saveHideNonScheduling(hide: boolean): void {
  if (typeof window === 'undefined') return;
  try {
    window.localStorage.setItem(HIDE_NON_SCHEDULING_KEY, hide ? '1' : '0');
  } catch {
    // Ignore storage quota / privacy mode errors
  }
}

/**
 * Splits accounts into `[scheduling, nonScheduling]` partitions, each ordered
 * by the user's saved drag order (`customOrder`), with newly added accounts
 * preserving their natural incoming order at the end of their partition.
 */
export function partitionAndSortAccounts(
  accounts: Account[],
  customOrder: string[],
): { scheduling: Account[]; nonScheduling: Account[] } {
  const rankMap = new Map<string, number>();
  customOrder.forEach((id, idx) => {
    rankMap.set(id, idx);
  });

  const naturalIndex = new Map<string, number>();
  accounts.forEach((a, idx) => {
    naturalIndex.set(a.id, idx);
  });

  const compare = (a: Account, b: Account): number => {
    const ra = rankMap.get(a.id);
    const rb = rankMap.get(b.id);
    if (ra !== undefined && rb !== undefined) return ra - rb;
    if (ra !== undefined) return -1;
    if (rb !== undefined) return 1;
    return (naturalIndex.get(a.id) ?? 0) - (naturalIndex.get(b.id) ?? 0);
  };

  const scheduling: Account[] = [];
  const nonScheduling: Account[] = [];
  for (const acc of accounts) {
    if (isAccountEnabledInPool(acc)) {
      scheduling.push(acc);
    } else {
      nonScheduling.push(acc);
    }
  }

  scheduling.sort(compare);
  nonScheduling.sort(compare);
  return { scheduling, nonScheduling };
}

/**
 * Reorders `draggedId` relative to `targetId` (`before` | `after`) inside a
 * visible group (`visibleGroupIds`), while preserving the relative slots of all
 * other accounts (e.g. currently filtered-out or opposite-partition accounts).
 */
export function reorderAccountIds(
  allAccountIds: string[],
  currentCustomOrder: string[],
  visibleGroupIds: string[],
  draggedId: string,
  targetId: string,
  position: 'before' | 'after',
): string[] {
  if (!draggedId || !targetId || draggedId === targetId) {
    return currentCustomOrder;
  }
  if (!visibleGroupIds.includes(draggedId) || !visibleGroupIds.includes(targetId)) {
    return currentCustomOrder;
  }

  // 1. Build complete baseline order covering every known account ID
  const baseline: string[] = [];
  const seen = new Set<string>();
  const allSet = new Set(allAccountIds);
  for (const id of currentCustomOrder) {
    if (allSet.has(id) && !seen.has(id)) {
      seen.add(id);
      baseline.push(id);
    }
  }
  for (const id of allAccountIds) {
    if (!seen.has(id)) {
      seen.add(id);
      baseline.push(id);
    }
  }

  // 2. Reorder only the visible group list
  const withoutDragged = visibleGroupIds.filter((id) => id !== draggedId);
  const targetIdx = withoutDragged.indexOf(targetId);
  if (targetIdx === -1) return baseline;
  const insertIdx = position === 'before' ? targetIdx : targetIdx + 1;
  const nextGroupOrder = [
    ...withoutDragged.slice(0, insertIdx),
    draggedId,
    ...withoutDragged.slice(insertIdx),
  ];

  // 3. Splice the reordered group back into its exact slots in baseline
  const groupSet = new Set(visibleGroupIds);
  let cursor = 0;
  return baseline.map((id) => (groupSet.has(id) ? nextGroupOrder[cursor++] : id));
}
