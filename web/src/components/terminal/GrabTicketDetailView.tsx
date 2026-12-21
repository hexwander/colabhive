/**
 * Interactive Right-Pane Live Inspector for a selected Background GPU Grab Ticket.
 *
 * Replaces the raw, unreadable card-only view with:
 *   1. Clear breadcrumb + 1-click return to live GPU sessions
 *   2. Hero status header with safe 2-step cancel / 1-click jump to session / 1-click requeue
 *   3. 3-stage visual pipeline stepper (Queued -> Single-Flight Probing -> Warm Locked)
 *   4. 4-tile Stardust telemetry strip with isolated 1s leaf timers & CircularQuotaRing
 *   5. Human-readable Chinese/English wait diagnosis + collapsible raw backend diagnostics
 *   6. Ticket constraint spec sheet + live pool capacity context
 */

import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  ArrowLeft,
  ArrowLeftRight,
  ArrowRight,
  Bot,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Copy,
  Flame,
  Info,
  Lock,
  Plus,
  Radar,
  RotateCcw,
  Server,
  ShieldCheck,
  Sparkles,
  Terminal as TerminalIcon,
  Unlock,
  X,
} from 'lucide-react';
import type { Account, GPUGrabTicket, RuntimeSession } from '../../types';
import {
  filterSupportedPoolAccounts,
  getAccountProvider,
  getSSHSlotCounts,
} from '../../lib/providers';
import { isAccountScheduling } from '../../lib/accountOrder';
import {
  ActionButton,
  CircularQuotaRing,
  InsetWell,
  SegmentedQuotaBar,
  StatusPill,
  cn,
} from '../ui';
import { getAcceleratorCssColor } from './workbenchMockData';
import {
  computeGrabTimingSnapshot,
  formatDurationShort,
  formatPriorityMeta,
  getGrabTicketTitle,
  humanizeGrabTicket,
  isGrabTicketActive,
  isTicketLargeVRAMFallbackUnlockable,
} from './grabQueueHelpers';

function useDetailSecondTick(active: boolean): number {
  const [nowMs, setNowMs] = useState(() => Date.now());
  useEffect(() => {
    if (!active || typeof window === 'undefined') return;
    setNowMs(Date.now());
    const id = window.setInterval(() => {
      if (typeof document === 'undefined' || document.visibilityState === 'visible') {
        setNowMs(Date.now());
      }
    }, 1000);
    return () => window.clearInterval(id);
  }, [active]);
  return nowMs;
}

