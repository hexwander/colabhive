/**
 * Unified SSH GPU / CPU-only node display state helper (`web/src/lib/sshNodeState.ts`)
 *
 * Single source of truth across AccountPool, Observatory, TrayPopover, and AppShell
 * so disabled / unreachable / expired / 0-GPU CPU-only SSH hosts never show conflicting
 * health badges or misleading 100% green rings (P1-8, P2-10).
 */

import type { Account } from '../types';
import type { QuotaRingTone, SemanticTone } from '../components/ui/primitives';
import { getSSHRentalExpiryStatus, getSSHSlotCounts, isAccountHealthCritical } from './providers';

export type SSHNodeDisplayKind =
  | 'unreachable'
  | 'expired'
  | 'disabled'
  | 'cpu_only'
  | 'busy'
  | 'ready';

export interface SSHNodeDisplayState {
  kind: SSHNodeDisplayKind;
  schedulable: boolean;
  tone: SemanticTone;
  ringTone: QuotaRingTone;
  badgeText: string;
  shortBadgeText: string;
  ringPct: number;
  ringLabel: string;
  barPct: number;
  barTone: 'emerald' | 'amber' | 'coral' | 'sky';
  healthReason: string;
  isHostKeyMismatch: boolean;
  totalSlots: number;
  freeSlots: number;
  busySlots: number;
}

export function getSSHNodeDisplayState(acc: Account, zh: boolean): SSHNodeDisplayState {
  const sc = getSSHSlotCounts(acc);
  const expiry = getSSHRentalExpiryStatus(acc.provider_meta?.rental_expires_at, zh);
  const health = String(acc.health || '').toUpperCase();
  const healthReason = (acc.health_reason || '').trim();
  const isHostKeyMismatch = /host\s*key|fingerprint|mismatch|tofu/i.test(healthReason);

  const meta = acc.provider_meta;
  const ramFreePct =
    meta?.ram_total_gb && meta.ram_total_gb > 0 && meta.ram_free_gb != null
      ? Math.max(0, Math.min(100, Math.round((meta.ram_free_gb / meta.ram_total_gb) * 100)))
      : 100;

  // 1. Expired rental or EXPIRED health
  if (health === 'EXPIRED' || expiry.expired) {
    return {
      kind: 'expired',
      schedulable: false,
      tone: 'coral',
      ringTone: 'coral',
      badgeText: zh ? '租期已到期' : 'Rental Expired',
      shortBadgeText: zh ? '已到期' : 'Expired',
      ringPct: 0,
      ringLabel: '0%',
      barPct: 0,
      barTone: 'coral',
      healthReason: healthReason || (zh ? 'SSH 租期已到期，已停止自动调度' : 'SSH rental expired'),
      isHostKeyMismatch: false,
      totalSlots: sc.total,
      freeSlots: 0,
      busySlots: sc.busy,
    };
  }

  // 2. Unreachable / critical health (including TOFU host-key mismatch)
  if (health === 'UNREACHABLE' || isAccountHealthCritical(health)) {
    return {
      kind: 'unreachable',
      schedulable: false,
      tone: 'coral',
      ringTone: 'coral',
      badgeText: isHostKeyMismatch
        ? zh
          ? '指纹变更'
          : 'Key Changed'
        : zh
          ? '主机失联'
          : 'Unreachable',
      shortBadgeText: isHostKeyMismatch ? (zh ? '指纹变更' : 'Key Diff') : zh ? '失联' : 'Offline',
      ringPct: 0,
      ringLabel: '!',
      barPct: 0,
      barTone: 'coral',
      healthReason,
      isHostKeyMismatch,
      totalSlots: sc.total,
      freeSlots: 0,
      busySlots: sc.busy,
    };
  }

  // 3. Manually disabled / paused
  if (!acc.enabled || health === 'PAUSED_MANUAL') {
    return {
      kind: 'disabled',
      schedulable: false,
      tone: 'neutral',
      ringTone: 'neutral',
      badgeText: zh ? '已停用' : 'Disabled',
      shortBadgeText: zh ? '停用' : 'Paused',
      ringPct: 0,
      ringLabel: sc.total > 0 ? `${sc.free}/${sc.total}` : 'CPU',
      barPct: 0,
      barTone: 'sky',
      healthReason,
      isHostKeyMismatch: false,
      totalSlots: sc.total,
      freeSlots: 0,
      busySlots: sc.busy,
    };
  }

  // 4. Healthy 0-GPU CPU-only Linux host (P2-10)
  if (sc.total <= 0) {
    const tone: SemanticTone = expiry.urgent ? 'coral' : expiry.warning ? 'amber' : 'sky';
    return {
      kind: 'cpu_only',
      schedulable: true,
      tone,
      ringTone: expiry.urgent ? 'coral' : 'sky',
      badgeText: expiry.hasExpiry ? expiry.badgeText : zh ? '纯 CPU 节点' : 'CPU-Only',
      shortBadgeText: 'CPU',
      ringPct: ramFreePct,
      ringLabel: meta?.cpu_cores ? `${meta.cpu_cores}C` : 'CPU',
      barPct: ramFreePct,
      barTone: expiry.urgent ? 'coral' : 'sky',
      healthReason,
      isHostKeyMismatch: false,
      totalSlots: 0,
      freeSlots: 0,
      busySlots: 0,
    };
  }

  // 5. Healthy GPU host — all busy vs ready
  const freePct = Math.round((sc.free / sc.total) * 100);
  if (sc.free <= 0) {
    return {
      kind: 'busy',
      schedulable: true,
      tone: expiry.urgent ? 'coral' : 'amber',
      ringTone: expiry.urgent ? 'coral' : 'amber',
      badgeText: expiry.hasExpiry ? expiry.badgeText : zh ? '全卡忙碌' : 'All Busy',
      shortBadgeText: zh ? '全忙' : 'Busy',
      ringPct: 0,
      ringLabel: `0/${sc.total}`,
      barPct: 0,
      barTone: expiry.urgent ? 'coral' : 'amber',
      healthReason,
      isHostKeyMismatch: false,
      totalSlots: sc.total,
      freeSlots: 0,
      busySlots: sc.busy,
    };
  }

  return {
    kind: 'ready',
    schedulable: true,
    tone: expiry.urgent ? 'coral' : expiry.warning ? 'amber' : 'emerald',
    ringTone: expiry.urgent ? 'coral' : expiry.warning ? 'amber' : 'emerald',
    badgeText: expiry.hasExpiry ? expiry.badgeText : zh ? '多卡就绪' : 'Ready',
    shortBadgeText: zh ? '就绪' : 'Ready',
    ringPct: freePct,
    ringLabel: `${sc.free}/${sc.total}`,
    barPct: freePct,
    barTone: expiry.urgent ? 'coral' : expiry.warning ? 'amber' : 'emerald',
    healthReason,
    isHostKeyMismatch: false,
    totalSlots: sc.total,
    freeSlots: sc.free,
    busySlots: sc.busy,
  };
}
