/**
 * Shared helpers for identifying live GPU sessions that can be safely reused
 * in 0 seconds by AI App Store (`AppLaunchDrawer`) and LLM Deployer (`LLMDeployPage`).
 *
 * Mirrors backend `Engine.AttachExistingSession` safety rules:
 *   - Allows manual `workbench-ui` sessions & manually grabbed scarce GPUs
 *   - Allows unlocked (`FREE` / expired lease) or shared warm-pool (`WARM_AVAILABLE`) sessions
 *   - Protects external AI Agent sessions (e.g. `swarm-hunter-*`, `parallaxaudit-*`, `orca:*`)
 *     and sessions already running another App Store / LLM Gateway workload.
 */

import type { RuntimeSession } from '../types';
import { isLLMGatewaySession } from './sessionLabels';

export type SessionReusabilityKind =
  | 'reusable'
  | 'agent_locked'
  | 'app_busy'
  | 'unavailable';

export function isUserInitiatedLeaseHolder(holder?: string | null): boolean {
  const h = (holder || '').trim().toLowerCase();
  return h === 'workbench-ui' || h === 'ui' || h === 'manual';
}

export function isSessionAppStoreBound(sess: RuntimeSession): boolean {
  const holder = (sess.lease_holder || '').trim().toLowerCase();
  const name = (sess.name || '').trim().toLowerCase();
  return holder.startsWith('appstore:') || name.startsWith('app-');
}

export function classifySessionReusability(
  sess: RuntimeSession,
  busyAppSessionIds?: ReadonlySet<string>,
  nowMs: number = Date.now(),
): SessionReusabilityKind {
  if (!sess) {
    return 'unavailable';
  }
  const holder = (sess.lease_holder || '').trim();
  const holderLow = holder.toLowerCase();

  // Never treat active App Store or LLM Gateway sessions (including holder-based leases
  // whose lease_expires_at has elapsed) as reusable.
  if (
    busyAppSessionIds?.has(sess.id) ||
    isSessionAppStoreBound(sess) ||
    isLLMGatewaySession(sess) ||
    holderLow.startsWith('appstore:') ||
    holderLow === 'llmgw'
  ) {
    return 'app_busy';
  }

  if (sess.adopted_external) {
    return 'unavailable';
  }
  if (sess.experiment_id || sess.api_key_id) {
    return 'agent_locked';
  }

  // Respect authoritative backend reuse_eligible === false directly.
  if (sess.reuse_eligible === false) {
    const reason = (sess.reuse_block_reason || '').toLowerCase();
    if (reason.includes('app') || reason.includes('llmgw') || reason.includes('llm')) {
      return 'app_busy';
    }
    if (reason.includes('lease') || reason.includes('agent') || reason.includes('experiment') || reason.includes('api_key')) {
      return 'agent_locked';
    }
    return 'unavailable';
  }

  // Require IDLE status strictly (reject BUSY, PROVISIONING, RECONNECTING, DRAINING, STOPPED, LOST, ZOMBIE_ALERT, ERROR).
  if (sess.status !== 'IDLE') {
    return 'unavailable';
  }
  if (sess.worker?.alive) {
    return 'unavailable';
  }

  const leaseExpMs = sess.lease_expires_at ? Date.parse(sess.lease_expires_at) : NaN;
  const leaseExpired = !Number.isNaN(leaseExpMs) && nowMs >= leaseExpMs;

  if (holder && !leaseExpired && !isUserInitiatedLeaseHolder(holder)) {
    return 'agent_locked';
  }

  return 'reusable';
}

export function describeSessionReuseBlockReason(
  sess: RuntimeSession | null | undefined,
  busyAppSessionIds: ReadonlySet<string> | undefined,
  zh: boolean,
): string {
  if (!sess) {
    return zh
      ? '指定的显卡会话已离线或不存在。'
      : 'The pinned GPU session is no longer active or was not found.';
  }
  if (sess.reuse_eligible === false && sess.reuse_block_reason) {
    return sess.reuse_block_reason;
  }
  const holderLow = (sess.lease_holder || '').trim().toLowerCase();
  if (
    busyAppSessionIds?.has(sess.id) ||
    isSessionAppStoreBound(sess) ||
    isLLMGatewaySession(sess) ||
    holderLow.startsWith('appstore:') ||
    holderLow === 'llmgw'
  ) {
    return zh
      ? '该显卡正在运行应用或大模型推理服务，暂不可复用。'
      : 'This GPU is currently running an app or LLM service and cannot be reused.';
  }
  if (sess.adopted_external) {
    return zh
      ? '该会话为外部托管 Colab 实例，不支持直接复用。'
      : 'External adopted Colab sessions cannot be reused directly.';
  }
  if (sess.experiment_id) {
    return zh
      ? '该显卡正被分片实验任务占用。'
      : 'This GPU is bound to a sharded experiment.';
  }
  if (sess.api_key_id) {
    return zh
      ? '该显卡归属于外部 API Key 租户，已隔离保护。'
      : 'This GPU belongs to a scoped API key tenant and is protected.';
  }
  if (sess.worker?.alive) {
    return zh
      ? '该显卡仍有正在执行的后台计算进程。'
      : 'This GPU still has an active compute worker running.';
  }
  if (sess.status !== 'IDLE') {
    return zh
      ? `该显卡当前状态为 ${sess.status}（仅 IDLE 空闲状态可安全复用）。`
      : `This GPU is currently ${sess.status} (only IDLE sessions can be safely reused).`;
  }
  if (holderLow && !isUserInitiatedLeaseHolder(holderLow)) {
    return zh
      ? `该显卡正由 ${sess.lease_holder} 独占锁定中。`
      : `This GPU is exclusively locked by ${sess.lease_holder}.`;
  }
  return zh ? '该显卡当前暂不可复用。' : 'This GPU is currently ineligible for reuse.';
}

