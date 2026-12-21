/**
 * Redesigned Background GPU Grab Queue left-rail module + Submit Grab Modal +
 * Collapsible Empty Sharded Experiments utility row.
 *
 * Built for the 280px Workbench left rail (254px inner width) so titles,
 * hardware chips, humanized status copy, live 1s countdowns, and safe 2-step
 * cancel controls never collide or awkwardly wrap.
 */

import React, { useEffect, useId, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  ArrowLeftRight,
  Bot,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Clock,
  Flame,
  HelpCircle,
  History,
  Layers,
  List,
  Loader2,
  Lock,
  Plus,
  Radar,
  ShieldCheck,
  Sparkles,
  Unlock,
  X,
  XCircle,
} from 'lucide-react';
import {
  DEFAULT_HARDWARE_CATALOG,
  type AcceleratorType,
  type Account,
  type GPUGrabRequest,
  type GPUGrabTicket,
  type HardwareSpec,
} from '../../types';
import { api, formatCU } from '../../lib/api';
import { useSharedSecondTick } from '../../lib/useSharedSecondTick';
import { useI18n } from '../../i18n';
import {
  ActionButton,
  DialogModal,
  InsetWell,
  StatusPill,
  Switch,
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

// ============================================================================
// Isolated 1-second leaf ticker for individual Grab Cards
// ============================================================================

function useCardSecondTick(active: boolean): number {
  return useSharedSecondTick(active);
}

function GrabCardLiveTiming({
  ticket,
  isZh,
}: {
  ticket: GPUGrabTicket;
  isZh: boolean;
}) {
  const active = isGrabTicketActive(ticket);
  const nowMs = useCardSecondTick(active);
  const snap = computeGrabTimingSnapshot(ticket, nowMs);
  const isProbing = ticket.status === 'PROBING';

  return (
    <div className="space-y-1.5">
      {/* Slim 3px live rhythm bar */}
      <div className="h-[3px] w-full ui-probe-track" aria-hidden="true">
        {isProbing ? (
          <div className="ui-probe-sweep-bar" />
        ) : (
          <div
            className="h-full rounded-full transition-all duration-700"
            style={{
              width: `${Math.max(8, Math.min(100, snap.budgetUsedPct))}%`,
              backgroundColor:
                ticket.status === 'READY'
                  ? 'var(--emerald)'
                  : ticket.status === 'FAILED'
                    ? 'var(--coral)'
                    : 'var(--amber)',
            }}
          />
        )}
      </div>

      {/* Live attempt + next probe / elapsed line */}
      <div className="ch-num flex items-center justify-between gap-2 text-[10.5px] text-fg-muted">
        <span className="truncate">
          {isProbing ? (
            <span style={{ color: 'var(--sky-text)' }} className="font-medium">
              {isZh
                ? `第 ${Math.max(1, ticket.attempts)} 次探测中…`
                : `Probing #${Math.max(1, ticket.attempts)}…`}
            </span>
          ) : (
            <>
              {isZh ? `第 ${ticket.attempts} 次` : `Try #${ticket.attempts}`}
              {snap.nextProbeSec > 0 ? (
                <>
                  {' · '}
                  <span className="text-fg-secondary font-medium">
                    {isZh ? `${snap.nextProbeSec}s 后重试` : `${snap.nextProbeSec}s`}
                  </span>
                </>
              ) : (
                <>
                  {' · '}
                  <span style={{ color: 'var(--amber-text)' }} className="font-medium">
                    {isZh ? '即将探测' : 'Probing soon'}
                  </span>
                </>
              )}
            </>
          )}
        </span>
        <span className="shrink-0" title={isZh ? '已排队时长 / 等待上限' : 'Waited / max window'}>
          {formatDurationShort(snap.elapsedSec, isZh)}
        </span>
      </div>
    </div>
  );
}

// ============================================================================
// Single Grab Ticket Rail Card (3-Tier Clean Hierarchy + Safe 2-Step Cancel)
// ============================================================================

function isTicketPinnedSingleColabAccount(tk: GPUGrabTicket): boolean {
  if (!isGrabTicketActive(tk) || tk.provider === 'ssh') return false;
  const sel = (tk.account_selector || '').trim();
  if (!sel || sel.toLowerCase() === 'all') return false;
  const lower = sel.toLowerCase();
  if (lower.startsWith('group:') || lower.startsWith('tag:') || lower.startsWith('provider:')) {
    return false;
  }
  return true;
}

interface GrabTicketCardProps {
  ticket: GPUGrabTicket;
  selected: boolean;
  cancelling: boolean;
  unpinning?: boolean;
  unlockingFallback?: boolean;
  isZh: boolean;
  onSelect: () => void;
  onCancel: () => void;
  onUnpin?: () => void;
  onEnableFallback?: () => void;
}

function GrabTicketCard({
  ticket,
  selected,
  cancelling,
  unpinning = false,
  unlockingFallback = false,
  isZh,
  onSelect,
  onCancel,
  onUnpin,
  onEnableFallback,
}: GrabTicketCardProps) {
  const [confirmCancel, setConfirmCancel] = useState(false);
  const confirmTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
    };
  }, []);

  const human = useMemo(() => humanizeGrabTicket(ticket, isZh), [ticket, isZh]);
  const title = getGrabTicketTitle(ticket);
  const isProbing = ticket.status === 'PROBING';
  const priorityMeta = formatPriorityMeta(ticket.priority, isZh);
  const tierColor = getAcceleratorCssColor(ticket.accelerator);

  const leftStripColor = isProbing
    ? 'var(--sky)'
    : human.tone === 'coral'
      ? 'var(--coral)'
      : 'var(--amber)';

  const handleCancelClick = (e: React.MouseEvent) => {
    e.stopPropagation();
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

  return (
    <div
      role="button"
      tabIndex={0}
      aria-current={selected ? 'true' : undefined}
      onClick={onSelect}
      onKeyDown={(e) => {
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault();
          onSelect();
        }
      }}
      className={cn(
        'group relative w-full text-left rounded-2xl p-3 pl-3.5 transition-all cursor-pointer select-none border overflow-hidden',
        selected
          ? 'bg-surface-2 shadow-[var(--shadow-card)]'
          : 'bg-surface-2 hover:shadow-[var(--shadow-control)]',
      )}
      style={{
        borderColor: selected
          ? isProbing
            ? 'var(--sky)'
            : 'var(--amber)'
          : isProbing
            ? 'var(--sky-border)'
            : 'var(--amber-border)',
        borderWidth: selected ? '1.5px' : '1px',
      }}
    >
      {/* Subtle vertical status accent rail */}
      <span
        aria-hidden="true"
        className="absolute inset-y-2.5 left-0 w-[3px] rounded-r-full transition-colors"
        style={{ backgroundColor: leftStripColor }}
      />

      {/* Row 1: Live Dot + Full Readable Title + Hardware Tier Chip */}
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-1.5 min-w-0">
          <span
            data-tone={isProbing ? 'sky' : 'amber'}
            className={cn('ui-dot', isProbing && 'ui-dot-pulse')}
          />
          <span
            className="text-[12.5px] font-semibold text-fg truncate"
            title={`${title} (${ticket.id})`}
          >
            {title}
          </span>
        </div>

        <span
          className="ch-num inline-flex items-center gap-1 h-[20px] px-2 rounded-full text-[10.5px] font-semibold border shrink-0 bg-surface-2 text-fg"
          style={{ borderColor: 'var(--border-subtle)' }}
          title={isZh ? `目标显卡：${ticket.accelerator}` : `Target GPU: ${ticket.accelerator}`}
        >
          <span
            className="w-[6px] h-[6px] rounded-full shrink-0"
            style={{ backgroundColor: tierColor }}
          />
          {ticket.accelerator}
        </span>
      </div>

      {/* Row 2: Clean Semantic Chip Strip (Queue Rank + Caller + Priority + Reason) */}
      <div className="mt-2 flex flex-wrap items-center gap-1">
        <StatusPill size="xs" tone={human.tone} dot={false}>
          {human.reasonTag}
        </StatusPill>

        <StatusPill
          size="xs"
          tone="neutral"
          mono
          title={isZh ? `当前在 ${ticket.accelerator} 队列中的顺位` : `Queue rank for ${ticket.accelerator}`}
        >
          #{ticket.queue_position || 1}
        </StatusPill>

        {ticket.priority === 'high' && (
          <StatusPill size="xs" tone={priorityMeta.tone} mono>
            {priorityMeta.shortLabel}
          </StatusPill>
        )}

        {ticket.caller_group && ticket.caller_group !== 'default' && (
          <span
            className="inline-flex items-center gap-1 h-[19px] px-1.5 rounded-full text-[10px] font-mono font-medium border max-w-[110px] truncate"
            style={{
              backgroundColor: 'var(--sky-soft)',
              borderColor: 'var(--sky-border)',
              color: 'var(--sky-text)',
            }}
            title={
              ticket.lease_holder
                ? `${ticket.caller_group} · ${ticket.lease_holder}`
                : ticket.caller_group
            }
          >
            <Bot className="w-2.5 h-2.5 shrink-0" />
            <span className="truncate">{ticket.caller_group}</span>
          </span>
        )}

        {ticket.shared_pool && (
          <span
            className="inline-flex items-center gap-0.5 h-[19px] px-1.5 rounded-full text-[10px] font-medium border"
            style={{
              backgroundColor: 'var(--emerald-soft)',
              borderColor: 'var(--emerald-border)',
              color: 'var(--emerald-text)',
            }}
            title={
              isZh
                ? '抢到后不锁卡，直接进入公共热池给所有 Agent 0ms 领用'
                : 'Unlocked shared pool — any Agent can claim in 0ms once grabbed'
            }
          >
            <Unlock className="w-2.5 h-2.5 shrink-0" />
            <span>{isZh ? '共享池' : 'Shared'}</span>
          </span>
        )}

        {isTicketLargeVRAMFallbackUnlockable(ticket) && onEnableFallback ? (
          <button
            type="button"
            disabled={unlockingFallback}
            onClick={(e) => {
              e.stopPropagation();
              onEnableFallback();
            }}
            className="inline-flex items-center gap-0.5 h-[19px] px-1.5 rounded-full text-[10px] font-medium border cursor-pointer transition-colors hover:opacity-90"
            style={{
              backgroundColor: 'var(--sky-soft)',
              borderColor: 'var(--sky-border)',
              color: 'var(--sky-text)',
            }}
            title={
              isZh
                ? '一键解除单卡锁死，原地开启大显存互降级（G4 / H100 ↔ A100 80G/40G，保底 ≥40GB 绝不降到 L4/T4，保留原 ticket_id 与顺位）'
                : 'Enable in-place large-VRAM fallback (G4 / H100 ↔ A100 80G/40G, ≥40GB floor, never drops to L4/T4)'
            }
          >
            {unlockingFallback ? (
              <Loader2 className="w-2.5 h-2.5 animate-spin shrink-0" />
            ) : (
              <ArrowLeftRight className="w-2.5 h-2.5 shrink-0" />
            )}
            <span>
              {ticket.accelerator === 'A100'
                ? isZh
                  ? '锁卡 · 允许互降级'
                  : 'Locked · ≥40G'
                : isZh
                  ? '锁卡 · 允许降级A100'
                  : 'Strict · Allow A100'}
            </span>
          </button>
        ) : ticket.strict_gpu ? (
          <span
            className="inline-flex items-center gap-0.5 h-[19px] px-1.5 rounded-full text-[10px] font-medium border text-fg-muted bg-surface-2/80"
            style={{ borderColor: 'var(--border-faint)' }}
            title={isZh ? `严格锁定 ${ticket.accelerator}，不会降级到其他卡` : `Strict ${ticket.accelerator} lock`}
          >
            <Lock className="w-2.5 h-2.5 shrink-0" />
            <span>{isZh ? '锁卡' : 'Strict'}</span>
          </span>
        ) : ticket.auto_fallback && (ticket.min_vram_gb ?? 0) >= 40 ? (
          <span
            className="inline-flex items-center gap-0.5 h-[19px] px-1.5 rounded-full text-[10px] font-medium border"
            style={{
              backgroundColor: 'var(--sky-soft)',
              borderColor: 'var(--sky-border)',
              color: 'var(--sky-text)',
            }}
            title={
              isZh
                ? '已开启大显存互降级：G4 / H100 ↔ A100 (80G/40G)，保底 ≥40GB 绝不降到 L4/T4'
                : 'Large-VRAM fallback active: G4 / H100 ↔ A100 (80G/40G), ≥40GB floor'
            }
          >
            <ArrowLeftRight className="w-2.5 h-2.5 shrink-0" />
            <span>{isZh ? '≥40G互降级' : '≥40G Fallback'}</span>
          </span>
        ) : null}

        {isTicketPinnedSingleColabAccount(ticket) && (
          <button
            type="button"
            disabled={unpinning}
            onClick={(e) => {
              e.stopPropagation();
              onUnpin?.();
            }}
            className="inline-flex items-center gap-0.5 h-[19px] px-1.5 rounded-full text-[10px] font-medium border cursor-pointer transition-colors hover:opacity-90"
            style={{
              backgroundColor: 'var(--amber-soft)',
              borderColor: 'var(--amber-border)',
              color: 'var(--amber-text)',
            }}
            title={
              isZh
                ? `当前仅限单号 ${ticket.account_selector}；点击一键解除锁号，原地改为全池扫卡（保留 ticket_id）`
                : `Pinned to ${ticket.account_selector}; click to unpin and sweep all healthy accounts in-place`
            }
          >
            {unpinning ? (
              <Loader2 className="w-2.5 h-2.5 animate-spin shrink-0" />
            ) : (
              <Unlock className="w-2.5 h-2.5 shrink-0" />
            )}
            <span>{isZh ? '锁单号 · 解锁' : 'Pinned · Unpin'}</span>
          </button>
        )}
      </div>

      {/* Row 3: Crystal-Clear Humanized Explanation (Never Raw Truncated English) */}
      <p
        className="mt-2 text-[11px] leading-[1.45] text-fg-secondary line-clamp-2"
        title={human.headline}
      >
        {human.headline}
      </p>

      {/* Row 4: Live Micro-Progress Bar + 1s Countdown */}
      <div className="mt-2.5">
        <GrabCardLiveTiming ticket={ticket} isZh={isZh} />
      </div>

      {/* Row 5: Footer Interactive Hint & Safe 2-Step Cancel Button (Guaranteed Single-Line) */}
      <div className="mt-2 pt-2 border-t border-line-faint flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1 text-[10.5px] font-medium text-fg-muted group-hover:text-fg transition-colors truncate">
          <span>{selected ? (isZh ? '正在右侧查看详情' : 'Inspecting details') : (isZh ? '点击查看详情' : 'Inspect details')}</span>
          <ChevronRight className="w-3 h-3 shrink-0 transition-transform group-hover:translate-x-0.5" />
        </span>

        <button
          type="button"
          disabled={cancelling}
          onClick={handleCancelClick}
          className={cn(
            'inline-flex items-center justify-center gap-1 h-[22px] px-2 rounded-full text-[10.5px] font-medium whitespace-nowrap shrink-0 cursor-pointer transition-all border',
            confirmCancel
              ? 'font-semibold shadow-[var(--shadow-control)]'
              : 'bg-surface-2 text-fg-secondary hover:text-[var(--coral-text)] hover:border-[var(--coral-border)] border-line-faint',
          )}
          style={
            confirmCancel
              ? {
                  backgroundColor: 'var(--coral-soft)',
                  borderColor: 'var(--coral)',
                  color: 'var(--coral-text)',
                }
              : undefined
          }
          title={
            confirmCancel
              ? isZh
                ? '再次点击确认取消该排队任务（0 CU 消耗）'
                : 'Click again to confirm cancellation (0 CU burn)'
              : isZh
                ? '取消排队（全程 0 CU 消耗）'
                : 'Cancel grab ticket (0 CU burn)'
          }
        >
          {cancelling ? (
            <Loader2 className="w-3 h-3 animate-spin shrink-0" />
          ) : (
            <X className="w-3 h-3 shrink-0" />
          )}
          <span>
            {cancelling
              ? isZh
                ? '取消中'
                : 'Cancelling'
              : confirmCancel
                ? isZh
                  ? '确认取消?'
                  : 'Confirm?'
                : isZh
                  ? '取消'
                  : 'Cancel'}
          </span>
        </button>
      </div>
    </div>
  );
}