function formatClockTimestamp(iso?: string, isZh = true): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString(isZh ? 'zh-CN' : 'en-US', {
    hour12: false,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
}

// ============================================================================
// Isolated Live Telemetry Grid (1s ticking leaf so parent stays zero-re-render)
// ============================================================================

function GrabDetailLiveTelemetry({
  ticket,
  isZh,
}: {
  ticket: GPUGrabTicket;
  isZh: boolean;
}) {
  const active = isGrabTicketActive(ticket);
  const nowMs = useDetailSecondTick(active);
  const snap = computeGrabTimingSnapshot(ticket, nowMs);
  const isProbing = ticket.status === 'PROBING';
  const isReady = ticket.status === 'READY';
  const priorityMeta = formatPriorityMeta(ticket.priority, isZh);

  const probeBarPct = isReady
    ? 100
    : isProbing
      ? 100
      : snap.nextProbeSec > 0
        ? Math.max(8, Math.min(96, Math.round(((45 - Math.min(45, snap.nextProbeSec)) / 45) * 100)))
        : 92;

  const waitRingTone =
    snap.budgetRemainingPct <= 15
      ? 'coral'
      : snap.budgetRemainingPct <= 35
        ? 'amber'
        : 'emerald';

  return (
    <InsetWell padding="sm">
      <div className="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-2.5">
        {/* Tile 1: Queue Position & Priority */}
        <div className="min-w-0 flex flex-col justify-between rounded-[14px] border border-line-faint bg-surface-2 px-3.5 py-3 shadow-[var(--shadow-control)]">
          <div className="flex items-start justify-between gap-2">
            <div className="min-w-0">
              <div className="text-[11.5px] font-medium text-fg-muted">
                {isZh ? '队列顺位' : 'Queue Rank'}
              </div>
              <div className="ch-num mt-0.5 text-[16px] font-semibold text-fg">
                {active
                  ? `#${ticket.queue_position || 1}`
                  : isReady
                    ? isZh
                      ? '已出队'
                      : 'Done'
                    : '—'}
              </div>
            </div>
            <StatusPill size="xs" tone={priorityMeta.tone} mono>
              {priorityMeta.shortLabel}
            </StatusPill>
          </div>
          <div className="mt-2.5">
            <SegmentedQuotaBar
              value={isReady ? 100 : active ? Math.max(20, 100 - ((ticket.queue_position || 1) - 1) * 18) : 0}
              segments={12}
              tone={isReady ? 'emerald' : isProbing ? 'sky' : 'amber'}
            />
          </div>
          <div className="ch-num mt-1.5 truncate text-[11px] text-fg-muted">
            {isZh
              ? `${priorityMeta.label} · ${ticket.caller_group || '默认分组'}`
              : `${priorityMeta.label} · ${ticket.caller_group || 'default'}`}
          </div>
        </div>

        {/* Tile 2: Probe Cadence & Live Countdown */}
        <div className="min-w-0 flex flex-col justify-between rounded-[14px] border border-line-faint bg-surface-2 px-3.5 py-3 shadow-[var(--shadow-control)]">
          <div className="flex items-start justify-between gap-2">
            <div className="min-w-0">
              <div className="text-[11.5px] font-medium text-fg-muted">
                {isZh ? '探测进度' : 'Probe Cadence'}
              </div>
              <div className="ch-num mt-0.5 text-[16px] font-semibold text-fg">
                {isZh ? `第 ${ticket.attempts} 次` : `Try #${ticket.attempts}`}
              </div>
            </div>
            <StatusPill
              size="xs"
              tone={isReady ? 'emerald' : isProbing ? 'sky' : active ? 'amber' : 'neutral'}
              dot={isProbing}
              pulse={isProbing}
              mono
            >
              {isReady
                ? isZh
                  ? '已命中'
                  : 'Hit'
                : isProbing
                  ? isZh
                    ? '探测中'
                    : 'Probing'
                  : active
                    ? snap.nextProbeSec > 0
                      ? isZh
                        ? `${snap.nextProbeSec}s 后`
                        : `in ${snap.nextProbeSec}s`
                      : isZh
                        ? '即将探测'
                        : 'Due now'
                    : isZh
                      ? '已结束'
                      : 'Ended'}
            </StatusPill>
          </div>

          <div className="mt-2.5">
            {isProbing ? (
              <div className="h-[6px] w-full ui-probe-track">
                <div className="ui-probe-sweep-bar" />
              </div>
            ) : (
              <SegmentedQuotaBar
                value={probeBarPct}
                segments={12}
                tone={isReady ? 'emerald' : active ? 'amber' : 'sky'}
              />
            )}
          </div>

          <div className="ch-num mt-1.5 truncate text-[11px] text-fg-muted">
            {isProbing
              ? isZh
                ? '正在请求空闲账号分配节点…'
                : 'Requesting allocation on eligible account…'
              : active
                ? isZh
                  ? '15s–45s 指数退避 · 单飞防风控'
                  : '15–45s jittered backoff · single-flight'
                : isZh
                  ? `最后更新 ${formatClockTimestamp(ticket.updated_at, isZh)}`
                  : `Updated ${formatClockTimestamp(ticket.updated_at, isZh)}`}
          </div>
        </div>

        {/* Tile 3: Elapsed Wait vs Timeout Budget */}
        <div className="min-w-0 flex flex-col justify-between rounded-[14px] border border-line-faint bg-surface-2 px-3.5 py-3 shadow-[var(--shadow-control)]">
          <div className="flex items-center justify-between gap-2">
            <div className="min-w-0">
              <div className="text-[11.5px] font-medium text-fg-muted">
                {isZh ? '已等待 / 窗口上限' : 'Waited / Window'}
              </div>
              <div className="ch-num mt-0.5 text-[15px] font-semibold text-fg whitespace-nowrap">
                {formatDurationShort(snap.elapsedSec, isZh)}
                <span className="text-[11.5px] font-normal text-fg-muted">
                  {' / '}
                  {ticket.max_wait_min}m
                </span>
              </div>
            </div>
            <CircularQuotaRing
              value={active ? snap.budgetRemainingPct : isReady ? 100 : 0}
              size={36}
              strokeWidth={3.4}
              tone={isReady ? 'emerald' : active ? waitRingTone : 'neutral'}
            />
          </div>

          <div className="mt-2.5">
            <SegmentedQuotaBar
              value={active ? snap.budgetUsedPct : 100}
              segments={12}
              tone={isReady ? 'emerald' : waitRingTone === 'coral' ? 'coral' : 'amber'}
            />
          </div>

          <div className="ch-num mt-1.5 truncate text-[11px] text-fg-muted">
            {active
              ? isZh
                ? `剩余窗口 ${formatDurationShort(snap.remainingBudgetSec, isZh)}（${formatClockTimestamp(ticket.expires_at, isZh)} 止）`
                : `${formatDurationShort(snap.remainingBudgetSec, isZh)} left (until ${formatClockTimestamp(ticket.expires_at, isZh)})`
              : isZh
                ? `入队时间 ${formatClockTimestamp(ticket.created_at, isZh)}`
                : `Queued at ${formatClockTimestamp(ticket.created_at, isZh)}`}
          </div>
        </div>

        {/* Tile 4: Zero CU Burn & Warm Pool Shield */}
        <div className="min-w-0 flex flex-col justify-between rounded-[14px] border border-line-faint bg-surface-2 px-3.5 py-3 shadow-[var(--shadow-control)]">
          <div className="flex items-start justify-between gap-2">
            <div className="min-w-0">
              <div className="text-[11.5px] font-medium text-fg-muted">
                {isZh ? '排队消耗' : 'Queue Cost'}
              </div>
              <div
                className="ch-num mt-0.5 text-[16px] font-semibold"
                style={{ color: 'var(--emerald-text)' }}
              >
                0.00 CU
              </div>
            </div>
            <StatusPill size="xs" tone="emerald" icon={<ShieldCheck />}>
              {isZh ? '零扣费' : 'Free Wait'}
            </StatusPill>
          </div>

          <div className="mt-2.5">
            <SegmentedQuotaBar value={100} segments={12} tone="emerald" />
          </div>

          <div className="ch-num mt-1.5 truncate text-[11px] text-fg-muted">
            {ticket.hold_warm_min
              ? isZh
                ? `抢到后热池保活 ${ticket.hold_warm_min} 分钟防回收`
                : `Warm-held ${ticket.hold_warm_min}m once acquired`
              : isZh
                ? '抢到后自动锁定分配给当前任务'
                : 'Auto-locked to caller once acquired'}
          </div>
        </div>
      </div>
    </InsetWell>
  );
}

// ============================================================================
// Main GrabTicketDetailView Component
// ============================================================================

export interface GrabTicketDetailViewProps {
  ticket: GPUGrabTicket;
  accounts: Account[];
  liveSessions: RuntimeSession[];
  cancelling: boolean;
  requeueing: boolean;
  unlockingFallback?: boolean;
  isZh: boolean;
  onCancel: () => void;
  onRequeue: () => void;
  onEnableFallback?: () => void;
  onJumpToSession: (sessionId: string) => void;
  onDeployApp?: (sessionId: string) => void;
  onDeployLLM?: (sessionId: string) => void;
  onBackToSessions: () => void;
  onOpenSubmitModal: () => void;
  onNavigateAccounts?: () => void;
}

export function GrabTicketDetailView({
  ticket,
  accounts,
  liveSessions,
  cancelling,
  requeueing,
  unlockingFallback = false,
  isZh,
  onCancel,
  onRequeue,
  onEnableFallback,
  onJumpToSession,
  onDeployApp,
  onDeployLLM,
  onBackToSessions,
  onOpenSubmitModal,
  onNavigateAccounts,
}: GrabTicketDetailViewProps) {
  const [showRawDetails, setShowRawDetails] = useState(false);
  const [copiedId, setCopiedId] = useState(false);
  const [confirmCancel, setConfirmCancel] = useState(false);
  const confirmTimerRef = useRef<number | null>(null);

  const active = isGrabTicketActive(ticket);
  const isProbing = ticket.status === 'PROBING';
  const isReady = ticket.status === 'READY';
  const isFailed = ticket.status === 'FAILED';

  // AGY-05: Preserve showRawDetails & confirmCancel across QUEUED <-> PROBING transitions!
  // Reset only when ticket.id changes or ticket leaves active status.
  useEffect(() => {
    if (confirmTimerRef.current !== null) {
      window.clearTimeout(confirmTimerRef.current);
      confirmTimerRef.current = null;
    }
    setConfirmCancel(false);
    setShowRawDetails(ticket.status === 'FAILED');
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ticket.id]);

  useEffect(() => {
    if (ticket.status === 'FAILED') {
      setShowRawDetails(true);
    }
  }, [ticket.status]);

  useEffect(() => {
    if (!active) {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
        confirmTimerRef.current = null;
      }
      setConfirmCancel(false);
    }
  }, [active]);

  useEffect(() => {
    return () => {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
    };
  }, []);

  const human = useMemo(() => humanizeGrabTicket(ticket, isZh), [ticket, isZh]);
  const title = getGrabTicketTitle(ticket);
  const tierColor = getAcceleratorCssColor(ticket.assigned_gpu || ticket.accelerator);

  // Quick pool situational context from already-loaded state (AGY-19: count actual schedulable GPU slots for SSH)
  const poolContext = useMemo(() => {
    const schedulableAccs = filterSupportedPoolAccounts(accounts).filter(isAccountScheduling);
    const sameGpuLive = liveSessions.filter((s) => s.accelerator === ticket.accelerator);
    const warmHeldCount = liveSessions.filter((s) => s.warm_pool_held).length;
    const freeSlotsTotal = schedulableAccs.reduce((sum, a) => {
      if (getAccountProvider(a) === 'ssh') {
        return sum + getSSHSlotCounts(a).free;
      }
      const cap = a.max_concurrent_vms ?? 2;
      const used = a.active_assignments ?? 0;
      return sum + Math.max(0, cap - used);
    }, 0);
    return {
      enabledCount: schedulableAccs.length,
      sameGpuCount: sameGpuLive.length,
      warmHeldCount,
      freeSlotsTotal,
    };
  }, [accounts, liveSessions, ticket.accelerator]);

  const handleCopyId = async () => {
    if (!navigator.clipboard?.writeText) return;
    try {
      await navigator.clipboard.writeText(ticket.id);
      setCopiedId(true);
      window.setTimeout(() => setCopiedId(false), 1600);
    } catch {
      // Ignore clipboard failures
    }
  };

  const handleCancelClick = () => {
    if (cancelling) return;
    if (!confirmCancel) {
      setConfirmCancel(true);
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
      confirmTimerRef.current = window.setTimeout(() => {
        setConfirmCancel(false);
        confirmTimerRef.current = null;
      }, 4000);
      return;
    }
    if (confirmTimerRef.current !== null) {
      window.clearTimeout(confirmTimerRef.current);
      confirmTimerRef.current = null;
    }
    setConfirmCancel(false);
    onCancel();
  };

  // 3-step pipeline states
  const step1Done = true;
  const step2State: 'done' | 'active' | 'pending' | 'failed' = isReady
    ? 'done'
    : isFailed
      ? 'failed'
      : active
        ? 'active'
        : 'pending';
  const step3State: 'done' | 'pending' = isReady ? 'done' : 'pending';

  const specItems: Array<{ label: string; value: React.ReactNode }> = [
    {
      label: isZh ? '目标显卡 & 策略' : 'Target GPU & Lock',
      value: (
        <span className="inline-flex items-center gap-1.5">
          <span
            className="w-2 h-2 rounded-full shrink-0"
            style={{ backgroundColor: tierColor }}
          />
          <span className="font-semibold text-fg">{ticket.accelerator}</span>
          <span className="text-fg-muted">·</span>
          <span>
            {ticket.strict_gpu
              ? isZh
                ? '严格锁定不降级'
                : 'Strict (no downgrade)'
              : ticket.auto_fallback && (ticket.min_vram_gb ?? 0) >= 40
                ? isZh
                  ? '大显存互降级（G4/H100 ↔ A100 ≥40GB，不降 L4/T4）'
                  : 'Large-VRAM fallback (G4/H100 ↔ A100 ≥40GB, never L4/T4)'
                : ticket.auto_fallback
                  ? isZh
                    ? '缺卡允许降级'
                    : 'Auto fallback allowed'
                  : isZh
                    ? '仅目标型号'
                    : 'Target tier'}
          </span>
        </span>
      ),
    },
    {
      label: isZh ? '算力来源限制' : 'Provider Scope',
      value: ticket.provider
        ? ticket.provider === 'ssh'
          ? isZh
            ? '仅 SSH 显卡节点'
            : 'SSH GPU nodes only'
          : 'Google Colab'
        : ticket.allow_external_fallback
          ? isZh
            ? 'Colab 优先（允许 SSH 兜底）'
            : 'Colab first (SSH fallback allowed)'
          : isZh
            ? '仅 Google Colab 算力池'
            : 'Google Colab pool',
    },
    {
      label: isZh ? '探测账号范围' : 'Account Selector',
      value: ticket.account_selector
        ? ticket.account_selector
        : isZh
          ? '全池智能轮询（自动避开冷却/满载账号）'
          : 'Auto-routed across healthy pool',
    },
    {
      label: isZh ? '调用方 / 租约归属' : 'Caller / Lease Holder',
      value: ticket.shared_pool
        ? isZh
          ? '🔓 共享给所有 Agent（不锁卡 · 公共热池）'
          : 'Shared with all Agents (unlocked public pool)'
        : ticket.lease_holder || ticket.caller_group || ticket.caller_name
          ? [ticket.caller_group, ticket.lease_holder].filter(Boolean).join(' · ')
          : isZh
            ? '工作台手动提交'
            : 'Workbench UI',
    },
    {
      label: isZh ? '任务备注' : 'Lease Task',
      value: ticket.lease_task || ticket.name || '—',
    },
    {
      label: isZh ? '抢卡成功后热池保活' : 'Post-Grab Warm Shield',
      value: ticket.hold_warm_min
        ? ticket.shared_pool
          ? isZh
            ? `公共热池保活 ${ticket.hold_warm_min} 分钟（不锁卡，任意 Agent 0ms 领用）`
            : `Public warm pool for ${ticket.hold_warm_min}m (unlocked for any Agent)`
          : isZh
            ? `自动热池锁定 ${ticket.hold_warm_min} 分钟（防止未接管被回收）`
            : `Auto warm-pool lock for ${ticket.hold_warm_min}m`
        : isZh
          ? '默认保护'
          : 'Default protection',
    },
  ];

  return (
    <div className="space-y-5 ui-anim-fade">
      {/* Top Context Bar */}
      <div className="flex flex-wrap items-center justify-between gap-2 pb-3 border-b border-line-faint">
        <div className="flex items-center gap-2 text-[12px] text-fg-muted min-w-0">
          {liveSessions.length > 0 && (
            <button
              type="button"
              onClick={onBackToSessions}
              className="inline-flex items-center gap-1 px-2.5 py-1 rounded-full border border-line-faint bg-surface-1 hover:bg-surface-2 hover:border-line-strong text-fg-secondary hover:text-fg text-[11.5px] font-medium transition-colors cursor-pointer shrink-0"
            >
              <ArrowLeft className="w-3.5 h-3.5" />
              <span>{isZh ? '返回在跑实例' : 'Back to Sessions'}</span>
            </button>
          )}
          <span className="inline-flex items-center gap-1.5 truncate">
            <Radar className="w-3.5 h-3.5 shrink-0 text-[var(--amber)]" />
            <span>{isZh ? '后台抢卡队列详情' : 'Grab Queue Inspector'}</span>
          </span>
        </div>

        <button
          type="button"
          onClick={() => void handleCopyId()}
          className="ch-num inline-flex items-center gap-1.5 px-2.5 py-1 rounded-full text-[11px] text-fg-muted hover:text-fg bg-surface-1 hover:bg-surface-2 border border-line-faint transition-colors cursor-pointer"
          title={isZh ? '复制排队工单 ID' : 'Copy grab ticket ID'}
        >
          <span>{ticket.id}</span>
          {copiedId ? (
            <Check className="w-3 h-3 text-[var(--emerald)]" />
          ) : (
            <Copy className="w-3 h-3" />
          )}
        </button>
      </div>

      {/* Hero Header */}
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="space-y-2 min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <h2
              className="ui-title text-[18px] sm:text-[20px] font-semibold text-fg truncate"
              title={title}
            >
              {title}
            </h2>

            <span
              className="ch-num inline-flex items-center gap-1.5 h-[24px] px-2.5 rounded-full text-[11.5px] font-semibold border bg-surface-2 text-fg"
              style={{ borderColor: 'var(--border-subtle)' }}
            >
              <span
                className="w-2 h-2 rounded-full shrink-0"
                style={{ backgroundColor: tierColor }}
              />
              {ticket.assigned_gpu || ticket.accelerator}
            </span>

            <StatusPill
              tone={human.tone}
              dot={active || isReady}
              pulse={isProbing}
            >
              {human.reasonTag}
            </StatusPill>

            {ticket.caller_group && ticket.caller_group !== 'default' && (
              <StatusPill tone="sky" icon={<Bot />} mono>
                {ticket.caller_group}
              </StatusPill>
            )}

            {ticket.shared_pool && (
              <StatusPill tone="emerald" icon={<Unlock />}>
                {isZh ? '共享给所有 Agent' : 'Shared Pool'}
              </StatusPill>
            )}

            {ticket.strict_gpu ? (
              <StatusPill tone="neutral" icon={<Lock />}>
                {isZh ? '严格锁卡' : 'Strict GPU'}
              </StatusPill>
            ) : ticket.auto_fallback && (ticket.min_vram_gb ?? 0) >= 40 ? (
              <StatusPill tone="sky" icon={<ArrowLeftRight />}>
                {isZh ? '大显存互降级 (≥40G)' : '≥40G Auto-Fallback'}
              </StatusPill>
            ) : null}
          </div>

          <p className="text-[13px] text-fg-secondary leading-relaxed">
            {human.headline}
          </p>
        </div>

        {/* Primary Action Cluster */}
        <div className="flex flex-wrap items-center gap-2 shrink-0">
          {isReady && ticket.session_id ? (
            <>
              {onDeployApp && (
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<Sparkles />}
                  onClick={() => onDeployApp(ticket.session_id!)}
                >
                  {isZh ? '用此卡部署应用' : 'Deploy App'}
                </ActionButton>
              )}
              {onDeployLLM && (
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<Bot />}
                  onClick={() => onDeployLLM(ticket.session_id!)}
                >
                  {isZh ? '部署大模型' : 'Deploy LLM'}
                </ActionButton>
              )}
              <ActionButton
                variant="primary"
                size="md"
                icon={<TerminalIcon />}
                onClick={() => onJumpToSession(ticket.session_id!)}
              >
                {isZh ? '进入已抢到的 GPU 终端 →' : 'Open Acquired GPU →'}
              </ActionButton>
            </>
          ) : active ? (
            <>
              {isTicketLargeVRAMFallbackUnlockable(ticket) && onEnableFallback && (
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<ArrowLeftRight />}
                  loading={unlockingFallback}
                  disabled={unlockingFallback}
                  onClick={onEnableFallback}
                  title={
                    isZh
                      ? '原地解除单卡锁死，允许在 G4 / H100 / A100 (80G/40G) 间自动互降级（保底 ≥40GB，绝不降到 L4/T4，保留原 ticket_id 与 P0 顺位）'
                      : 'Unlock strict lock in-place to allow G4 / H100 ↔ A100 (80G/40G) fallback with ≥40GB floor'
                  }
                >
                  {isZh ? '允许大显存互降级 (→A100)' : 'Allow ≥40G Fallback'}
                </ActionButton>
              )}
              <ActionButton
                variant="secondary"
                size="md"
                icon={<Plus />}
                onClick={onOpenSubmitModal}
              >
                {isZh ? '再排一张卡' : 'Queue Another'}
              </ActionButton>
              <ActionButton
                variant={confirmCancel ? 'coral' : 'danger'}
                size="md"
                icon={<X />}
                loading={cancelling}
                disabled={cancelling}
                onClick={handleCancelClick}
              >
                {confirmCancel
                  ? isZh
                    ? '再次点击确认取消'
                    : 'Click Again to Cancel'
                  : isZh
                    ? '取消排队（0 CU）'
                    : 'Cancel Grab (0 CU)'}
              </ActionButton>
            </>
          ) : (
            <ActionButton
              variant="primary"
              size="md"
              icon={<RotateCcw />}
              loading={requeueing}
              disabled={requeueing}
              onClick={onRequeue}
            >
              {isZh ? '用相同配置重新排队' : 'Requeue Same Config'}
            </ActionButton>
          )}
        </div>
      </div>

      {/* 3-Stage Visual Pipeline Stepper */}
      <div className="grid grid-cols-1 md:grid-cols-3 gap-2.5">
        <PipelineStepCard
          stepNum={1}
          title={isZh ? '进入礼貌队列' : 'Queued Fairly'}
          desc={
            isZh
              ? `顺位 #${ticket.queue_position || 1} · 多端公平调度 + 防饥饿提权`
              : `Rank #${ticket.queue_position || 1} · Fair-share & aging`
          }
          state={step1Done ? 'done' : 'pending'}
        />
        <PipelineStepCard
          stepNum={2}
          title={isProbing ? (isZh ? '全池单飞探测中' : 'Probing Pool Now') : (isZh ? '多账号礼貌探测' : 'Polite Pool Probing')}
          desc={
            isZh
              ? `已探测 ${ticket.attempts} 轮 · 每账号单飞防封禁`
              : `${ticket.attempts} probes · 1 in-flight per account`
          }
          state={step2State}
        />
        <PipelineStepCard
          stepNum={3}
          title={
            isReady
              ? isZh
                ? '抢卡成功已就绪'
                : 'GPU Acquired'
              : ticket.shared_pool
                ? isZh
                  ? '公共热池共享'
                  : 'Shared Warm Pool'
                : isZh
                  ? '热池锁定接力'
                  : 'Warm-Pool Lock'
          }
          desc={
            isReady && ticket.session_id
              ? ticket.shared_pool
                ? isZh
                  ? `实例 ${ticket.session_id} 已开放给所有 Agent`
                  : `Session ${ticket.session_id} open to all Agents`
                : isZh
                  ? `实例 ${ticket.session_id} 已锁定`
                  : `Session ${ticket.session_id} locked`
              : ticket.shared_pool
                ? isZh
                  ? `抢到后进公共热池保活 ${ticket.hold_warm_min || 20}m（不锁卡）`
                  : `Public warm pool ${ticket.hold_warm_min || 20}m (unlocked)`
                : isZh
                  ? `抢到后自动保活 ${ticket.hold_warm_min || 20}m 防回收`
                  : `Auto-held ${ticket.hold_warm_min || 20}m once grabbed`
          }
          state={step3State}
        />
      </div>

      {/* 4-Tile Stardust Live Telemetry Strip */}
      <GrabDetailLiveTelemetry ticket={ticket} isZh={isZh} />

      {/* Humanized Diagnostic & Actionable Advice Banner */}
      <div
        data-tone={human.tone}
        className="rounded-2xl border p-4 space-y-3"
        style={{
          backgroundColor: 'var(--tone-soft)',
          borderColor: 'var(--tone-border)',
        }}
      >
        <div className="flex items-start gap-2.5">
          <span className="mt-0.5 shrink-0" style={{ color: 'var(--tone-fg)' }}>
            {isReady ? (
              <Sparkles className="w-4 h-4" />
            ) : isFailed ? (
              <AlertTriangle className="w-4 h-4" />
            ) : (
              <Info className="w-4 h-4" />
            )}
          </span>
          <div className="min-w-0 space-y-1">
            <div className="text-[13px] font-semibold" style={{ color: 'var(--tone-fg)' }}>
              {isReady
                ? isZh
                  ? '显卡已准备就绪'
                  : 'Your GPU is ready'
                : isFailed
                  ? isZh
                    ? '为什么中止了排队？'
                    : 'Why did this grab stop?'
                  : active
                    ? isZh
                      ? '当前状态解读与调度说明'
                      : 'Why is this ticket waiting?'
                    : isZh
                      ? '排队结果说明'
                      : 'Queue summary'}
            </div>
            <p className="text-[12.5px] leading-relaxed text-fg-secondary">
              {human.advice}
            </p>
          </div>
        </div>

        {/* Collapsible Raw Backend Diagnostics for power users */}
        {(ticket.status_message || ticket.last_error) && (
          <div className="pt-2 border-t" style={{ borderColor: 'var(--tone-border)' }}>
            <button
              type="button"
              onClick={() => setShowRawDetails((v) => !v)}
              className="inline-flex items-center gap-1.5 text-[11.5px] font-medium text-fg-secondary hover:text-fg transition-colors cursor-pointer"
            >
              {showRawDetails ? (
                <ChevronDown className="w-3.5 h-3.5" />
              ) : (
                <ChevronRight className="w-3.5 h-3.5" />
              )}
              <span>
                {isZh ? '查看底层调度状态与原始返回日志' : 'View raw scheduler status & error details'}
              </span>
            </button>

            {showRawDetails && (
              <div className="mt-2.5 rounded-xl bg-surface-2/90 border border-line-faint p-3 space-y-2 text-[11.5px] font-mono ch-num">
                {ticket.status_message && (
                  <div>
                    <div className="text-[10.5px] font-sans font-medium text-fg-muted mb-0.5">
                      status_message
                    </div>
                    <div className="text-fg break-words">{ticket.status_message}</div>
                  </div>
                )}
                {ticket.last_error && (
                  <div className="pt-1.5 border-t border-line-faint">
                    <div className="text-[10.5px] font-sans font-medium text-[var(--coral-text)] mb-0.5">
                      last_error
                    </div>
                    <div className="text-[var(--coral-text)] break-words">{ticket.last_error}</div>
                  </div>
                )}
                <div className="pt-1.5 border-t border-line-faint flex flex-wrap gap-x-4 gap-y-1 text-[10.5px] text-fg-muted">
                  <span>created: {formatClockTimestamp(ticket.created_at, isZh)}</span>
                  <span>updated: {formatClockTimestamp(ticket.updated_at, isZh)}</span>
                  <span>expires: {formatClockTimestamp(ticket.expires_at, isZh)}</span>
                </div>
              </div>
            )}
          </div>
        )}
      </div>

      {/* Ticket Spec Sheet */}
      <InsetWell
        padding="md"
        label={isZh ? '排队配置与约束条件' : 'Grab Ticket Configuration'}
      >
        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-x-5 gap-y-3.5">
          {specItems.map((item) => (
            <div key={item.label} className="min-w-0 space-y-0.5">
              <div className="text-[11px] font-medium text-fg-muted">{item.label}</div>
              <div className="text-[12.5px] text-fg break-words">{item.value}</div>
            </div>
          ))}
        </div>
      </InsetWell>

      {/* Pool Situational Context Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-line-faint bg-surface-1/75 px-4 py-3 text-[12px]">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-fg-secondary">
          <span className="inline-flex items-center gap-1.5 font-medium text-fg">
            <Server className="w-3.5 h-3.5 text-fg-muted" />
            <span>{isZh ? '当前算力池态势' : 'Live Pool Context'}</span>
          </span>
          <span className="ch-num">
            {isZh ? `启用账号 ${poolContext.enabledCount} 个` : `${poolContext.enabledCount} enabled accounts`}
          </span>
          <span className="ch-num">
            {isZh
              ? `估算空闲槽位 ${poolContext.freeSlotsTotal} 个`
              : `${poolContext.freeSlotsTotal} est. free slots`}
          </span>
          <span className="ch-num">
            {isZh
              ? `在跑 ${ticket.accelerator} ${poolContext.sameGpuCount} 台`
              : `${poolContext.sameGpuCount} live ${ticket.accelerator}`}
          </span>
          {poolContext.warmHeldCount > 0 && (
            <span className="ch-num inline-flex items-center gap-1 text-[var(--amber-text)] font-medium">
              <Flame className="w-3 h-3" />
              {isZh ? `${poolContext.warmHeldCount} 台热池待接力` : `${poolContext.warmHeldCount} warm-held`}
            </span>
          )}
        </div>

        {onNavigateAccounts && (
          <button
            type="button"
            onClick={onNavigateAccounts}
            className="inline-flex items-center gap-1 text-[11.5px] font-semibold text-fg hover:underline cursor-pointer shrink-0"
          >
            <span>{isZh ? '前往账号池扩容 / 检查冷却' : 'Manage Account Pool'}</span>
            <ArrowRight className="w-3.5 h-3.5" />
          </button>
        )}
      </div>
    </div>
  );
}

// ============================================================================
// Pipeline Step Sub-Card
// ============================================================================

function PipelineStepCard({
  stepNum,
  title,
  desc,
  state,
}: {
  stepNum: number;
  title: string;
  desc: string;
  state: 'done' | 'active' | 'pending' | 'failed';
}) {
  return (
    <div
      className={cn(
        'rounded-2xl border px-3.5 py-3 flex items-start gap-2.5 transition-all',
        state === 'active'
          ? 'bg-surface-2 shadow-[var(--shadow-control)]'
          : state === 'done'
            ? 'bg-surface-2/80 border-line-faint'
            : 'bg-surface-1/60 border-line-faint opacity-80',
      )}
      style={
        state === 'active'
          ? { borderColor: 'var(--sky-border)' }
          : state === 'done'
            ? { borderColor: 'var(--emerald-border)' }
            : state === 'failed'
              ? { borderColor: 'var(--coral-border)' }
              : undefined
      }
    >
      <div
        className="mt-0.5 w-5 h-5 rounded-full flex items-center justify-center shrink-0 text-[10.5px] font-mono font-semibold"
        style={{
          backgroundColor:
            state === 'done'
              ? 'var(--emerald-soft)'
              : state === 'active'
                ? 'var(--sky-soft)'
                : state === 'failed'
                  ? 'var(--coral-soft)'
                  : 'var(--neutral-soft)',
          color:
            state === 'done'
              ? 'var(--emerald-text)'
              : state === 'active'
                ? 'var(--sky-text)'
                : state === 'failed'
                  ? 'var(--coral-text)'
                  : 'var(--text-muted)',
        }}
      >
        {state === 'done' ? (
          <CheckCircle2 className="w-3.5 h-3.5" />
        ) : state === 'active' ? (
          <Clock className="w-3 h-3 animate-pulse" />
        ) : state === 'failed' ? (
          <AlertTriangle className="w-3 h-3" />
        ) : (
          stepNum
        )}
      </div>
      <div className="min-w-0">
        <div className="text-[12.5px] font-semibold text-fg leading-snug">{title}</div>
        <div className="mt-0.5 text-[11px] text-fg-muted leading-snug">{desc}</div>
      </div>
    </div>
  );
}