export function partitionLiveSessionsForReuse(
  sessions: RuntimeSession[],
  busyAppSessionIds?: ReadonlySet<string>,
): {
  reusable: RuntimeSession[];
  agentLockedCount: number;
  appBusyCount: number;
} {
  const nowMs = Date.now();
  const reusable: RuntimeSession[] = [];
  let agentLockedCount = 0;
  let appBusyCount = 0;

  for (const s of sessions) {
    const kind = classifySessionReusability(s, busyAppSessionIds, nowMs);
    if (kind === 'reusable') {
      reusable.push(s);
    } else if (kind === 'agent_locked') {
      agentLockedCount += 1;
    } else if (kind === 'app_busy') {
      appBusyCount += 1;
    }
  }

  // Prioritize manually-grabbed workbench-ui cards & warm-held scarce GPUs at the top!
  reusable.sort((a, b) => {
    const score = (x: RuntimeSession) => {
      let sc = 0;
      if (isUserInitiatedLeaseHolder(x.lease_holder)) sc += 100;
      if (x.warm_pool_held) sc += 50;
      if (x.accelerator === 'G4' || x.accelerator === 'H100' || x.accelerator === 'A100') sc += 20;
      return sc;
    };
    const diff = score(b) - score(a);
    if (diff !== 0) return diff;
    return Date.parse(b.created_at || '') - Date.parse(a.created_at || '');
  });

  return { reusable, agentLockedCount, appBusyCount };
}

export function getReusableSessionTag(
  sess: RuntimeSession,
  zh: boolean,
): { label: string; tone: 'emerald' | 'amber' | 'sky' } {
  const warmAvailable =
    sess.lease_state === 'WARM_AVAILABLE' ||
    (sess.warm_pool_held &&
      (!sess.warm_pool_until || Number.isNaN(Date.parse(sess.warm_pool_until)) || Date.parse(sess.warm_pool_until) > Date.now()));
  if (isUserInitiatedLeaseHolder(sess.lease_holder) && warmAvailable) {
    return {
      label: zh ? '刚抢到 · 专享保活中' : 'Freshly Grabbed · Warm Held',
      tone: 'emerald',
    };
  }
  if (isUserInitiatedLeaseHolder(sess.lease_holder)) {
    return {
      label: zh ? '工作台手动显卡 · 可直连' : 'Workbench GPU · Ready',
      tone: 'emerald',
    };
  }
  if (warmAvailable) {
    return {
      label: zh ? '热池待命 · 0 秒接力' : 'Warm Pool · 0s Handoff',
      tone: 'amber',
    };
  }
  return {
    label: zh ? '空闲就绪 · 可复用' : 'Idle · Reusable',
    tone: 'sky',
  };
}

const PENDING_REUSE_SESSION_KEY = 'colabhive.pendingReuseSessionId';

/** Stores a session_id for smooth handoff from Workbench -> App Store / LLM Deployer. */
export function setPendingReuseSessionId(sessionId: string | null): void {
  if (typeof window === 'undefined') return;
  try {
    if (!sessionId) {
      window.sessionStorage.removeItem(PENDING_REUSE_SESSION_KEY);
    } else {
      window.sessionStorage.setItem(PENDING_REUSE_SESSION_KEY, sessionId);
    }
  } catch {
    // Ignore storage errors
  }
}

/** Strips `?session_id=` from window.location without disturbing other params or hash. */
export function clearRequestedReuseSessionIdFromUrl(): void {
  if (typeof window === 'undefined') return;
  try {
    const url = new URL(window.location.href);
    if (!url.searchParams.has('session_id')) return;
    url.searchParams.delete('session_id');
    const nextSearch = url.searchParams.toString();
    const nextUrl = `${url.pathname}${nextSearch ? `?${nextSearch}` : ''}${url.hash}`;
    window.history.replaceState(window.history.state, '', nextUrl);
  } catch {
    // Ignore History API restrictions
  }
}

/**
 * Single-consume read of `?session_id=...` from URL or pending handoff storage.
 * Always clears BOTH `sessionStorage` and `?session_id=` from the URL so locale
 * changes, refreshes, or subsequent clean navigations never resurrect a stale pin.
 */
export function readRequestedReuseSessionId(): string | null {
  if (typeof window === 'undefined') return null;
  let fromQuery: string | null = null;
  try {
    const params = new URLSearchParams(window.location.search);
    fromQuery = params.get('session_id')?.trim() || null;
  } catch {
    fromQuery = null;
  }
  let fromStore: string | null = null;
  try {
    fromStore = window.sessionStorage.getItem(PENDING_REUSE_SESSION_KEY)?.trim() || null;
    if (fromStore) {
      window.sessionStorage.removeItem(PENDING_REUSE_SESSION_KEY);
    }
  } catch {
    // Storage access may be restricted; never drop a valid URL `?session_id=` pin.
  }
  if (fromQuery) {
    clearRequestedReuseSessionIdFromUrl();
    return fromQuery;
  }
  if (fromStore) {
    return fromStore;
  }
  return null;
}

/** Generates a unique client correlation ID for app launch operations. */
export function generateLaunchOpId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `lop_${crypto.randomUUID()}`;
  }
  return `lop_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
}
