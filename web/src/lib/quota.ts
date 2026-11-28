/**
 * Shared Quota & Tier Defaults (`web/src/lib/quota.ts`) — eliminates duplicate
 * cycle-CU / max-VM / percentage calculators across Observatory, AccountPool & AppShell (D-2).
 */

import type { Account, SubscriptionTier } from '../types';
import { getAccountProvider } from './providers';
import { getSSHNodeDisplayState } from './sshNodeState';

export function defaultCycleCuForTier(tier: SubscriptionTier): number {
  switch (tier) {
    case 'AI_ULTRA':
      return 2500;
    case 'PRO_PLUS':
      return 500;
    case 'PRO':
    case 'PAYG':
    default:
      return 100;
  }
}

export function defaultMaxVmsForTier(tier: SubscriptionTier): number {
  switch (tier) {
    case 'AI_ULTRA':
      return 4;
    case 'PRO_PLUS':
      return 2;
    case 'PRO':
      return 2;
    case 'PAYG':
      return 2;
    default:
      return 1;
  }
}

export function computeAccountCycleTotal(account: Account): number {
  const ref =
    account.reference_cycle_cu > 0
      ? account.reference_cycle_cu
      : defaultCycleCuForTier(account.subscription_tier);
  return Math.max(ref, account.paid_cu_balance, 1);
}

export function computeAccountCycleMax(account: Account): number {
  return Math.max(
    computeAccountCycleTotal(account),
    account.guardrails?.min_reserve_cu || 0,
    1,
  );
}

export function computeAccountRemainPct(account: Account): number {
  const prov = getAccountProvider(account);
  if (prov === 'ssh') {
    return getSSHNodeDisplayState(account, false).ringPct;
  }
  if (prov === 'unknown') {
    return 0;
  }
  if (account.subscription_tier === 'FREE' && account.paid_cu_balance <= 0) {
    const freeCu = Math.max(0, account.free_quota?.remaining_free_cu ?? 0);
    return Math.max(0, Math.min(100, (freeCu / 15) * 100));
  }
  const cycleMax = computeAccountCycleMax(account);
  const usable = account.is_contributor
    ? Math.max(
        0,
        account.schedulable_cu ??
          account.paid_cu_balance - (account.guardrails?.min_reserve_cu || 0),
      )
    : Math.max(0, account.paid_cu_balance);
  return Math.max(0, Math.min(100, (usable / cycleMax) * 100));
}