// ============================================================================
// Compact Row for Bounded Scrollable List View (when user expands all N cards)
// ============================================================================

function GrabCompactRow({
  ticket,
  selected,
  cancelling,
  isZh,
  onSelect,
  onCancel,
}: GrabTicketCardProps) {
  const [confirmCancel, setConfirmCancel] = useState(false);
  const confirmTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
    };
  }, []);

  const human = useMemo(() => humanizeGrabTicket(ticket, isZh), [ticket, isZh]);
  const title = getGrabTicketTitle(ticket);
  const isProbing = ticket.status === 'PROBING';
  const tierColor = getAcceleratorCssColor(ticket.accelerator);
  const nowMs = useCardSecondTick(true);
  const snap = computeGrabTimingSnapshot(ticket, nowMs);

  const handleCancelClick = (e: React.MouseEvent) => {
    e.stopPropagation();
    if (cancelling) return;
    if (!confirmCancel) {
      setConfirmCancel(true);
      if (confirmTimerRef.current !== null) window.clearTimeout(confirmTimerRef.current);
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

  return (
    <div
      className={cn(
        'group relative w-full rounded-xl border transition-all flex items-center gap-1.5 pl-3 pr-2 py-2 overflow-hidden',
        selected
          ? 'bg-surface-2 shadow-[var(--shadow-control)]'
          : 'bg-surface-1/80 hover:bg-surface-2',
      )}
      style={{
        borderColor: selected
          ? isProbing
            ? 'var(--sky)'
            : 'var(--amber)'
          : isProbing
            ? 'var(--sky-border)'
            : 'var(--border-faint)',
      }}
    >
      <span
        aria-hidden="true"
        className="absolute inset-y-1.5 left-0 w-[2.5px] rounded-r-full"
        style={{
          backgroundColor: isProbing
            ? 'var(--sky)'
            : human.tone === 'coral'
              ? 'var(--coral)'
              : 'var(--amber)',
        }}
      />

      <button
        type="button"
        onClick={onSelect}
        className="flex-1 min-w-0 text-left bg-transparent border-0 p-0 cursor-pointer space-y-0.5"
      >
        <div className="flex items-center justify-between gap-1.5">
          <div className="flex items-center gap-1.5 min-w-0">
            <span
              data-tone={isProbing ? 'sky' : 'amber'}
              className={cn('ui-dot shrink-0', isProbing && 'ui-dot-pulse')}
            />
            <span className="text-[11.5px] font-semibold text-fg truncate" title={title}>
              {title}
            </span>
          </div>
          <span
            className="ch-num inline-flex items-center gap-1 h-[17px] px-1.5 rounded-full text-[9.5px] font-semibold border shrink-0 bg-surface-2 text-fg"
            style={{ borderColor: 'var(--border-subtle)' }}
          >
            <span
              className="w-[5px] h-[5px] rounded-full shrink-0"
              style={{ backgroundColor: tierColor }}
            />
            {ticket.accelerator}
          </span>
        </div>

        <div className="ch-num flex items-center justify-between gap-1.5 text-[10px] text-fg-muted">
          <span className="truncate">
            <span
              style={{
                color: isProbing ? 'var(--sky-text)' : 'var(--amber-text)',
              }}
              className="font-medium"
            >
              {human.reasonTag}
            </span>
            {' · '}#{ticket.queue_position || 1}
            {' · '}
            {isZh ? `第${Math.max(1, ticket.attempts)}次` : `#${Math.max(1, ticket.attempts)}`}
          </span>
          <span className="shrink-0">{formatDurationShort(snap.elapsedSec, isZh)}</span>
        </div>
      </button>

      <button
        type="button"
        disabled={cancelling}
        onClick={handleCancelClick}
        className={cn(
          'inline-flex items-center justify-center gap-0.5 h-[22px] rounded-full text-[10px] font-medium whitespace-nowrap shrink-0 cursor-pointer transition-all border',
          confirmCancel
            ? 'px-1.5 font-semibold'
            : 'w-[22px] bg-surface-2/80 text-fg-muted hover:text-[var(--coral-text)] hover:border-[var(--coral-border)] border-line-faint',
        )}
        style={
          confirmCancel
            ? {
                backgroundColor: 'var(--coral-soft)',
                borderColor: 'var(--coral)',
                color: 'var(--coral-text)',
              }
            : undefined
        }
        title={
          confirmCancel
            ? isZh
              ? '再次点击确认取消（0 CU）'
              : 'Click again to confirm cancel'
            : isZh
              ? '取消排队（0 CU）'
              : 'Cancel grab ticket'
        }
      >
        {cancelling ? (
          <Loader2 className="w-3 h-3 animate-spin" />
        ) : confirmCancel ? (
          <span>{isZh ? '确认?' : 'OK?'}</span>
        ) : (
          <X className="w-3 h-3" />
        )}
      </button>
    </div>
  );
}

// ============================================================================
// Poker-Hand / Apple Wallet Stacked Grab Card Deck
// ============================================================================

const GRAB_VIEW_MODE_STORAGE_KEY = 'colabhive.grabQueue.viewMode';
type GrabQueueViewMode = 'deck' | 'list';

function readStoredGrabViewMode(): GrabQueueViewMode {
  if (typeof window === 'undefined') return 'deck';
  try {
    const raw = window.localStorage.getItem(GRAB_VIEW_MODE_STORAGE_KEY);
    return raw === 'list' ? 'list' : 'deck';
  } catch {
    return 'deck';
  }
}

interface PeekLayerSpec {
  topOffset: number;
  scale: number;
  rotateDeg: number;
  translateX: number;
  opacity: number;
  zIndex: number;
}

/**
 * Computes organic poker-hand / wallet card fan geometry for 1..3 peeking back cards
 * anchored cleanly above the full focal front card.
 */
function getDeckPeekLayout(peekCount: number): { totalPeekTop: number; layers: PeekLayerSpec[] } {
  if (peekCount <= 0) return { totalPeekTop: 0, layers: [] };
  if (peekCount === 1) {
    return {
      totalPeekTop: 36,
      layers: [
        { topOffset: 0, scale: 0.968, rotateDeg: -0.9, translateX: -1.5, opacity: 1, zIndex: 18 },
      ],
    };
  }
  if (peekCount === 2) {
    return {
      totalPeekTop: 68,
      layers: [
        // Furthest back -> closest behind front (32px crisp exposed header strip each)
        { topOffset: 0, scale: 0.936, rotateDeg: 1.1, translateX: 2, opacity: 1, zIndex: 12 },
        { topOffset: 32, scale: 0.968, rotateDeg: -0.85, translateX: -1.5, opacity: 1, zIndex: 18 },
      ],
    };
  }
  return {
    totalPeekTop: 96,
    layers: [
      // Furthest back (depth 3) -> middle (depth 2) -> closest behind front (depth 1)
      { topOffset: 0, scale: 0.908, rotateDeg: -1.25, translateX: -2, opacity: 1, zIndex: 10 },
      { topOffset: 30, scale: 0.942, rotateDeg: 1.0, translateX: 2, opacity: 1, zIndex: 14 },
      { topOffset: 60, scale: 0.972, rotateDeg: -0.75, translateX: -1, opacity: 1, zIndex: 18 },
    ],
  };
}

interface GrabTicketDeckProps {
  tickets: GPUGrabTicket[];
  selectedTicketId: string | null;
  cancellingId: string | null;
  unpinningId?: string | null;
  unlockingFallbackId?: string | null;
  isZh: boolean;
  onSelectTicket: (ticketId: string) => void;
  onCancelTicket: (ticketId: string) => void;
  onUnpinTicket?: (ticketId: string) => void;
  onEnableFallbackTicket?: (ticketId: string) => void;
  onExpandList: () => void;
}

function GrabTicketDeck({
  tickets,
  selectedTicketId,
  cancellingId,
  unpinningId,
  unlockingFallbackId,
  isZh,
  onSelectTicket,
  onCancelTicket,
  onUnpinTicket,
  onEnableFallbackTicket,
  onExpandList,
}: GrabTicketDeckProps) {
  const [focusedId, setFocusedId] = useState<string | null>(() => {
    if (selectedTicketId && tickets.some((t) => t.id === selectedTicketId)) {
      return selectedTicketId;
    }
    return tickets[0]?.id ?? null;
  });
  const prevSelectedIdRef = useRef<string | null>(selectedTicketId);

  // Only promote selectedTicketId when it genuinely changes externally (never let 3s polling reset deck focus).
  useEffect(() => {
    if (selectedTicketId === prevSelectedIdRef.current) return;
    if (!selectedTicketId) {
      prevSelectedIdRef.current = null;
      return;
    }
    if (tickets.some((t) => t.id === selectedTicketId)) {
      prevSelectedIdRef.current = selectedTicketId;
      setFocusedId(selectedTicketId);
    }
  }, [selectedTicketId, tickets]);

  // Resolve valid front index (gracefully falls back to 0 when the focused card completes or cancels).
  const activeIndex = useMemo(() => {
    if (tickets.length === 0) return 0;
    if (focusedId) {
      const idx = tickets.findIndex((t) => t.id === focusedId);
      if (idx >= 0) return idx;
    }
    return 0;
  }, [tickets, focusedId]);

  const frontTicket = tickets[activeIndex];
  const total = tickets.length;
  const maxPeeks = Math.min(3, Math.max(0, total - 1));

  // Build peeking back cards in furthest-to-nearest order so the next upcoming card sits right behind front!
  const peekCards = useMemo(() => {
    const ordered: { ticket: GPUGrabTicket; deckPos: number }[] = [];
    for (let offset = maxPeeks; offset >= 1; offset--) {
      const idx = (activeIndex + offset) % total;
      ordered.push({ ticket: tickets[idx], deckPos: idx });
    }
    return ordered;
  }, [tickets, activeIndex, maxPeeks, total]);

  const { totalPeekTop, layers } = getDeckPeekLayout(peekCards.length);
  const hiddenBeyondFan = Math.max(0, total - 1 - maxPeeks);
  const hasSelectedGrabOnRight = Boolean(
    selectedTicketId && tickets.some((t) => t.id === selectedTicketId),
  );

  const focusDeckTicket = (ticketId: string, forceSelectRight = false) => {
    setFocusedId(ticketId);
    if (forceSelectRight || hasSelectedGrabOnRight) {
      prevSelectedIdRef.current = ticketId;
      onSelectTicket(ticketId);
    }
  };

  const stepDeck = (delta: number) => {
    if (total <= 1) return;
    const nextIdx = (activeIndex + delta + total) % total;
    const nextTicket = tickets[nextIdx];
    if (!nextTicket) return;
    // Keep right-hand detail panel synced if the user is already inspecting a grab ticket;
    // if they are watching a live GPU terminal, let them flip cards without disturbing their terminal!
    focusDeckTicket(nextTicket.id, false);
  };

  if (!frontTicket) return null;

  return (
    <div
      className="space-y-2 focus:outline-none"
      tabIndex={-1}
      onKeyDown={(e) => {
        if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') {
          e.preventDefault();
          stepDeck(-1);
        } else if (e.key === 'ArrowRight' || e.key === 'ArrowDown') {
          e.preventDefault();
          stepDeck(1);
        }
      }}
    >
      {/* Fanned Poker-Hand Stack Stage */}
      <div
        className="relative px-1"
        style={{ paddingTop: `${totalPeekTop + (hiddenBeyondFan > 0 ? 7 : 0)}px` }}
      >
        {/* Subtle top paper-stack lip hinting at additional cards deeper in the hand (>4 tickets) */}
        {hiddenBeyondFan > 0 && (
          <div
            aria-hidden="true"
            className="pointer-events-none absolute left-6 right-6 top-0 h-3 rounded-t-2xl border border-b-0 bg-surface-1"
            style={{
              borderColor: 'var(--border-subtle)',
              opacity: 0.85,
              transform: 'rotate(0.7deg)',
              zIndex: 5,
            }}
          />
        )}

        {/* Peeking Back Cards (Staggered Poker Hand Fan — top-aligned & opaque so every card header is crisp) */}
        {peekCards.map(({ ticket, deckPos }, i) => {
          const spec = layers[i];
          const isProbing = ticket.status === 'PROBING';
          const title = getGrabTicketTitle(ticket);
          const tierColor = getAcceleratorCssColor(ticket.accelerator);
          const human = humanizeGrabTicket(ticket, isZh);
          const isClosest = i === peekCards.length - 1;
          const topPx = spec.topOffset + (hiddenBeyondFan > 0 ? 7 : 0);

          return (
            <button
              key={ticket.id}
              type="button"
              onClick={() => focusDeckTicket(ticket.id, true)}
              aria-label={
                isZh
                  ? `切换到第 ${deckPos + 1} 张抢卡：${title} (${ticket.accelerator})`
                  : `Bring grab card #${deckPos + 1} to front: ${title} (${ticket.accelerator})`
              }
              title={
                isZh
                  ? `点击抽到最前 (#${deckPos + 1}/${total})：${title} · ${human.reasonTag} · 第 ${Math.max(1, ticket.attempts)} 次探测`
                  : `Click to deal forward (#${deckPos + 1}/${total}): ${title} · ${human.reasonTag}`
              }
              className={cn(
                'ui-deck-peek absolute left-1 right-1 h-[56px] flex flex-col justify-start items-stretch rounded-2xl border px-3 pl-3.5 pt-1.5 text-left cursor-pointer select-none overflow-hidden shadow-[var(--shadow-card)] transition-colors',
                isClosest
                  ? 'bg-surface-1 hover:bg-surface-2'
                  : 'bg-surface-1 hover:bg-surface-2',
              )}
              style={
                {
                  top: `${topPx}px`,
                  zIndex: spec.zIndex,
                  opacity: spec.opacity,
                  borderColor: isProbing ? 'var(--sky-border)' : 'var(--amber-border)',
                  '--deck-scale': String(spec.scale),
                  '--deck-rot': `${spec.rotateDeg}deg`,
                  '--deck-x': `${spec.translateX}px`,
                } as React.CSSProperties
              }
            >
              {/* Left color accent edge on peeking card */}
              <span
                aria-hidden="true"
                className="absolute inset-y-2 left-0 w-[3px] rounded-r-full"
                style={{
                  backgroundColor: isProbing
                    ? 'var(--sky)'
                    : human.tone === 'coral'
                      ? 'var(--coral)'
                      : 'var(--amber)',
                }}
              />

              {/* Single crisp exposed top edge header (flush at top so every card's title is clearly visible) */}
              <div className="flex w-full items-center justify-between gap-1.5 h-[20px]">
                <div className="flex items-center gap-1.5 min-w-0">
                  <span
                    data-tone={isProbing ? 'sky' : 'amber'}
                    className={cn('ui-dot shrink-0', isProbing && 'ui-dot-pulse')}
                  />
                  <span className="ch-num text-[10px] font-medium text-fg-muted shrink-0">
                    #{deckPos + 1}
                  </span>
                  <span className="text-[11px] font-semibold text-fg truncate">
                    {title}
                  </span>
                </div>

                <div className="flex items-center gap-1 shrink-0">
                  {isClosest && (
                    <span
                      className="ch-num text-[9.5px] font-medium px-1.5 py-[1px] rounded-full"
                      style={{
                        backgroundColor: isProbing ? 'var(--sky-soft)' : 'var(--amber-soft)',
                        color: isProbing ? 'var(--sky-text)' : 'var(--amber-text)',
                      }}
                    >
                      {human.reasonTag}
                    </span>
                  )}
                  <span
                    className="ch-num inline-flex items-center gap-1 h-[18px] px-1.5 rounded-full text-[9.5px] font-semibold border bg-surface-1 text-fg"
                    style={{ borderColor: 'var(--border-subtle)' }}
                  >
                    <span
                      className="w-[5px] h-[5px] rounded-full shrink-0"
                      style={{ backgroundColor: tierColor }}
                    />
                    {ticket.accelerator}
                  </span>
                </div>
              </div>
            </button>
          );
        })}

        {/* Active Front Card (Normal Document Flow -> Zero Height Clipping!) */}
        <div
          key={frontTicket.id}
          className="ui-deck-front relative z-30 shadow-[var(--shadow-card-hover)] rounded-2xl"
        >
          <GrabTicketCard
            ticket={frontTicket}
            selected={selectedTicketId === frontTicket.id}
            cancelling={cancellingId === frontTicket.id}
            unpinning={unpinningId === frontTicket.id}
            unlockingFallback={unlockingFallbackId === frontTicket.id}
            isZh={isZh}
            onSelect={() => onSelectTicket(frontTicket.id)}
            onCancel={() => onCancelTicket(frontTicket.id)}
            onUnpin={onUnpinTicket ? () => onUnpinTicket(frontTicket.id) : undefined}
            onEnableFallback={
              onEnableFallbackTicket ? () => onEnableFallbackTicket(frontTicket.id) : undefined
            }
          />
        </div>
      </div>

      {/* Compact Deck Flipper & Quick-Expand Bar */}
      <div
        className="mx-1 flex items-center justify-between gap-1 px-1.5 py-1 rounded-xl border bg-surface-1/85"
        style={{ borderColor: 'var(--border-faint)' }}
      >
        <button
          type="button"
          onClick={() => stepDeck(-1)}
          className="inline-flex items-center justify-center w-6 h-6 rounded-lg border border-transparent hover:border-line-faint hover:bg-surface-2 text-fg-secondary hover:text-fg transition-colors cursor-pointer shrink-0"
          title={isZh ? '上一张排队卡 (←)' : 'Previous card (←)'}
          aria-label={isZh ? '上一张排队卡' : 'Previous card'}
        >
          <ChevronLeft className="w-3.5 h-3.5" />
        </button>

        <div className="flex-1 min-w-0 flex items-center justify-center gap-1.5 h-6 px-1">
          {total <= 6 ? (
            <div
              role="tablist"
              aria-label={isZh ? '快速选择排队卡' : 'Jump to grab card'}
              className="inline-flex items-center gap-0.5"
            >
              {tickets.map((tk, idx) => {
                const isActive = idx === activeIndex;
                const tkTitle = getGrabTicketTitle(tk);
                return (
                  <button
                    key={tk.id}
                    type="button"
                    role="tab"
                    aria-selected={isActive}
                    onClick={() => focusDeckTicket(tk.id, false)}
                    title={
                      isZh
                        ? `第 ${idx + 1}/${total} 张：${tkTitle}`
                        : `Card ${idx + 1}/${total}: ${tkTitle}`
                    }
                    className="inline-flex items-center justify-center h-5 px-[3px] rounded-full bg-transparent border-0 cursor-pointer group/pip"
                  >
                    <span
                      className={cn(
                        'h-1.5 rounded-full transition-all',
                        isActive
                          ? 'w-3.5 opacity-100'
                          : 'w-1.5 opacity-40 group-hover/pip:opacity-80',
                      )}
                      style={{
                        backgroundColor:
                          tk.status === 'PROBING' ? 'var(--sky)' : 'var(--amber)',
                      }}
                    />
                  </button>
                );
              })}
            </div>
          ) : null}
          <span className="ch-num text-[11px] font-semibold text-fg shrink-0">
            {activeIndex + 1} / {total}
          </span>
          <button
            type="button"
            onClick={onExpandList}
            className="text-[10px] font-medium text-fg-muted hover:text-fg px-1.5 h-5 rounded-md hover:bg-surface-2 transition-colors cursor-pointer bg-transparent border-0 shrink-0"
            title={isZh ? '展开紧凑列表查看全部排队卡' : 'Switch to compact scrollable list'}
          >
            {isZh ? '展开' : 'All'}
          </button>
        </div>

        <button
          type="button"
          onClick={() => stepDeck(1)}
          className="inline-flex items-center justify-center w-6 h-6 rounded-lg border border-transparent hover:border-line-faint hover:bg-surface-2 text-fg-secondary hover:text-fg transition-colors cursor-pointer shrink-0"
          title={isZh ? '下一张排队卡 (→)' : 'Next card (→)'}
          aria-label={isZh ? '下一张排队卡' : 'Next card'}
        >
          <ChevronRight className="w-3.5 h-3.5" />
        </button>
      </div>
    </div>
  );
}

// ============================================================================
// Grab Queue Left-Rail Section (Stacked Deck / Compact List + Recent History)
// ============================================================================

export interface GrabQueueRailProps {
  tickets: GPUGrabTicket[];
  selectedTicketId: string | null;
  cancellingId: string | null;
  isZh: boolean;
  onSelectTicket: (ticketId: string) => void;
  onCancelTicket: (ticketId: string) => void;
  unpinningId?: string | null;
  unpinningAll?: boolean;
  onUnpinTicket?: (ticketId: string) => void;
  onUnpinAllTickets?: () => void;
  unlockingFallbackId?: string | null;
  unlockingFallbackAll?: boolean;
  onEnableFallbackTicket?: (ticketId: string) => void;
  onEnableFallbackAllTickets?: () => void;
  onJumpToSession: (sessionId: string) => void;
  onOpenSubmitModal: () => void;
}

export function GrabQueueRail({
  tickets,
  selectedTicketId,
  cancellingId,
  unpinningId,
  unpinningAll = false,
  unlockingFallbackId,
  unlockingFallbackAll = false,
  isZh,
  onSelectTicket,
  onCancelTicket,
  onUnpinTicket,
  onUnpinAllTickets,
  onEnableFallbackTicket,
  onEnableFallbackAllTickets,
  onJumpToSession,
  onOpenSubmitModal,
}: GrabQueueRailProps) {
  const [showRecent, setShowRecent] = useState(false);
  const [viewMode, setViewMode] = useState<GrabQueueViewMode>(() => readStoredGrabViewMode());

  const updateViewMode = (next: GrabQueueViewMode) => {
    setViewMode(next);
    try {
      window.localStorage.setItem(GRAB_VIEW_MODE_STORAGE_KEY, next);
    } catch {
      // Ignore storage restrictions
    }
  };

  const activeTickets = useMemo(
    () => tickets.filter((tk) => isGrabTicketActive(tk)),
    [tickets],
  );
  const recentTickets = useMemo(
    () =>
      tickets
        .filter((tk) => !isGrabTicketActive(tk))
        .sort((a, b) => Date.parse(b.updated_at || b.created_at) - Date.parse(a.updated_at || a.created_at))
        .slice(0, 6),
    [tickets],
  );

  // If no active tickets and no recent history, show a super compact quiet bar
  // so users still know they can queue for scarce GPUs at 0 CU burn without clutter.
  if (activeTickets.length === 0 && recentTickets.length === 0) {
    return (
      <section aria-label={isZh ? '后台抢卡队列' : 'Background Grab Queue'}>
        <div className="flex items-center justify-between gap-2 px-1.5 py-1">
          <div className="flex items-center gap-1.5 text-[11.5px] font-medium text-fg-muted min-w-0">
            <Radar className="w-3.5 h-3.5 shrink-0 opacity-75" />
            <span className="truncate">{isZh ? '后台抢卡队列' : 'Grab Queue'}</span>
            <span className="ch-num text-[11px] opacity-75">0</span>
          </div>
          <button
            type="button"
            onClick={onOpenSubmitModal}
            className="inline-flex items-center gap-1 h-[22px] px-2 rounded-full text-[10.5px] font-medium whitespace-nowrap shrink-0 border border-line-faint bg-surface-1 hover:bg-surface-2 hover:border-line-strong text-fg-secondary hover:text-fg transition-colors cursor-pointer"
            title={
              isZh
                ? '提交后台礼貌抢卡排队（缺卡时 0 CU 自动轮询并在热池释放时 0ms 抢占）'
                : 'Queue a polite background GPU grab (0 CU burn while waiting)'
            }
          >
            <Plus className="w-3 h-3" />
            <span>{isZh ? '排队抢卡' : 'Queue'}</span>
          </button>
        </div>
      </section>
    );
  }

  const probingCount = activeTickets.filter((t) => t.status === 'PROBING').length;
  const pinnedColabCount = activeTickets.filter(isTicketPinnedSingleColabAccount).length;
  const lockedLargeVRAMCount = activeTickets.filter(isTicketLargeVRAMFallbackUnlockable).length;
  const showModeToggle = activeTickets.length >= 2;

  return (
    <section aria-label={isZh ? '后台抢卡队列' : 'Background Grab Queue'} className="space-y-2">
      {/* Section Header */}
      <div className="flex items-center justify-between gap-1.5 px-1.5">
        <div className="flex items-center gap-1.5 min-w-0">
          <Radar
            className={cn(
              'w-3.5 h-3.5 shrink-0',
              probingCount > 0 ? 'text-[var(--sky)] animate-pulse' : 'text-[var(--amber)]',
            )}
          />
          <span className="text-[11.5px] font-semibold text-fg truncate">
            {isZh ? '后台抢卡队列' : 'Grab Queue'}
          </span>
          <span
            className="ch-num inline-flex items-center justify-center min-w-[18px] h-[18px] px-1.5 rounded-full text-[10.5px] font-semibold shrink-0"
            style={{
              backgroundColor: activeTickets.length > 0 ? 'var(--amber-soft)' : 'var(--neutral-soft)',
              color: activeTickets.length > 0 ? 'var(--amber-text)' : 'var(--text-muted)',
            }}
          >
            {activeTickets.length}
          </span>
        </div>

        <div className="flex items-center gap-1 shrink-0">
          {showModeToggle && (
            <div
              role="group"
              aria-label={isZh ? '队列视图切换' : 'Queue layout'}
              className="inline-flex items-center h-[22px] p-[2px] rounded-full border border-line-faint bg-surface-1"
            >
              <button
                type="button"
                onClick={() => updateViewMode('deck')}
                className={cn(
                  'inline-flex items-center justify-center w-[22px] h-[18px] rounded-full transition-all cursor-pointer border-0',
                  viewMode === 'deck'
                    ? 'bg-surface-2 text-fg shadow-[var(--shadow-control)]'
                    : 'bg-transparent text-fg-muted hover:text-fg',
                )}
                title={isZh ? '扑克叠牌视图（省空间不遮挡下方实例）' : 'Stacked Poker Deck view'}
                aria-pressed={viewMode === 'deck'}
              >
                <Layers className="w-3 h-3" />
              </button>
              <button
                type="button"
                onClick={() => updateViewMode('list')}
                className={cn(
                  'inline-flex items-center justify-center w-[22px] h-[18px] rounded-full transition-all cursor-pointer border-0',
                  viewMode === 'list'
                    ? 'bg-surface-2 text-fg shadow-[var(--shadow-control)]'
                    : 'bg-transparent text-fg-muted hover:text-fg',
                )}
                title={isZh ? '紧凑滚动列表视图（一屏快速定位）' : 'Compact scrollable list view'}
                aria-pressed={viewMode === 'list'}
              >
                <List className="w-3 h-3" />
              </button>
            </div>
          )}

          <button
            type="button"
            onClick={onOpenSubmitModal}
            className="inline-flex items-center gap-0.5 h-[22px] px-2 rounded-full text-[10.5px] font-medium whitespace-nowrap shrink-0 border border-line-faint bg-surface-2 hover:border-line-strong text-fg-secondary hover:text-fg transition-colors cursor-pointer shadow-[var(--shadow-control)]"
            title={isZh ? '新增一条后台抢卡排队任务（排队 0 CU）' : 'Submit a new background grab ticket'}
          >
            <Plus className="w-3 h-3" />
            <span>{isZh ? '排队' : 'New'}</span>
          </button>
        </div>
      </div>

      {/* Zero-burn reassurance strip + live probing counter */}
      {activeTickets.length > 0 && (
        <div className="px-1.5 flex items-center justify-between gap-2 text-[10.5px] text-fg-muted">
          <span className="inline-flex items-center gap-1 truncate">
            <ShieldCheck className="w-3 h-3 shrink-0 text-[var(--emerald)]" />
            <span className="truncate">
              {isZh ? '防封礼貌探测 · 排队 0 CU' : 'Anti-ban · 0 CU waiting'}
            </span>
          </span>
          {probingCount > 0 && activeTickets.length >= 2 && (
            <span
              className="ch-num shrink-0 text-[10px] font-medium"
              style={{ color: 'var(--sky-text)' }}
            >
              {isZh ? `${probingCount} 张探测中` : `${probingCount} probing`}
            </span>
          )}
        </div>
      )}

      {/* 1-Click Unpin Banner when legacy/pinned Colab tickets are stranded on single accounts */}
      {pinnedColabCount > 0 && onUnpinAllTickets && (
        <div className="px-1">
          <button
            type="button"
            disabled={unpinningAll}
            onClick={onUnpinAllTickets}
            className="w-full flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-xl border text-[10.5px] font-medium cursor-pointer transition-colors hover:opacity-95"
            style={{
              backgroundColor: 'var(--amber-soft)',
              borderColor: 'var(--amber-border)',
              color: 'var(--amber-text)',
            }}
            title={
              isZh
                ? '将这些锁死单号的 Colab 排卡单原地改为全池扫卡（保留原 ticket_id 与排队顺位，立刻用上新加账号）'
                : 'Convert single-account-pinned Colab tickets to full-pool sweep in-place (preserves ticket_id & rank)'
            }
          >
            <span className="inline-flex items-center gap-1.5 min-w-0 truncate">
              {unpinningAll ? (
                <Loader2 className="w-3 h-3 animate-spin shrink-0" />
              ) : (
                <Unlock className="w-3 h-3 shrink-0" />
              )}
              <span className="truncate">
                {isZh
                  ? `${pinnedColabCount} 张锁死单号`
                  : `${pinnedColabCount} single-account pinned`}
              </span>
            </span>
            <span className="shrink-0 font-semibold">
              {unpinningAll
                ? isZh
                  ? '解锁中…'
                  : 'Unpinning…'
                : isZh
                  ? '一键全池扫卡'
                  : 'Unpin all'}
            </span>
          </button>
        </div>
      )}

      {/* 1-Click Large-VRAM Fallback Banner when flagship Colab tickets are strictly locked */}
      {lockedLargeVRAMCount > 0 && onEnableFallbackAllTickets && (
        <div className="px-1">
          <button
            type="button"
            disabled={unlockingFallbackAll}
            onClick={onEnableFallbackAllTickets}
            className="w-full flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-xl border text-[10.5px] font-medium cursor-pointer transition-colors hover:opacity-95"
            style={{
              backgroundColor: 'var(--sky-soft)',
              borderColor: 'var(--sky-border)',
              color: 'var(--sky-text)',
            }}
            title={
              isZh
                ? '将所有锁死 G4 / H100 / A100-80G 的排队单原地改为大显存互降级（G4/H100 ↔ A100 80G/40G，保底 ≥40GB 绝不降到 L4/T4，保留原 ticket_id 与 P0 顺位）'
                : 'Convert locked G4 / H100 / A100-80G tickets in-place to ≥40GB flagship fallback (G4/H100 ↔ A100 80G/40G, never L4/T4)'
            }
          >
            <span className="inline-flex items-center gap-1.5 min-w-0 truncate">
              {unlockingFallbackAll ? (
                <Loader2 className="w-3 h-3 animate-spin shrink-0" />
              ) : (
                <ArrowLeftRight className="w-3 h-3 shrink-0" />
              )}
              <span className="truncate">
                {isZh
                  ? `${lockedLargeVRAMCount} 张锁死大卡`
                  : `${lockedLargeVRAMCount} locked flagship`}
              </span>
            </span>
            <span className="shrink-0 font-semibold">
              {unlockingFallbackAll
                ? isZh
                  ? '解锁中…'
                  : 'Unlocking…'
                : isZh
                  ? '一键允许大显存互降级'
                  : 'Allow ≥40G fallback'}
            </span>
          </button>
        </div>
      )}

      {/* Active Grab Cards: Single Card | Stacked Poker Deck | Bounded Compact List */}
      {activeTickets.length === 1 && (
        <div className="ui-stagger">
          <GrabTicketCard
            ticket={activeTickets[0]}
            selected={selectedTicketId === activeTickets[0].id}
            cancelling={cancellingId === activeTickets[0].id}
            unpinning={unpinningId === activeTickets[0].id}
            unlockingFallback={unlockingFallbackId === activeTickets[0].id}
            isZh={isZh}
            onSelect={() => onSelectTicket(activeTickets[0].id)}
            onCancel={() => onCancelTicket(activeTickets[0].id)}
            onUnpin={onUnpinTicket ? () => onUnpinTicket(activeTickets[0].id) : undefined}
            onEnableFallback={
              onEnableFallbackTicket ? () => onEnableFallbackTicket(activeTickets[0].id) : undefined
            }
          />
        </div>
      )}

      {activeTickets.length >= 2 && viewMode === 'deck' && (
        <GrabTicketDeck
          tickets={activeTickets}
          selectedTicketId={selectedTicketId}
          cancellingId={cancellingId}
          unpinningId={unpinningId}
          unlockingFallbackId={unlockingFallbackId}
          isZh={isZh}
          onSelectTicket={onSelectTicket}
          onCancelTicket={onCancelTicket}
          onUnpinTicket={onUnpinTicket}
          onEnableFallbackTicket={onEnableFallbackTicket}
          onExpandList={() => updateViewMode('list')}
        />
      )}

      {activeTickets.length >= 2 && viewMode === 'list' && (
        <div className="space-y-1.5">
          <div className="max-h-[268px] overflow-y-auto space-y-1.5 pr-0.5">
            {activeTickets.map((tk) => (
              <GrabCompactRow
                key={tk.id}
                ticket={tk}
                selected={selectedTicketId === tk.id}
                cancelling={cancellingId === tk.id}
                isZh={isZh}
                onSelect={() => onSelectTicket(tk.id)}
                onCancel={() => onCancelTicket(tk.id)}
              />
            ))}
          </div>
        </div>
      )}

      {/* Collapsible Recent Completed / Terminal Tickets */}
      {recentTickets.length > 0 && (
        <div className="pt-0.5">
          <button
            type="button"
            onClick={() => setShowRecent((v) => !v)}
            className="w-full flex items-center justify-between gap-2 px-2 py-1.5 rounded-xl text-[11px] font-medium text-fg-muted hover:text-fg hover:bg-surface-1 transition-colors cursor-pointer"
          >
            <span className="inline-flex items-center gap-1.5 min-w-0">
              <History className="w-3 h-3 shrink-0" />
              <span className="truncate">
                {isZh ? `最近排队记录 (${recentTickets.length})` : `Recent history (${recentTickets.length})`}
              </span>
            </span>
            {showRecent ? (
              <ChevronDown className="w-3.5 h-3.5 shrink-0" />
            ) : (
              <ChevronRight className="w-3.5 h-3.5 shrink-0" />
            )}
          </button>

          {showRecent && (
            <div role="list" className="mt-1 space-y-1">
              {recentTickets.map((tk) => {
                const isSelected = selectedTicketId === tk.id;
                const isReady = tk.status === 'READY';
                const isFailed = tk.status === 'FAILED';
                const human = humanizeGrabTicket(tk, isZh);
                const title = getGrabTicketTitle(tk);
                return (
                  <div
                    key={tk.id}
                    role="listitem"
                    className={cn(
                      'w-full flex items-center justify-between gap-2 px-2.5 py-2 rounded-xl border transition-all',
                      isSelected
                        ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                        : 'bg-surface-1/60 border-line-faint hover:bg-surface-2 hover:border-line-strong',
                    )}
                  >
                    <button
                      type="button"
                      onClick={() => onSelectTicket(tk.id)}
                      className="flex items-center gap-2 min-w-0 flex-1 text-left cursor-pointer bg-transparent border-0 p-0"
                    >
                      {isReady ? (
                        <CheckCircle2 className="w-3.5 h-3.5 shrink-0 text-[var(--emerald)]" />
                      ) : isFailed ? (
                        <AlertTriangle className="w-3.5 h-3.5 shrink-0 text-[var(--coral)]" />
                      ) : (
                        <XCircle className="w-3.5 h-3.5 shrink-0 text-fg-muted" />
                      )}
                      <div className="min-w-0 flex-1">
                        <div className="text-[11.5px] font-medium text-fg truncate" title={title}>
                          {title}
                        </div>
                        <div className="text-[10px] text-fg-muted truncate">
                          {tk.assigned_gpu || tk.accelerator} · {human.reasonTag}
                        </div>
                      </div>
                      {!(isReady && tk.session_id) && (
                        <ChevronRight className="w-3 h-3 shrink-0 text-fg-muted" />
                      )}
                    </button>

                    {isReady && tk.session_id && (
                      <button
                        type="button"
                        onClick={() => onJumpToSession(tk.session_id!)}
                        className="shrink-0 whitespace-nowrap px-1.5 py-0.5 rounded-full text-[10px] font-semibold cursor-pointer border-0"
                        style={{
                          backgroundColor: 'var(--emerald-soft)',
                          color: 'var(--emerald-text)',
                        }}
                      >
                        {isZh ? '进入 →' : 'Open →'}
                      </button>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </div>
      )}
    </section>
  );
}

// ============================================================================
// Collapsible Empty Sharded Experiments Bar (tucked cleanly at bottom of rail)
// ============================================================================

export function CollapsibleEmptyExperimentsRow({
  isZh,
  onLaunchSharded,
}: {
  isZh: boolean;
  onLaunchSharded: () => void;
}) {
  const [infoOpen, setInfoOpen] = useState(false);

  return (
    <section aria-label={isZh ? '并发分片实验' : 'Parallel Sharded Runs'} className="space-y-2">
      <div className="flex items-center justify-between gap-1.5 px-1.5 py-1">
        <button
          type="button"
          onClick={() => setInfoOpen((v) => !v)}
          className="inline-flex items-center gap-1.5 text-[11.5px] font-medium text-fg-muted hover:text-fg transition-colors cursor-pointer min-w-0"
          aria-expanded={infoOpen}
          title={
            isZh
              ? '点击了解「并发分片实验」的用途'
              : 'Click to learn what Parallel Sharded Runs are for'
          }
        >
          <Layers className="w-3.5 h-3.5 shrink-0 opacity-75" />
          <span className="truncate">{isZh ? '并发分片实验' : 'Sharded Runs'}</span>
          <span className="ch-num text-[11px] opacity-70">0</span>
          <HelpCircle className="w-3 h-3 shrink-0 opacity-65" />
        </button>

        <button
          type="button"
          onClick={onLaunchSharded}
          className="inline-flex items-center gap-1 h-[22px] px-2 rounded-full text-[10.5px] font-medium whitespace-nowrap shrink-0 border border-line-faint bg-surface-1 hover:bg-surface-2 hover:border-line-strong text-fg-secondary hover:text-fg transition-colors cursor-pointer"
          title={isZh ? '新建多卡并行分片实验' : 'Launch a multi-GPU parallel sharded run'}
        >
          <Plus className="w-3 h-3" />
          <span>{isZh ? '新建' : 'New'}</span>
        </button>
      </div>

      {infoOpen && (
        <div className="rounded-xl border border-line-faint bg-surface-1/85 p-2.5 text-[11px] leading-relaxed text-fg-secondary space-y-1.5 ui-anim-fade">
          <div className="font-semibold text-fg flex items-center gap-1.5">
            <Sparkles className="w-3.5 h-3.5 text-[var(--amber)] shrink-0" />
            <span>{isZh ? '什么是并发分片实验？' : 'What are Sharded Runs?'}</span>
          </div>
          <p>
            {isZh
              ? '适合大规模评测或参数扫描：把同一份脚本自动拆成 N 份同时跑在多张 GPU 上，统一汇总进度条与产物并一键清理。'
              : 'Splits one batch script across N cloud GPUs simultaneously with a unified progress bar, artifact merge, and one-click teardown.'}
          </p>
          <p className="text-fg-muted text-[10.5px]">
            {isZh
              ? '日常单卡任务和 AI Agent 抢卡会直接显示在上方的「后台抢卡队列」与「独立 GPU 实例」中。'
              : 'Regular single-GPU sessions and AI agent grabs appear under Grab Queue and GPU Sessions above.'}
          </p>
        </div>
      )}
    </section>
  );
}

// ============================================================================
// Submit New Background Grab Ticket Modal
// ============================================================================

export interface SubmitGrabModalProps {
  open: boolean;
  accounts: Account[];
  hardwareCatalog?: HardwareSpec[];
  isOfflineDemo?: boolean;
  onClose: () => void;
  onSubmitted: (ticket: GPUGrabTicket, deduplicated: boolean) => void;
}

const WAIT_PRESETS = [15, 30, 60, 120] as const;
const WARM_PRESETS = [10, 20, 30, 60] as const;

export function SubmitGrabModal({
  open,
  accounts,
  hardwareCatalog = DEFAULT_HARDWARE_CATALOG,
  isOfflineDemo = false,
  onClose,
  onSubmitted,
}: SubmitGrabModalProps) {
  const { locale, displayEmail } = useI18n();
  const isZh = locale === 'zh-CN';
  const formId = useId();

  const [accelerator, setAccelerator] = useState<AcceleratorType>('A100');
  const [name, setName] = useState('');
  const [maxWaitMin, setMaxWaitMin] = useState<number>(60);
  const [holdWarmMin, setHoldWarmMin] = useState<number>(20);
  const [strictGpu, setStrictGpu] = useState(true);
  const [sharedPool, setSharedPool] = useState(true);
  const [priority, setPriority] = useState<'high' | 'normal' | 'low'>('normal');
  const [accountSelector, setAccountSelector] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  // AGY-19: Reset transient error/name and prune invalid accountSelector whenever modal opens
  useEffect(() => {
    if (!open) return;
    setErrorMsg(null);
    setName('');
    setAccountSelector((prev) => {
      if (!prev) return '';
      return accounts.some((a) => a.id === prev && a.enabled) ? prev : '';
    });
  }, [open, accounts]);

  // Browser parity: selecting G4 enables G4 -> A100 High-RAM auto-fallback by default.
  useEffect(() => {
    if (accelerator === 'G4') setStrictGpu(false);
  }, [accelerator]);

  const gpuSpecs = useMemo(
    () => hardwareCatalog.filter((h) => h.accelerator !== 'CPU'),
    [hardwareCatalog],
  );

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setSubmitting(true);
    setErrorMsg(null);
    try {
      const now = new Date();
      const isFlagship = accelerator === 'G4' || accelerator === 'H100' || accelerator === 'A100';
      const fallbackMinVram = !strictGpu && isFlagship ? 40 : undefined;
      if (isOfflineDemo) {
        await new Promise((r) => window.setTimeout(r, 260));
        const fake: GPUGrabTicket = {
          id: `grab_${Date.now().toString(36)}`,
          name: name.trim() || `${accelerator.toLowerCase()}-queue-job`,
          accelerator,
          high_mem: true,
          min_vram_gb: fallbackMinVram,
          strict_gpu: strictGpu,
          auto_fallback: !strictGpu,
          priority,
          caller_group: 'workbench-ui',
          shared_pool: sharedPool,
          status: 'QUEUED',
          status_message: `Queued for polite single-flight ${accelerator} acquisition (up to ${maxWaitMin}m)`,
          attempts: 0,
          queue_position: 1,
          next_probe_at: new Date(now.getTime() + 15_000).toISOString(),
          next_probe_in_sec: 15,
          hold_warm_min: holdWarmMin,
          max_wait_min: maxWaitMin,
          created_at: now.toISOString(),
          updated_at: now.toISOString(),
          expires_at: new Date(now.getTime() + maxWaitMin * 60_000).toISOString(),
        };
        onSubmitted(fake, false);
        onClose();
        return;
      }

      const body: GPUGrabRequest = {
        accelerator,
        high_mem: true,
        min_vram_gb: fallbackMinVram,
        name: name.trim() || undefined,
        max_wait_min: maxWaitMin,
        hold_warm_min: holdWarmMin,
        strict_gpu: strictGpu,
        auto_fallback: !strictGpu,
        priority,
        account_selector: accountSelector || undefined,
        caller_group: 'workbench-ui',
        caller_name: 'workbench-ui',
        shared_pool: sharedPool,
      };
      const res = await api.submitGrabTicket(body);
      onSubmitted(res.ticket, Boolean(res.deduplicated));
      onClose();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <DialogModal
      open={open}
      onClose={() => {
        if (!submitting) onClose();
      }}
      size="xl"
      icon={<Radar />}
      title={isZh ? '新建后台抢卡排队任务' : 'Queue Background GPU Grab'}
      subtitle={
        isZh
          ? '当 A100 / H100 / G4 暂时缺货或账号满载时，交给后台防风控队列自动礼貌抢卡：等待期间 0 CU 消耗，默认放入共享热池给所有 Agent 随来随用。'
          : 'When scarce GPUs are busy or out of stock, queue a polite anti-ban background grab: 0 CU while waiting, shared with all Agents in warm pool by default.'
      }
      footer={
        <div className="flex items-center justify-end gap-2">
          <ActionButton variant="ghost" size="md" disabled={submitting} onClick={onClose}>
            {isZh ? '取消' : 'Cancel'}
          </ActionButton>
          <ActionButton
            type="submit"
            form={formId}
            variant="primary"
            size="md"
            icon={<Radar />}
            loading={submitting}
          >
            {isZh ? `加入 ${accelerator} 抢卡队列` : `Queue ${accelerator} Grab`}
          </ActionButton>
        </div>
      }
    >
      <form id={formId} onSubmit={handleSubmit} className="space-y-4">
        <div className="flex flex-wrap items-start justify-between gap-2 rounded-xl border border-line-faint bg-surface-1/80 px-3 py-2 text-[11.5px] leading-relaxed text-fg-secondary">
          <span className="flex items-start gap-2 min-w-0 flex-1">
            <Sparkles className="w-3.5 h-3.5 shrink-0 mt-0.5 text-[var(--accent-text)]" />
            <span>
              {isZh
                ? '新功能：在「账号与算力池」连接 Browser Bridge（真实浏览器扩展或本机浏览器）后，G4 / H100 / A100 抢卡会自动优先走真实 Colab 页面通道，成功率更高；Cookie 不上传，未连接时仍自动使用原 OAuth 通道。'
                : 'New: connect Browser Bridge (extension or local browser) in Accounts & Pool and G4 / H100 / A100 grabs prefer the real Colab page channel for higher success; cookies stay local and OAuth remains the automatic fallback.'}
            </span>
          </span>
          <a
            href="/pool"
            onClick={onClose}
            className="shrink-0 text-[11.5px] font-medium text-[var(--accent-text)] hover:underline cursor-pointer"
          >
            {isZh ? '去连接 →' : 'Connect →'}
          </a>
        </div>

        {/* GPU Tier Selector */}
        <div>
          <div className="mb-1.5 text-[12px] font-medium text-fg-secondary">
            {isZh ? '目标显卡型号' : 'Target GPU tier'}
          </div>
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-2">
            {gpuSpecs.map((spec) => {
              const active = accelerator === spec.accelerator;
              return (
                <button
                  key={spec.accelerator}
                  type="button"
                  onClick={() => setAccelerator(spec.accelerator)}
                  className={cn(
                    'rounded-2xl border p-2.5 text-left cursor-pointer transition-all',
                    active
                      ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-card)]'
                      : 'bg-surface-1/75 border-line-faint hover:bg-surface-2 hover:border-line-strong',
                  )}
                >
                  <div className="flex items-center justify-between gap-1.5">
                    <span className="ch-num inline-flex items-center gap-1.5 text-[12.5px] font-semibold text-fg">
                      <span
                        className="w-2 h-2 rounded-full shrink-0"
                        style={{ backgroundColor: getAcceleratorCssColor(spec.accelerator) }}
                      />
                      {spec.short_label}
                    </span>
                    {spec.vram_gb > 0 && (
                      <span className="ch-num text-[10.5px] text-fg-muted">{spec.vram_gb}G</span>
                    )}
                  </div>
                  <div className="ch-num mt-1 text-[11px] text-fg-muted">
                    ~{formatCU(spec.default_burn_rate_cu_hr)} CU/h
                  </div>
                </button>
              );
            })}
          </div>
        </div>

        {/* Name + Priority */}
        <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div>
            <label htmlFor={`${formId}-name`} className="block mb-1.5 text-[12px] font-medium text-fg-secondary">
              {isZh ? '任务名称（可选）' : 'Task label (optional)'}
            </label>
            <input
              id={`${formId}-name`}
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={`grab-${accelerator.toLowerCase()}-run`}
              spellCheck={false}
              className="ui-input font-mono ch-num"
            />
          </div>

          <div>
            <label htmlFor={`${formId}-priority`} className="block mb-1.5 text-[12px] font-medium text-fg-secondary">
              {isZh ? '排队优先级' : 'Queue priority'}
            </label>
            <select
              id={`${formId}-priority`}
              value={priority}
              onChange={(e) => setPriority(e.target.value as 'high' | 'normal' | 'low')}
              className="ui-input cursor-pointer"
            >
              <option value="high" className="bg-surface-2 text-fg">
                {isZh ? '高优先级 (P0 · 优先探测与热池接力)' : 'High (P0 · Priority probing)'}
              </option>
              <option value="normal" className="bg-surface-2 text-fg">
                {isZh ? '标准优先级（推荐）' : 'Normal (Recommended)'}
              </option>
              <option value="low" className="bg-surface-2 text-fg">
                {isZh ? '低优先级（空闲拾漏）' : 'Low (Background opportunistic)'}
              </option>
            </select>
          </div>
        </div>

        {/* Max wait + Warm hold presets */}
        <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div>
            <div className="mb-1.5 flex items-center gap-1.5 text-[12px] font-medium text-fg-secondary">
              <Clock className="w-3.5 h-3.5 text-fg-muted" />
              <span>{isZh ? '最长等待时间（超时自动取消）' : 'Max wait window'}</span>
            </div>
            <div className="grid grid-cols-4 gap-1.5">
              {WAIT_PRESETS.map((mins) => (
                <button
                  key={mins}
                  type="button"
                  onClick={() => setMaxWaitMin(mins)}
                  className={cn(
                    'ch-num h-8 rounded-xl border text-[12px] font-medium cursor-pointer transition-all',
                    maxWaitMin === mins
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-transparent font-semibold'
                      : 'bg-surface-1 text-fg-secondary border-line-faint hover:bg-surface-2 hover:text-fg',
                  )}
                >
                  {mins}m
                </button>
              ))}
            </div>
          </div>

          <div>
            <div className="mb-1.5 flex items-center gap-1.5 text-[12px] font-medium text-fg-secondary">
              <Flame className="w-3.5 h-3.5 text-[var(--amber)]" />
              <span>{isZh ? '抢到后热池自动保活时长' : 'Warm-pool hold after grab'}</span>
            </div>
            <div className="grid grid-cols-4 gap-1.5">
              {WARM_PRESETS.map((mins) => (
                <button
                  key={mins}
                  type="button"
                  onClick={() => setHoldWarmMin(mins)}
                  className={cn(
                    'ch-num h-8 rounded-xl border text-[12px] font-medium cursor-pointer transition-all',
                    holdWarmMin === mins
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-transparent font-semibold'
                      : 'bg-surface-1 text-fg-secondary border-line-faint hover:bg-surface-2 hover:text-fg',
                  )}
                >
                  {mins}m
                </button>
              ))}
            </div>
          </div>
        </div>

        {/* Account Selector + Strict GPU Toggle */}
        <InsetWell padding="md" className="space-y-3.5">
          <div>
            <label htmlFor={`${formId}-acc`} className="block mb-1.5 text-[12px] font-medium text-fg-secondary">
              {isZh ? '指定探测账号范围' : 'Account pool scope'}
            </label>
            <select
              id={`${formId}-acc`}
              value={accountSelector}
              onChange={(e) => setAccountSelector(e.target.value)}
              className="ui-input cursor-pointer"
            >
              <option value="" className="bg-surface-2 text-fg">
                {isZh ? '全池智能轮询（推荐 · 命中率最高）' : 'Entire healthy pool (recommended)'}
              </option>
              {accounts
                .filter((a) => a.enabled)
                .map((acc) => (
                  <option key={acc.id} value={acc.id} className="bg-surface-2 text-fg">
                    {displayEmail(acc.email)} ({formatCU(acc.schedulable_cu)} CU)
                  </option>
                ))}
            </select>
          </div>

          <div className="border-t border-line-faint" />

          {/* Post-grab ownership mode: Shared public pool (default) vs Workbench exclusive lock */}
          <div className="space-y-2">
            <div className="text-[12px] font-medium text-fg-secondary">
              {isZh ? '抢到后归属方式' : 'Post-grab ownership'}
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              <button
                type="button"
                aria-pressed={sharedPool}
                onClick={() => setSharedPool(true)}
                className={cn(
                  'rounded-xl border p-2.5 text-left cursor-pointer transition-all',
                  sharedPool
                    ? 'bg-surface-2 shadow-[var(--shadow-card)]'
                    : 'bg-surface-1/75 border-line-faint hover:bg-surface-2 hover:border-line-strong',
                )}
                style={
                  sharedPool
                    ? {
                        borderColor: 'var(--emerald)',
                        backgroundColor: 'color-mix(in srgb, var(--emerald-soft) 55%, var(--surface-2))',
                      }
                    : undefined
                }
              >
                <div className="flex items-center gap-1.5 text-[12px] font-semibold text-fg">
                  <Unlock
                    className="w-3.5 h-3.5 shrink-0"
                    style={{ color: sharedPool ? 'var(--emerald-text)' : undefined }}
                  />
                  <span>{isZh ? '共享给所有 Agent（推荐）' : 'Share with all Agents'}</span>
                </div>
                <p className="mt-1 text-[11px] leading-relaxed text-fg-secondary">
                  {isZh
                    ? '不锁卡，直接进公共热池保活：任意 Agent、终端与应用商店均可 0ms 领用；连排多张仍会各自抢出独立新卡。'
                    : 'Unlocked in public warm pool for 0ms claim by any Agent, Workbench, or App Store.'}
                </p>
              </button>

              <button
                type="button"
                aria-pressed={!sharedPool}
                onClick={() => setSharedPool(false)}
                className={cn(
                  'rounded-xl border p-2.5 text-left cursor-pointer transition-all',
                  !sharedPool
                    ? 'bg-surface-2 shadow-[var(--shadow-card)]'
                    : 'bg-surface-1/75 border-line-faint hover:bg-surface-2 hover:border-line-strong',
                )}
                style={
                  !sharedPool
                    ? {
                        borderColor: 'var(--sky)',
                        backgroundColor: 'color-mix(in srgb, var(--sky-soft) 55%, var(--surface-2))',
                      }
                    : undefined
                }
              >
                <div className="flex items-center gap-1.5 text-[12px] font-semibold text-fg">
                  <Lock
                    className="w-3.5 h-3.5 shrink-0"
                    style={{ color: !sharedPool ? 'var(--sky-text)' : undefined }}
                  />
                  <span>{isZh ? '锁定给工作台自己用' : 'Lock for Workbench only'}</span>
                </div>
                <p className="mt-1 text-[11px] leading-relaxed text-fg-secondary">
                  {isZh
                    ? '独占锁给 workbench-ui，防止后台 Agent 截胡；适合留给应用商店装 ComfyUI 或大模型专用。'
                    : 'Exclusively locked to workbench-ui so background Agents cannot claim it.'}
                </p>
              </button>
            </div>
          </div>

          <div className="border-t border-line-faint" />

          <div className="flex items-start justify-between gap-4">
            <div className="min-w-0">
              <div className="text-[12.5px] font-medium text-fg">
                {isZh ? `严格锁定 ${accelerator}（不降级换卡）` : `Strict ${accelerator} lock`}
              </div>
              <div className="mt-0.5 text-[11.5px] leading-relaxed text-fg-secondary">
                {accelerator === 'G4' || accelerator === 'H100' || accelerator === 'A100'
                  ? isZh
                    ? '开启后仅等待目标型号；关闭后将在 G4 / H100 / A100 (80G/40G) 大显存池内自动互降级，保底 ≥40GB 绝不降到 L4 或 T4。'
                    : 'When enabled, waits strictly for target tier; when off, falls back across ≥40GB flagship GPUs (G4/H100/A100) without dropping to L4/T4.'
                  : isZh
                    ? '开启后只等待目标型号，不会自动降级分配为其他卡。'
                    : 'Never downgrade to lower GPU tiers while waiting.'}
              </div>
            </div>
            <Switch
              checked={strictGpu}
              onChange={setStrictGpu}
              label={isZh ? '严格锁卡' : 'Strict GPU'}
              className="mt-0.5"
            />
          </div>

          <div className="rounded-lg border border-line-faint bg-surface-1/70 px-2.5 py-2 text-[11px] leading-relaxed text-fg-muted">
            {isZh
              ? '智能调度：空闲账号（0 张高配卡）绝对优先，无空闲号时才尝试已持卡账号并按真实 412 动态冷却；G4/H100 回落 A100 时会在 80GB 与 40GB 两个独立容量池之间自动交替探测。'
              : 'Smart scheduling: idle accounts (0 active high-tier GPUs) always probe first, falling back to occupied accounts only when none are idle (with dynamic 412 cooldown); G4/H100 fallback alternates between A100 80GB and 40GB pools.'}
          </div>
        </InsetWell>

        {errorMsg && (
          <div
            data-tone="coral"
            role="alert"
            className="flex items-start gap-2 rounded-xl border px-3.5 py-2.5 text-[12.5px]"
            style={{
              backgroundColor: 'var(--tone-soft)',
              borderColor: 'var(--tone-border)',
              color: 'var(--tone-fg)',
            }}
          >
            <AlertTriangle className="w-4 h-4 shrink-0 mt-px" />
            <span className="ch-num min-w-0 break-words">{errorMsg}</span>
          </div>
        )}
      </form>
    </DialogModal>
  );
}
