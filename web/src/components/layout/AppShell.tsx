import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  ArrowLeft,
  ArrowUpRight,
  Award,
  Camera,
  ChevronDown,
  ChevronRight,
  Cloud,
  CornerDownLeft,
  Eye,
  EyeOff,
  Gauge,
  Globe,
  KeyRound,
  Lock,
  LogOut,
  Moon,
  MoreHorizontal,
  PanelLeftClose,
  PanelLeftOpen,
  RefreshCw,
  Rocket,
  Route,
  Search,
  ShieldCheck,
  Sparkles,
  Sun,
  TerminalSquare,
  Users,
  X,
  Zap,
} from 'lucide-react';
import type {
  Account,
  DaemonHealthStatus,
  Experiment,
  QuotaSummary,
  RuntimeSession,
} from '../../types';
import {
  ADMIN_TOKEN_CHANGED_EVENT,
  ADMIN_TOKEN_STORAGE_KEY,
  api,
  APIError,
  clearStoredAdminToken,
  formatCU,
  getStoredAdminToken,
  setStoredAdminToken,
  UNAUTHORIZED_EVENT,
  type WSConnectionState,
} from '../../lib/api';
import { IS_STATIC_DEMO_BUILD } from '../../lib/demoSiteAdapter';
import {
  filterSupportedPoolAccounts,
  formatSSHGpuSummaryPill,
  formatUSD,
  getAccountPrimaryTitle,
  getAccountProvider,
  getSSHRentalExpiryStatus,
  getSSHSlotCounts,
  isAccountHealthCritical,
} from '../../lib/providers';
import { isAccountEnabledInPool } from '../../lib/accountOrder';
import { getSSHNodeDisplayState } from '../../lib/sshNodeState';
import {
  computeAccountCycleTotal as resolveAccountCycleCap,
  computeAccountRemainPct,
} from '../../lib/quota';
import { getFriendlySessionDisplay } from '../../lib/sessionLabels';
import {
  isStudioPinnedToSidebar,
  STUDIO_PIN_CHANGED_EVENT,
} from '../../lib/pluginSdk';
import { useI18n } from '../../i18n';
import { getObservatoryHomePath, type AppSection, type ParsedRoute } from './navigation';
import { preloadDevToolsGroup, preloadRouteSection } from '../../lib/routePreload';
import { ShareQuotaModal } from './ShareQuotaModal';
import { DEMO_ACCOUNTS } from './telemetryUi';
import {
  ActionButton,
  AnimatedNumber,
  CircularQuotaRing,
  cn,
  DialogModal,
  IconButton,
  openQuickStartGuide,
  StatusPill,
  type QuotaRingTone,
} from '../ui/primitives';
import {
  BrandMark,
  useNativeWindowControls,
  WindowsCaptionButtons,
} from '../ui/BrandLogo';

export interface AppShellProps {
  route: ParsedRoute & { navigate: (to: string, replace?: boolean) => void };
  summary: QuotaSummary;
  accounts?: Account[];
  experiments?: Experiment[];
  sessions?: RuntimeSession[];
  health: DaemonHealthStatus;
  wsState: WSConnectionState;
  offlineSnapshot: boolean;
  onRefreshTelemetry: () => void;
  onOpenConnectDrawer: (keyPrefix?: string) => void;
  onOpenSavingsReceipt?: () => void;
  children: React.ReactNode;
}

const SIDEBAR_COLLAPSED_KEY = 'colabhive.sidebar.collapsed';
const DISMISSED_ALERTS_KEY = 'colabhive_dismissed_alerts_v1';
const DEV_TOOL_SECTIONS: ReadonlyArray<AppSection> = ['workbench', 'router', 'settings'];

function readSidebarCollapsed(): boolean {
  try {
    return localStorage.getItem(SIDEBAR_COLLAPSED_KEY) === 'true';
  } catch {
    return false;
  }
}

function readDismissedAlerts(): string[] {
  try {
    const raw = localStorage.getItem(DISMISSED_ALERTS_KEY);
    if (!raw) return [];
    const parsed: unknown = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter((x): x is string => typeof x === 'string') : [];
  } catch {
    return [];
  }
}

/** Closes a popover on Escape or on a pointer press outside `[data-dismiss-scope=<scope>]`. */
function useDismiss(scope: string, open: boolean, onDismiss: () => void): void {
  const onDismissRef = useRef(onDismiss);
  onDismissRef.current = onDismiss;

  useEffect(() => {
    if (!open) return;
    const handlePointer = (e: PointerEvent) => {
      const target = e.target instanceof Element ? e.target : null;
      if (!target?.closest(`[data-dismiss-scope="${scope}"]`)) onDismissRef.current();
    };
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onDismissRef.current();
    };
    document.addEventListener('pointerdown', handlePointer);
    document.addEventListener('keydown', handleKey);
    return () => {
      document.removeEventListener('pointerdown', handlePointer);
      document.removeEventListener('keydown', handleKey);
    };
  }, [open, scope]);
}

// ============================================================================
// Account Ring & Live Sidebar Helpers
// ============================================================================

interface AccountRingChipData {
  id: string;
  shortLabel: string;
  identityLabel: string;
  quotaText: string;
  fullLabel: string;
  pct: number;
  cu: number;
  tone: QuotaRingTone;
  isContributor: boolean;
  healthLabel?: string;
}

function ringToneTextColor(tone: QuotaRingTone): string {
  if (tone === 'coral') return 'var(--coral-text)';
  if (tone === 'amber') return 'var(--amber-text)';
  if (tone === 'sky') return 'var(--sky-text)';
  return 'var(--emerald-text)';
}

function computeAccountPct(acc: Account): number {
  return Math.round(computeAccountRemainPct(acc));
}

function deriveAccountRingTone(acc: Account, pct: number): QuotaRingTone {
  const prov = getAccountProvider(acc);
  if (prov === 'ssh') {
    return getSSHNodeDisplayState(acc, false).ringTone;
  }
  if (prov === 'unknown') {
    return 'neutral';
  }
  if (isAccountHealthCritical(acc.health)) {
    return 'coral';
  }
  if (pct <= 15) {
    return 'coral';
  }
  if (pct <= 38 || acc.expiring_soon_cu > 0) {
    return pct <= 38 ? 'amber' : 'emerald';
  }
  if (acc.subscription_tier === 'FREE') {
    return 'sky';
  }
  return 'emerald';
}

function deriveShortAccountBaseLabel(acc: Account, zh: boolean, privacyMask: boolean): string {
  const prov = getAccountProvider(acc);
  if (prov === 'ssh') {
    if (!privacyMask) {
      const tag = acc.provider_meta?.remote_vendor?.trim();
      if (tag) return tag.length > 8 ? `${tag.slice(0, 7)}…` : tag;
    }
    return 'SSH';
  }
  if (acc.is_contributor) {
    if (privacyMask) return zh ? '共享' : 'Shared';
    const rawName = acc.alias?.replace(/^Contrib-/i, '').trim();
    if (rawName && rawName.length <= 8) return zh ? `${rawName} 共享` : rawName;
    return zh ? '共享' : 'Shared';
  }
  if (acc.subscription_tier === 'AI_ULTRA') return 'Ultra';
  if (acc.subscription_tier === 'PRO_PLUS') return 'Pro+';
  if (acc.subscription_tier === 'PRO') return 'Pro';
  if (acc.subscription_tier === 'PAYG') return 'PAYG';
  return 'Free';
}

function deriveShortAccountLabel(
  acc: Account,
  index: number,
  zh: boolean,
  privacyMask: boolean,
  allAccounts?: Account[],
): string {
  const base = deriveShortAccountBaseLabel(acc, zh, privacyMask);
  if (!allAccounts || allAccounts.length <= 1) {
    return base;
  }
  let totalSame = 0;
  let rank = 0;
  for (let i = 0; i < allAccounts.length; i += 1) {
    if (deriveShortAccountBaseLabel(allAccounts[i], zh, privacyMask) === base) {
      totalSame += 1;
      if (i === index) {
        rank = totalSame;
      }
    }
  }
  if (totalSame > 1 && rank > 0) {
    return `${base} #${rank}`;
  }
  return base;
}

function deriveAccountHealthBadge(acc: Account, zh: boolean): string | undefined {
  const h = acc.health as string;
  if (h === 'UNREACHABLE') return zh ? '主机失联' : 'Unreachable';
  if (h === 'EXPIRED') return zh ? '租期到期' : 'Expired';
  if (h === 'DEPLETED') return zh ? '余额耗尽' : 'Depleted';
  if (acc.health === 'AUTH_EXPIRED') return zh ? '需重新登录' : 'Re-auth';
  if (acc.health === 'PROXY_ERROR') return zh ? '代理异常' : 'Proxy err';
  if (acc.health === 'QUARANTINED_DENYLIST') return zh ? '已隔离' : 'Quarantined';
  if (acc.health === 'COOLDOWN_RATE_LIMIT') return zh ? '冷却中' : 'Cooldown';
  if (acc.health === 'PAUSED_MANUAL' || acc.health === 'PAUSED_CAP_REACHED') {
    return zh ? '已暂停' : 'Paused';
  }
  if (acc.health === 'REVOKED_BY_USER') return zh ? '已收回' : 'Revoked';
  return undefined;
}

interface LiveTaskRow {
  id: string;
  title: string;
  subtitle: string;
  gpuTag: string;
  progressText?: string;
  href: string;
  tone: 'emerald' | 'coral' | 'amber';
}

function buildLiveTaskRows(
  experiments: Experiment[],
  sessions: RuntimeSession[],
  accounts: Account[],
  summary: QuotaSummary,
  zh: boolean,
  offlineSnapshot = false,
): LiveTaskRow[] {
  const rows: LiveTaskRow[] = [];

  for (const exp of experiments) {
    if (exp.status === 'RUNNING' || exp.status === 'PROVISIONING') {
      const shardPcts = exp.shards?.map((s) => s.progress_pct ?? 0) ?? [];
      const avgPct =
        shardPcts.length > 0
          ? Math.round(shardPcts.reduce((a, b) => a + b, 0) / shardPcts.length)
          : Math.round((exp.completed_shards / Math.max(1, exp.num_shards)) * 100);
      rows.push({
        id: exp.id,
        title: exp.title || exp.id,
        subtitle: zh
          ? `工作中 · ${exp.running_shards || exp.num_shards} 分片并行 · ${formatCU(exp.aggregate_burn_rate_cu_hr)} CU/h`
          : `Running · ${exp.running_shards || exp.num_shards} shards · ${formatCU(exp.aggregate_burn_rate_cu_hr)} CU/h`,
        gpuTag: `${exp.num_shards}×${exp.accelerator}`,
        progressText: `${avgPct}%`,
        href: `/exp/${encodeURIComponent(exp.id)}`,
        tone: exp.failed_shards > 0 ? 'coral' : 'emerald',
      });
    }
  }

  for (const sess of sessions) {
    if (
      sess.status === 'BUSY' ||
      sess.status === 'PROVISIONING' ||
      sess.status === 'IDLE' ||
      sess.status === 'RECONNECTING'
    ) {
      const disp = getFriendlySessionDisplay(sess, zh);
      const gpus = sess.resources?.gpus ?? [];
      let maxUtil = 0;
      let vramBytes = 0;
      for (const g of gpus) {
        const u = g.gpu_utilization > 1 ? g.gpu_utilization / 100 : g.gpu_utilization;
        if (u > maxUtil) maxUtil = u;
        if (g.memory_used_bytes > 0) vramBytes += g.memory_used_bytes;
      }
      const gpuPct = Math.round(maxUtil * 100);
      const vramGB = vramBytes / (1024 * 1024 * 1024);
      const isWarmFree = Boolean(sess.warm_pool_held && !(sess.lease_holder || '').trim());
      const isLocked = sess.lease_state === 'LOCKED' || Boolean((sess.lease_holder || '').trim() && !isWarmFree);
      const isComputing = sess.status === 'BUSY' || gpuPct >= 8 || Boolean(sess.worker?.alive);
      rows.push({
        id: sess.id,
        title: disp.isLLM ? disp.prefixedTitle : sess.notebook_name || sess.name || sess.id,
        subtitle: disp.isLLM
          ? zh
            ? `大模型推理服务 (/v1) · ${formatCU(sess.burn_rate_cu_hr)} CU/h`
            : `LLM Inference (/v1) · ${formatCU(sess.burn_rate_cu_hr)} CU/h`
          : sess.adopted_external
            ? zh
              ? `云端在跑实例（已自动同步） · ${formatCU(sess.burn_rate_cu_hr)} CU/h`
              : `Synced Cloud VM · ${formatCU(sess.burn_rate_cu_hr)} CU/h`
            : isComputing
              ? zh
                ? `${gpuPct >= 8 ? `计算中 ${gpuPct}%` : '执行中'}${vramGB >= 1 ? ` · 显存 ${vramGB.toFixed(0)}G` : ''}`
                : `${gpuPct >= 8 ? `Computing ${gpuPct}%` : 'Busy'}${vramGB >= 1 ? ` · ${vramGB.toFixed(0)}G VRAM` : ''}`
              : isWarmFree
                ? zh
                  ? '温池待领 · 排队可秒接管'
                  : 'Warm Pool · 0ms claim ready'
                : isLocked
                  ? zh
                    ? `已锁占用${vramGB >= 1 ? ` · 显存 ${vramGB.toFixed(0)}G` : ' · 独占中'}`
                    : `Locked${vramGB >= 1 ? ` · ${vramGB.toFixed(0)}G VRAM` : ''}`
                  : zh
                    ? `空闲可复用 · Keepalive ${sess.keepalive_healthy ? '正常' : '重连'}`
                    : `Idle · ${formatCU(sess.burn_rate_cu_hr)} CU/h`,
        gpuTag: sess.accelerator,
        href: disp.isLLM ? '/apps/llm' : `/exp/${encodeURIComponent(sess.id)}`,
        tone: disp.isLLM
          ? 'amber'
          : isComputing && !sess.adopted_external
            ? 'coral'
            : 'emerald',
      });
    }
  }

  // Fallback derived from accounts' active_session_summary
  if (rows.length === 0 && summary.active_vms > 0) {
    const workingAccounts = accounts.filter((a) => a.active_session_summary || a.active_assignments > 0);
    if (offlineSnapshot && workingAccounts.length > 0) {
      rows.push({
        id: 'live-exp-qwen',
        title: zh ? 'Qwen3-27B 4×G4 评测 · 76%' : 'Qwen3-27B 4×G4 Eval · 76%',
        subtitle: zh
          ? '工作中 · Keepalive 8s · Waste-Zero 调度'
          : 'Running · Keepalive 8s · Waste-Zero routing',
        gpuTag: `${Math.max(2, workingAccounts.length)}×G4`,
        href: '/exp',
        tone: 'coral',
      });
      if (workingAccounts.length >= 2) {
        rows.push({
          id: 'live-sess-a100',
          title: zh ? 'Claude A100 推理沙盒' : 'Claude A100 Eval Sandbox',
          subtitle: zh ? '在线保活 · 显存缓存已固定' : 'Sticky kernel · VRAM cache warm',
          gpuTag: 'A100',
          href: '/exp',
          tone: 'emerald',
        });
      }
    } else if (workingAccounts.length > 0) {
      for (const acc of workingAccounts.slice(0, 2)) {
        rows.push({
          id: `live-acc-${acc.id}`,
          title:
            acc.active_session_summary ||
            (zh
              ? `${acc.alias || (acc.email || '').split('@')[0] || acc.id} 云端在跑实例`
              : `${acc.alias || (acc.email || '').split('@')[0] || acc.id} Cloud VM`),
          subtitle: zh
            ? `云端在跑实例 · ${formatCU(acc.live_burn_rate_cu_hr)} CU/h`
            : `Synced Cloud VM · ${formatCU(acc.live_burn_rate_cu_hr)} CU/h`,
          gpuTag: `${acc.active_assignments || 1} GPU`,
          href: '/exp',
          tone: 'emerald',
        });
      }
    }
  }

  return rows;
}

interface WatchlistNotice {
  id: string;
  title: string;
  subtitle: string;
  tone: 'coral' | 'amber' | 'emerald';
  href: string;
}

function daysUntilIso(iso?: string): number | null {
  if (!iso) return null;
  const ms = Date.parse(iso) - Date.now();
  if (Number.isNaN(ms)) return null;
  return Math.max(0, Math.ceil(ms / (24 * 3600 * 1000)));
}

function buildWatchlistNotices(
  accounts: Account[],
  zh: boolean,
  privacyMask: boolean,
): WatchlistNotice[] {
  const notices: WatchlistNotice[] = [];

  // 1. Critical health, SSH rental expiry, or low Colab CU (skip unsupported legacy rows, P1-7 / D-4)
  for (let i = 0; i < accounts.length; i += 1) {
    const acc = accounts[i];
    const prov = getAccountProvider(acc);
    if (prov === 'unknown') continue;
    const pct = computeAccountPct(acc);
    const name = deriveShortAccountLabel(acc, i, zh, privacyMask, accounts);

    const h = acc.health as string;
    if (
      h === 'AUTH_EXPIRED' ||
      h === 'PROXY_ERROR' ||
      h === 'UNREACHABLE' ||
      h === 'EXPIRED'
    ) {
      const sshState = prov === 'ssh' ? getSSHNodeDisplayState(acc, zh) : null;
      notices.push({
        id: `crit-${acc.id}`,
        title:
          h === 'UNREACHABLE'
            ? zh
              ? `${name} · ${sshState?.isHostKeyMismatch ? 'SSH 主机指纹已变更' : 'SSH 主机无法连接'}`
              : `${name} · ${sshState?.isHostKeyMismatch ? 'SSH host key changed' : 'SSH host unreachable'}`
            : h === 'EXPIRED'
              ? zh
                ? `${name} · 租期已到期`
                : `${name} · Rental expired`
              : prov === 'ssh'
                ? zh
                  ? `${name} · SSH 连接异常`
                  : `${name} · SSH connection check needed`
                : zh
                  ? `${name} · 凭证或代理需处理`
                  : `${name} · Sign-in / proxy check needed`,
        subtitle:
          acc.health_reason?.trim()
            ? acc.health_reason.trim()
            : h === 'EXPIRED'
              ? zh
                ? '建议清理远端工作目录并移除到期节点'
                : 'Wipe remote workspace and remove expired node'
              : zh
                ? '点击前往账号池一键修复'
                : 'Open Account Pool to reconnect',
        tone: 'coral',
        href: '/pool',
      });
      continue;
    }

    if (prov === 'ssh') {
      const exp = getSSHRentalExpiryStatus(acc.provider_meta?.rental_expires_at, zh);
      if (exp.hasExpiry && (exp.expired || exp.warning)) {
        notices.push({
          id: `ssh-exp-${acc.id}`,
          title: `${name} · ${exp.badgeText}`,
          subtitle: exp.expired
            ? zh
              ? '建议立即退租并一键清理远端工作目录'
              : 'Wipe remote workspace and remove expired node'
            : zh
              ? '退租前可在账号池一键清理远端缓存'
              : 'Use Pre-Checkout Wipe in Account Pool before expiry',
          tone: exp.expired || exp.urgent ? 'coral' : 'amber',
          href: '/pool',
        });
      }
      continue;
    }

    if (pct <= 18) {
      notices.push({
        id: `low-${acc.id}`,
        title: zh
          ? `${name} · 仅剩 ${Math.round(acc.schedulable_cu)} CU (${pct}%)`
          : `${name} · ${Math.round(acc.schedulable_cu)} CU left (${pct}%)`,
        subtitle: zh ? '余量偏低，已自动降权至替补席' : 'Low balance, deprioritized automatically',
        tone: 'coral',
        href: '/pool',
      });
    }
  }

  // 2. Expiring Colab batch quota notice (e.g. Pro+ #2 · 118 CU 剩N天到期)
  for (let i = 0; i < accounts.length; i += 1) {
    if (notices.length >= 3) break;
    const acc = accounts[i];
    if (getAccountProvider(acc) === 'colab' && acc.expiring_soon_cu > 0) {
      const days = daysUntilIso(acc.earliest_batch_expires_at) ?? 4;
      const name = deriveShortAccountLabel(acc, i, zh, privacyMask, accounts);
      notices.push({
        id: `exp-${acc.id}`,
        title: zh
          ? `${name} · ${Math.round(acc.expiring_soon_cu)} CU 剩${days}天到期`
          : `${name} · ${Math.round(acc.expiring_soon_cu)} CU expires in ${days}d`,
        subtitle: zh
          ? 'Waste-Zero 策略优先消耗防浪费'
          : 'Prioritized by Waste-Zero anti-waste routing',
        tone: days <= 7 ? 'coral' : 'amber',
        href: '/pool',
      });
    }
  }

  // 3. Contributor safety floor notice (e.g. Alice 共享 · 60 CU 保底保护中)
  for (let i = 0; i < accounts.length; i += 1) {
    if (notices.length >= 3) break;
    const acc = accounts[i];
    if (acc.is_contributor) {
      const floor = Math.round(acc.guardrails?.min_reserve_cu ?? 50);
      const name = deriveShortAccountLabel(acc, i, zh, privacyMask, accounts);
      notices.push({
        id: `contrib-${acc.id}`,
        title: zh
          ? `${name} · ${floor} CU 保底保护中`
          : `${name} · ${floor} CU reserve floor active`,
        subtitle: zh
          ? '云盘隔离锁死 · 低于保底自动停用'
          : 'Drive isolated · Stops automatically at reserve floor',
        tone: 'emerald',
        href: '/pool',
      });
    }
  }

  // Fallback if custom pool has neither expiring nor contributor accounts
  if (notices.length === 0 && accounts[0]) {
    const first = accounts[0];
    const prov = getAccountProvider(first);
    const pct = computeAccountPct(first);
    if (prov === 'ssh') {
      const slots = getSSHSlotCounts(first);
      notices.push({
        id: `ok-${first.id}`,
        title: zh
          ? `SSH 节点在线 · ${slots.free}/${slots.total} 卡空闲`
          : `SSH GPU node online · ${slots.free}/${slots.total} GPUs free`,
        subtitle: zh ? '多卡算力随时可调度，无临期风险' : 'Multi-GPU slots ready with no expiry alerts',
        tone: 'emerald',
        href: '/pool',
      });
    } else {
      notices.push({
        id: `ok-${first.id}`,
        title: zh
          ? `主力卡池充裕 · 剩余 ${Math.round(first.schedulable_cu)} CU (${pct}%)`
          : `Primary pool healthy · ${Math.round(first.schedulable_cu)} CU (${pct}%)`,
        subtitle: zh ? '全部账号节奏健康，无临期风险' : 'All pooled accounts are on a healthy pace',
        tone: 'emerald',
        href: '/pool',
      });
    }
  }

  return notices.slice(0, 3);
}

// ============================================================================
// Admin Token Popover Form & Mobile Menu Row
// ============================================================================

interface AdminTokenFormProps {
  zh: boolean;
  draft: string;
  authRequired?: boolean;
  hasToken?: boolean;
  onDraftChange: (value: string) => void;
  onSubmit: (e: React.FormEvent) => void;
  onLock?: () => void;
  onCancel: () => void;
  saveLabel: string;
  cancelLabel: string;
}

function AdminTokenForm({
  zh,
  draft,
  authRequired,
  hasToken,
  onDraftChange,
  onSubmit,
  onLock,
  onCancel,
  saveLabel,
  cancelLabel,
}: AdminTokenFormProps) {
  return (
    <form onSubmit={onSubmit} className="space-y-2.5">
      <div>
        <div className="text-[12.5px] font-semibold text-fg">
          {authRequired
            ? zh
              ? '管理员访问口令'
              : 'Admin Access Token'
            : zh
              ? '管理员访问口令（可选）'
              : 'Admin access token (optional)'}
        </div>
        <p className="mt-0.5 text-[11.5px] leading-relaxed text-fg-muted">
          {authRequired
            ? zh
              ? '当前服务已开启访问保护，可在此更换口令或立即锁定控制台。'
              : 'Access protection is active. Update your token or lock the console below.'
            : zh
              ? '如果本地服务设置了访问口令，在这里填写。只在自己电脑上用可以留空。'
              : 'Enter it only if your local service requires one. Leave empty on your own machine.'}
        </p>
      </div>
      <input
        type="password"
        value={draft}
        onChange={(e) => onDraftChange(e.target.value)}
        placeholder={zh ? '粘贴管理员口令' : 'Paste admin token'}
        autoComplete="off"
        className="ui-input ch-num"
      />
      <div className="flex items-center justify-between gap-1.5 pt-0.5">
        {(authRequired || hasToken) && onLock ? (
          <ActionButton
            variant="ghost"
            size="xs"
            icon={<LogOut />}
            onClick={onLock}
            style={{ color: 'var(--coral-text)' }}
          >
            {zh ? '退出登录 / 锁定' : 'Lock / Sign Out'}
          </ActionButton>
        ) : (
          <span />
        )}
        <div className="flex items-center gap-1.5">
          <ActionButton variant="ghost" onClick={onCancel}>
            {cancelLabel}
          </ActionButton>
          <ActionButton variant="primary" type="submit">
            {saveLabel}
          </ActionButton>
        </div>
      </div>
    </form>
  );
}

// ============================================================================
// Admin Access Gate (`ColabHive 管理控制台验证` — Warm-Neutral Apple Studio Card)
// ============================================================================

function AdminAccessGateScreen({
  zh,
  theme,
  health,
  languageSwitchTitle,
  themeSwitchTitle,
  onToggleLocale,
  onToggleTheme,
  onUnlocked,
}: {
  zh: boolean;
  theme: 'light' | 'dark';
  health: DaemonHealthStatus;
  languageSwitchTitle: string;
  themeSwitchTitle: string;
  onToggleLocale: () => void;
  onToggleTheme: () => void;
  onUnlocked: (verifiedToken: string) => void;
}) {
  const [tokenInput, setTokenInput] = useState('');
  const [showToken, setShowToken] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    const raf = window.requestAnimationFrame(() => inputRef.current?.focus());
    return () => window.cancelAnimationFrame(raf);
  }, []);

  const isCloud = health.deployment_mode === 'cloud';

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    const cleaned = tokenInput.trim();
    if (!cleaned) {
      setErrorMsg(
        zh ? '请输入管理员访问口令 (COLABHIVE_ADMIN_TOKEN)' : 'Please enter your COLABHIVE_ADMIN_TOKEN',
      );
      return;
    }
    if (cleaned.startsWith('ch_sk_')) {
      setErrorMsg(
        zh
          ? '这是 AI 助手专用受限密钥 (ch_sk_…)，仅用于远程 MCP 算力调用；管理控制台请输入管理员口令 (COLABHIVE_ADMIN_TOKEN)'
          : 'This is a scoped ch_sk_… agent key for MCP compute calls. Enter COLABHIVE_ADMIN_TOKEN to unlock the admin console.',
      );
      return;
    }

    setVerifying(true);
    setErrorMsg(null);
    try {
      await api.verifyAdminToken(cleaned);
      setStoredAdminToken(cleaned);
      onUnlocked(cleaned);
    } catch (err) {
      if (err instanceof APIError) {
        if (err.status === 429) {
          setErrorMsg(
            zh
              ? '验证尝试过于频繁，已触发防爆破保护，请稍候约 60 秒再试'
              : 'Too many failed attempts. Temporarily rate-limited — please retry in 60 seconds.',
          );
        } else if (err.status === 401 || err.status === 403) {
          setErrorMsg(
            zh
              ? '管理员访问口令无效，请核对启动参数 --admin-token 或环境变量 COLABHIVE_ADMIN_TOKEN'
              : 'Invalid admin token. Verify --admin-token or COLABHIVE_ADMIN_TOKEN on your server.',
          );
        } else {
          setErrorMsg(err.message);
        }
      } else {
        setErrorMsg(
          zh ? '无法连接服务端进行口令校验，请检查网络后重试' : 'Could not reach server to verify token.',
        );
      }
    } finally {
      setVerifying(false);
    }
  };

  return (
    <div
      className="min-h-dvh flex flex-col text-fg"
      style={{ backgroundColor: 'var(--surface-0)' }}
    >
      <header
        data-colabhive-drag
        className="h-14 px-5 sm:px-7 flex items-center justify-between gap-3 shrink-0"
      >
        <div className="flex items-center gap-2.5 min-w-0">
          <BrandMark />
          <span className="ui-title text-[15px] font-semibold tracking-tight">ColabHive</span>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          <ActionButton
            variant="ghost"
            icon={<Globe />}
            onClick={onToggleLocale}
            title={languageSwitchTitle}
          >
            {zh ? '中文' : 'EN'}
          </ActionButton>
          <IconButton label={themeSwitchTitle} onClick={onToggleTheme}>
            {theme === 'dark' ? <Moon className="w-4 h-4" /> : <Sun className="w-4 h-4" />}
          </IconButton>
          <WindowsCaptionButtons zh={zh} />
        </div>
      </header>

      <main className="flex-1 flex items-center justify-center px-4 py-8">
        <div
          className="w-full max-w-[432px] rounded-[22px] border p-6 sm:p-7 space-y-5"
          style={{
            backgroundColor: 'var(--surface-2)',
            borderColor: 'var(--border-subtle)',
            boxShadow: 'var(--shadow-card)',
          }}
        >
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <span
                className="inline-flex items-center justify-center w-10 h-10 rounded-[13px]"
                style={{
                  backgroundColor: 'var(--brand-bg)',
                  boxShadow: '0 2px 8px rgba(0, 0, 0, 0.14)',
                }}
              >
                <Lock className="w-[18px] h-[18px] text-white" />
              </span>

              <StatusPill
                tone={isCloud ? 'sky' : 'emerald'}
                size="sm"
                icon={isCloud ? <Cloud /> : <ShieldCheck />}
              >
                {isCloud
                  ? zh
                    ? '云端部署模式 · Cloud Server'
                    : 'Cloud Server Mode'
                  : zh
                    ? '本地安全模式'
                    : 'Local Protected Mode'}
              </StatusPill>
            </div>

            <div className="space-y-1">
              <h1 className="text-[19px] font-bold tracking-tight text-fg">
                {zh ? 'ColabHive 管理控制台验证' : 'ColabHive Admin Access Gate'}
              </h1>
              <p className="text-[12.5px] leading-relaxed text-fg-secondary">
                {isCloud
                  ? zh
                    ? '当前运行于云端安全隔离模式。请输入管理员口令 (COLABHIVE_ADMIN_TOKEN) 解锁账号池、保险箱与路由策略控制台。'
                    : 'Running in hardened Cloud Server mode. Enter COLABHIVE_ADMIN_TOKEN to unlock the account pool, vault, and router console.'
                  : zh
                    ? '当前节点已配置管理员访问保护。验证口令后即可管理 Google 算力池与 AI 路由配置。'
                    : 'This node requires administrator authentication. Verify your token to manage pooled accounts and routing.'}
              </p>
            </div>
          </div>

          <form onSubmit={handleSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <label
                htmlFor="colabhive-admin-gate-token"
                className="flex items-center justify-between text-[12px] font-semibold text-fg-secondary"
              >
                <span>{zh ? '管理员访问口令' : 'Admin Bearer Token'}</span>
                <span className="ch-num font-normal text-[11px] text-fg-muted">
                  COLABHIVE_ADMIN_TOKEN
                </span>
              </label>

              <div className="relative">
                <input
                  ref={inputRef}
                  id="colabhive-admin-gate-token"
                  type={showToken ? 'text' : 'password'}
                  value={tokenInput}
                  onChange={(e) => {
                    setTokenInput(e.target.value);
                    if (errorMsg) setErrorMsg(null);
                  }}
                  placeholder={zh ? '输入或粘贴管理员口令…' : 'Enter admin token…'}
                  autoComplete="current-password"
                  spellCheck={false}
                  className="ui-input ch-num h-10 pr-10 text-[13px] w-full"
                />
                <button
                  type="button"
                  onClick={() => setShowToken((v) => !v)}
                  aria-label={
                    showToken
                      ? zh
                        ? '隐藏口令'
                        : 'Hide token'
                      : zh
                        ? '显示口令'
                        : 'Show token'
                  }
                  title={
                    showToken
                      ? zh
                        ? '隐藏口令'
                        : 'Hide token'
                      : zh
                        ? '显示口令'
                        : 'Show token'
                  }
                  className="absolute right-2 top-1/2 -translate-y-1/2 inline-flex items-center justify-center w-7 h-7 rounded-lg text-fg-muted hover:text-fg hover:bg-[var(--hover-fill)] transition-colors cursor-pointer bg-transparent border-0"
                >
                  {showToken ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
                </button>
              </div>
            </div>

            {errorMsg && (
              <div
                role="alert"
                data-tone="coral"
                className="flex items-start gap-2 rounded-xl border px-3.5 py-2.5 text-[12px] leading-relaxed"
                style={{
                  backgroundColor: 'var(--coral-soft)',
                  borderColor: 'var(--coral-border)',
                  color: 'var(--coral-text)',
                }}
              >
                <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                <span>{errorMsg}</span>
              </div>
            )}

            <ActionButton
              variant="primary"
              size="md"
              type="submit"
              fullWidth
              loading={verifying}
              icon={<ShieldCheck />}
            >
              {zh ? '验证并进入控制台' : 'Verify & Unlock Console'}
            </ActionButton>
          </form>

          <div
            className="pt-3.5 border-t flex items-center justify-between gap-2 text-[11px] text-fg-muted"
            style={{ borderColor: 'var(--border-faint)' }}
          >
            <span className="inline-flex items-center gap-1.5">
              <ShieldCheck className="w-3.5 h-3.5 shrink-0 text-[var(--emerald-text)]" />
              {zh
                ? '口令仅保存在当前浏览器本地 · AES-256-GCM 保险箱'
                : 'Stored locally in browser · AES-256-GCM vault'}
            </span>
            <span className="ch-num shrink-0">v{health.version || '1.0.0'}</span>
          </div>
        </div>
      </main>
    </div>
  );
}

interface MenuRowProps {
  icon: React.ReactNode;
  label: React.ReactNode;
  value?: React.ReactNode;
  active?: boolean;
  onClick?: () => void;
  href?: string;
}

function MenuRow({ icon, label, value, active, onClick, href }: MenuRowProps) {
  const className =
    'flex items-center gap-2.5 w-full h-9 px-2.5 rounded-lg text-left text-[13px] no-underline cursor-pointer text-fg transition-colors hover:bg-[var(--hover-fill)]';
  const inner = (
    <>
      <span
        className="shrink-0 [&>svg]:w-4 [&>svg]:h-4"
        style={{ color: active ? 'var(--emerald-text)' : 'var(--text-secondary)' }}
      >
        {icon}
      </span>
      <span className="flex-1 truncate">{label}</span>
      {value != null && <span className="shrink-0 text-[12px] text-fg-muted">{value}</span>}
    </>
  );
  if (href) {
    return (
      <a href={href} onClick={onClick} className={className}>
        {inner}
      </a>
    );
  }
  return (
    <button type="button" onClick={onClick} className={className}>
      {inner}
    </button>
  );
}

// ============================================================================
// Quick-Jump Palette Modal (`⌘K`)
// ============================================================================

interface QuickJumpItem {
  id: string;
  group: string;
  title: string;
  subtitle: string;
  badge?: React.ReactNode;
  icon: React.ReactNode;
  onSelect: () => void;
}

function QuickSearchModal({
  open,
  onClose,
  zh,
  placeholder,
  items,
}: {
  open: boolean;
  onClose: () => void;
  zh: boolean;
  placeholder: string;
  items: QuickJumpItem[];
}) {
  const [query, setQuery] = useState('');
  const [activeIndex, setActiveIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (!open) return;
    setQuery('');
    setActiveIndex(0);
    const frame = window.requestAnimationFrame(() => inputRef.current?.focus());
    return () => window.cancelAnimationFrame(frame);
  }, [open]);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return items;
    return items.filter(
      (item) =>
        item.title.toLowerCase().includes(q) ||
        item.subtitle.toLowerCase().includes(q) ||
        item.group.toLowerCase().includes(q),
    );
  }, [items, query]);

  useEffect(() => {
    setActiveIndex(0);
  }, [query]);

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (filtered.length === 0) return;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setActiveIndex((prev) => (prev + 1) % filtered.length);
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      setActiveIndex((prev) => (prev - 1 + filtered.length) % filtered.length);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      const picked = filtered[activeIndex] ?? filtered[0];
      if (picked) {
        onClose();
        picked.onSelect();
      }
    }
  };

  return (
    <DialogModal
      open={open}
      onClose={onClose}
      size="lg"
      icon={<Search />}
      title={zh ? '快速跳转与全局搜索' : 'Quick Jump & Search'}
      subtitle={
        zh
          ? '搜索页面、Colab 账号余额、运行中实验或一键接入 AI 助手'
          : 'Jump to routes, pooled accounts, live jobs, or AI tools'
      }
      className="space-y-3"
    >
      <div className="relative" onKeyDown={handleKeyDown}>
        <Search className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-fg-muted" />
        <input
          ref={inputRef}
          type="text"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder={placeholder}
          className="ui-input h-10 pl-9 pr-14 text-[13.5px]"
        />
        <kbd className="ch-num pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 px-1.5 py-0.5 rounded text-[10.5px] text-fg-muted border border-line-faint bg-surface-1">
          ESC
        </kbd>
      </div>

      {filtered.length === 0 ? (
        <div className="py-8 text-center text-[13px] text-fg-muted">
          {zh ? '没有找到匹配的页面、账号或实验' : 'No matching routes, accounts, or experiments'}
        </div>
      ) : (
        <div className="max-h-[340px] overflow-y-auto space-y-1 pr-0.5 pb-2">
          {filtered.map((item, idx) => {
            const active = idx === activeIndex;
            return (
              <button
                key={item.id}
                type="button"
                onMouseEnter={() => setActiveIndex(idx)}
                onClick={() => {
                  onClose();
                  item.onSelect();
                }}
                className={cn(
                  'flex items-center gap-3 w-full px-3 py-2.5 rounded-xl text-left cursor-pointer transition-colors',
                  active ? 'bg-surface-1 text-fg' : 'text-fg-secondary hover:bg-[var(--hover-fill)]',
                )}
              >
                <span className="flex items-center justify-center w-8 h-8 rounded-lg shrink-0 bg-surface-2 border border-line text-fg [&>svg]:w-4 [&>svg]:h-4">
                  {item.icon}
                </span>
                <span className="flex-1 min-w-0">
                  <span className="flex items-center gap-2">
                    <span className="truncate text-[13.5px] font-semibold text-fg">
                      {item.title}
                    </span>
                    <span className="shrink-0 text-[10.5px] px-1.5 py-0.5 rounded-full bg-[var(--neutral-soft)] text-fg-muted">
                      {item.group}
                    </span>
                  </span>
                  <span className="block truncate text-[11.5px] text-fg-muted">
                    {item.subtitle}
                  </span>
                </span>
                {item.badge != null && <span className="shrink-0">{item.badge}</span>}
                <CornerDownLeft
                  className={cn(
                    'w-3.5 h-3.5 shrink-0 transition-opacity',
                    active ? 'opacity-75 text-fg' : 'opacity-0',
                  )}
                />
              </button>
            );
          })}
        </div>
      )}
    </DialogModal>
  );
}

// ============================================================================
// Flat Sidebar Navigation Definitions (Equal-Weight 14px Primary Rows!)
// ============================================================================

interface FlatNavItem {
  key: string;
  section?: AppSection;
  activeSections?: AppSection[];
  href?: string;
  onClick?: () => void;
  label: string;
  icon: React.ComponentType<{ className?: string; style?: React.CSSProperties }>;
  trailing?: React.ReactNode;
  liveDot?: 'emerald' | 'coral';
  externalHint?: boolean;
}

export function AppShell({
  route,
  summary,
  accounts: accountsProp,
  experiments = [],
  sessions = [],
  health,
  wsState,
  offlineSnapshot,
  onRefreshTelemetry,
  onOpenConnectDrawer,
  children,
}: AppShellProps) {
  const {
    locale,
    toggleLocale,
    theme,
    toggleTheme,
    privacyMask,
    togglePrivacyMask,
    displayEmail,
    t,
  } = useI18n();
  const zh = locale === 'zh-CN';

  const accounts = accountsProp ?? (offlineSnapshot ? DEMO_ACCOUNTS : []);

  const [collapsed, setCollapsed] = useState<boolean>(readSidebarCollapsed);
  const [devToolsOpen, setDevToolsOpen] = useState<boolean>(() =>
    DEV_TOOL_SECTIONS.includes(route.section),
  );
  const [dismissedAlerts, setDismissedAlerts] = useState<string[]>(readDismissedAlerts);
  const [searchOpen, setSearchOpen] = useState(false);
  const [shareModalOpen, setShareModalOpen] = useState(false);
  const [authPopoverOpen, setAuthPopoverOpen] = useState(false);
  const [poolPopoverOpen, setPoolPopoverOpen] = useState(false);
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const [mobileTokenOpen, setMobileTokenOpen] = useState(false);
  const [adminTokenDraft, setAdminTokenDraft] = useState<string>(
    () => getStoredAdminToken() || '',
  );
  const [hasAdminToken, setHasAdminToken] = useState<boolean>(() => Boolean(getStoredAdminToken()));
  const [authGateLocked, setAuthGateLocked] = useState<boolean>(false);
  const [retrying, setRetrying] = useState(false);
  const [connectedAgentCount, setConnectedAgentCount] = useState<number>(0);

  useEffect(() => {
    if (health.auth_required && !hasAdminToken) return;
    let alive = true;
    const refreshAgents = () => {
      api
        .listAgentClients()
        .then((list) => {
          if (!alive || !Array.isArray(list)) return;
          setConnectedAgentCount(list.filter((c) => c.injected).length);
        })
        .catch(() => {});
    };
    refreshAgents();
    window.addEventListener('colabhive:agent-connected', refreshAgents);
    return () => {
      alive = false;
      window.removeEventListener('colabhive:agent-connected', refreshAgents);
    };
  }, [health.auth_required, hasAdminToken]);

  useEffect(() => {
    const handleUnauthorized = () => {
      setAuthGateLocked(true);
    };
    const handleTokenChanged = () => {
      const tok = getStoredAdminToken();
      setHasAdminToken(Boolean(tok));
      setAdminTokenDraft(tok || '');
      if (tok) {
        setAuthGateLocked(false);
      }
    };
    const handleStorage = (e: StorageEvent) => {
      if (
        e.key === null ||
        e.key === ADMIN_TOKEN_STORAGE_KEY ||
        e.key === 'ch_admin_token'
      ) {
        handleTokenChanged();
        if (!getStoredAdminToken()) {
          setAuthGateLocked(true);
        }
      }
    };
    window.addEventListener(UNAUTHORIZED_EVENT, handleUnauthorized);
    window.addEventListener(ADMIN_TOKEN_CHANGED_EVENT, handleTokenChanged);
    window.addEventListener('storage', handleStorage);
    return () => {
      window.removeEventListener(UNAUTHORIZED_EVENT, handleUnauthorized);
      window.removeEventListener(ADMIN_TOKEN_CHANGED_EVENT, handleTokenChanged);
      window.removeEventListener('storage', handleStorage);
    };
  }, []);

  useEffect(() => {
    if (DEV_TOOL_SECTIONS.includes(route.section)) {
      setDevToolsOpen(true);
    }
  }, [route.section]);

  useEffect(() => {
    try {
      localStorage.setItem(SIDEBAR_COLLAPSED_KEY, String(collapsed));
    } catch {
      // Ignore storage access errors in private browsing contexts
    }
  }, [collapsed]);

  useEffect(() => {
    try {
      localStorage.setItem(DISMISSED_ALERTS_KEY, JSON.stringify(dismissedAlerts));
    } catch {
      // Ignore storage access errors in private browsing contexts
    }
  }, [dismissedAlerts]);

  const dismissAlert = useCallback((alertId: string) => {
    setDismissedAlerts((prev) => (prev.includes(alertId) ? prev : [...prev, alertId]));
  }, []);

  useEffect(() => {
    if (!retrying) return;
    const timer = window.setTimeout(() => setRetrying(false), 900);
    return () => window.clearTimeout(timer);
  }, [retrying]);

  // Global Cmd+K / Ctrl+K shortcut for the Quick-Jump Search Palette
  useEffect(() => {
    if (route.isPublicPortal) return;
    const handleKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setSearchOpen((prev) => !prev);
      }
    };
    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
  }, [route.isPublicPortal]);

  // Zero-flash theme switch
  const themeSwitchTimerRef = useRef<number | null>(null);
  const themeSwitchRafRef = useRef<number | null>(null);

  const cancelThemeSwitchRelease = useCallback(() => {
    if (themeSwitchTimerRef.current !== null) {
      window.clearTimeout(themeSwitchTimerRef.current);
      themeSwitchTimerRef.current = null;
    }
    if (themeSwitchRafRef.current !== null) {
      window.cancelAnimationFrame(themeSwitchRafRef.current);
      themeSwitchRafRef.current = null;
    }
  }, []);

  const handleToggleTheme = useCallback(() => {
    const root = document.documentElement;
    cancelThemeSwitchRelease();

    root.setAttribute('data-theme-switching', '');
    root.setAttribute('data-theme', theme === 'dark' ? 'light' : 'dark');
    toggleTheme();
    void root.offsetHeight;

    const release = () => {
      cancelThemeSwitchRelease();
      void root.offsetHeight;
      root.removeAttribute('data-theme-switching');
    };

    themeSwitchRafRef.current = window.requestAnimationFrame(() => {
      themeSwitchRafRef.current = window.requestAnimationFrame(release);
    });
    themeSwitchTimerRef.current = window.setTimeout(release, 80);
  }, [theme, toggleTheme, cancelThemeSwitchRelease]);

  useEffect(() => {
    const root = document.documentElement;
    if (root.hasAttribute('data-theme-switching')) {
      void root.offsetHeight;
    }
  }, [theme]);

  useEffect(
    () => () => {
      cancelThemeSwitchRelease();
      document.documentElement.removeAttribute('data-theme-switching');
    },
    [cancelThemeSwitchRelease],
  );

  useDismiss('admin-token', authPopoverOpen, () => setAuthPopoverOpen(false));
  useDismiss('pool-rings', poolPopoverOpen, () => setPoolPopoverOpen(false));
  useDismiss('mobile-menu', mobileMenuOpen, () => {
    setMobileMenuOpen(false);
    setMobileTokenOpen(false);
  });

  const themeLabel = theme === 'dark' ? (zh ? '深色' : 'Dark') : zh ? '浅色' : 'Light';
  const themeSwitchTitle =
    theme === 'dark'
      ? zh
        ? `切换到${t('nav.theme_light')}`
        : `Switch to ${t('nav.theme_light')}`
      : zh
        ? `切换到${t('nav.theme_dark')}`
        : `Switch to ${t('nav.theme_dark')}`;
  const languageSwitchTitle = zh ? 'Switch to English' : '切换到中文';

  // ==========================================================================
  // Mode 1: Public friend-share portal — minimal chrome
  // ==========================================================================
  const observatoryHref = getObservatoryHomePath();
  const winControls = useNativeWindowControls();
  const macTrafficInset =
    winControls.frameless && winControls.platform === 'macos'
      ? winControls.trafficLightInset || 76
      : 0;

  // All hooks MUST run unconditionally before any early returns (`isPublicPortal` / `AdminAccessGateScreen`)
  // to avoid React "Rendered fewer hooks than expected" crashes when auth gate or lock screen activates.
  const [studioPinned, setStudioPinned] = useState<boolean>(() => isStudioPinnedToSidebar());

  useEffect(() => {
    const onPinChanged = () => setStudioPinned(isStudioPinnedToSidebar());
    window.addEventListener(STUDIO_PIN_CHANGED_EVENT, onPinChanged);
    window.addEventListener('storage', onPinChanged);
    return () => {
      window.removeEventListener(STUDIO_PIN_CHANGED_EVENT, onPinChanged);
      window.removeEventListener('storage', onPinChanged);
    };
  }, []);

  const hasRunningMediaSession = useMemo(
    () =>
      sessions.some((s) => {
        if (!s || s.status === 'STOPPED' || s.status === 'LOST' || s.status === 'ERROR') return false;
        const name = (s.name || '').trim().toLowerCase();
        const holder = (s.lease_holder || '').trim().toLowerCase();
        return (
          name.startsWith('app-wangp-') ||
          name.startsWith('app-media-') ||
          holder === 'appstore:wangp' ||
          holder.startsWith('appstore:wangp:') ||
          holder.startsWith('appstore:media') ||
          holder === 'appstore:comfyui' ||
          holder.startsWith('appstore:comfyui:')
        );
      }),
    [sessions],
  );

  // Count real live sessions in Workbench (excluding stopped/lost/error) so the sidebar
  // "实验工作台 N 卡" badge always matches the actual sessions visible inside Workbench,
  // instead of being inflated by disabled accounts' external unadopted browser runtimes.
  const workbenchActiveGpuCount = useMemo(
    () =>
      sessions.filter(
        (s) => s && s.status !== 'STOPPED' && s.status !== 'LOST' && s.status !== 'ERROR',
      ).length,
    [sessions],
  );

  if (route.isPublicPortal) {
    return (
      <div className="min-h-dvh flex flex-col">
        <header
          data-colabhive-drag
          className="ui-chrome ui-chrome-top sticky top-0 z-30 h-14 px-4 sm:px-6 flex items-center justify-between gap-3"
          style={macTrafficInset > 0 ? { paddingLeft: macTrafficInset + 12 } : undefined}
        >
          <div className="flex items-center gap-3 min-w-0">
            <BrandMark />
            <span className="ui-title text-[15px] font-semibold">{t('app.name')}</span>
            {IS_STATIC_DEMO_BUILD && (
              <button
                type="button"
                onClick={() => route.navigate('/')}
                className="ui-btn ui-btn-secondary ui-btn-xs"
              >
                <ArrowLeft className="w-3 h-3" />
                <span>{zh ? '返回产品主页' : 'Product Home'}</span>
              </button>
            )}
            <StatusPill
              tone="emerald"
              icon={<ShieldCheck />}
              className="hidden sm:inline-flex"
            >
              {zh ? '不碰你的云盘 · 安全共享页' : 'No Drive Access · Safe Share Portal'}
            </StatusPill>
          </div>

          <div className="flex items-center gap-1 shrink-0">
            <ActionButton
              variant="ghost"
              icon={<Globe />}
              onClick={toggleLocale}
              title={languageSwitchTitle}
            >
              {zh ? '中文' : 'EN'}
            </ActionButton>
            <IconButton label={themeSwitchTitle} onClick={handleToggleTheme}>
              {theme === 'dark' ? <Moon className="w-4 h-4" /> : <Sun className="w-4 h-4" />}
            </IconButton>
            <WindowsCaptionButtons zh={zh} />
          </div>
        </header>

        <main className="flex-1 w-full max-w-4xl mx-auto px-4 sm:px-6 py-6 sm:py-8">
          {children}
        </main>

        <footer className="w-full max-w-4xl mx-auto px-4 sm:px-6 py-6 flex flex-col sm:flex-row sm:items-center sm:justify-between gap-2 text-[11.5px] text-fg-muted">
          <span className="inline-flex items-center gap-1.5">
            <Lock className="w-3 h-3 shrink-0" />
            {zh
              ? '登录凭证 AES-256-GCM 加密保存 · 运行环境拿不到你的 Google 凭据 · 随时可自助收回'
              : 'AES-256-GCM encrypted sign-in data · Runtimes cannot read your Google credentials · Take it back anytime'}
          </span>
          <a
            href={observatoryHref}
            className="inline-flex items-center gap-1 no-underline text-fg-secondary transition-colors hover:text-fg"
          >
            {zh ? '打开控制台' : 'Open console'}
            <ArrowUpRight className="w-3 h-3" />
          </a>
        </footer>
      </div>
    );
  }

  // ==========================================================================
  // Mode 1b: Admin Access Gate when `health.auth_required` is active
  // ==========================================================================
  const handleLockConsole = () => {
    clearStoredAdminToken();
    setHasAdminToken(false);
    setAdminTokenDraft('');
    setAuthPopoverOpen(false);
    setMobileMenuOpen(false);
    setMobileTokenOpen(false);
    setAuthGateLocked(true);
  };

  if (!offlineSnapshot && health?.auth_required && (!hasAdminToken || authGateLocked)) {
    return (
      <AdminAccessGateScreen
        zh={zh}
        theme={theme}
        health={health}
        languageSwitchTitle={languageSwitchTitle}
        themeSwitchTitle={themeSwitchTitle}
        onToggleLocale={toggleLocale}
        onToggleTheme={handleToggleTheme}
        onUnlocked={(verifiedToken) => {
          setHasAdminToken(true);
          setAdminTokenDraft(verifiedToken);
          setAuthGateLocked(false);
          onRefreshTelemetry();
        }}
      />
    );
  }

  // ==========================================================================
  // Mode 2: Console Workspace — Structured Sidebar + Top Ring Header
  // ==========================================================================
  const isBurning = summary.active_burn_rate_cu_hr > 0;
  const activeLabel = `${summary.active_vms} ${zh ? '运行中' : 'Running'}`;

  // Pooled account ring chips & watchlist alerts cover all enabled accounts
  // (plus any account currently hosting a live GPU) so disabled accounts never
  // clutter the top bar, while enabled accounts with transient errors (e.g. proxy
  // or auth issues) remain visible with their alert ring instead of vanishing.
  const supportedAccounts = filterSupportedPoolAccounts(accounts);
  const poolTotalCount =
    supportedAccounts.length > 0 ? supportedAccounts.length : summary.accounts_total;
  const poolSchedulingCount =
    supportedAccounts.length > 0
      ? supportedAccounts.filter(isAccountEnabledInPool).length
      : Math.min(
          summary.accounts_total,
          Math.max(summary.accounts_healthy, summary.accounts_working),
        );
  const schedulingAccounts = supportedAccounts.filter(
    (acc) => isAccountEnabledInPool(acc) || acc.active_assignments > 0,
  );
  const schedulingAvailableCu =
    supportedAccounts.length > 0
      ? schedulingAccounts.reduce(
          (sum, acc) =>
            sum + (getAccountProvider(acc) === 'colab' ? Math.max(0, acc.paid_cu_balance) : 0),
          0,
        )
      : summary.total_available_cu;
  const poolCuText = `${Math.round(schedulingAvailableCu).toLocaleString('en-US')} CU`;

  const allAccountRingChips: AccountRingChipData[] = schedulingAccounts.map((acc, idx) => {
    const prov = getAccountProvider(acc);
    const pct = computeAccountPct(acc);
    const cap = resolveAccountCycleCap(acc);
    const usable = acc.is_contributor ? acc.schedulable_cu : acc.paid_cu_balance;
    const tone = deriveAccountRingTone(acc, pct);
    const identityLabel =
      prov === 'colab'
        ? acc.alias
          ? `${acc.alias} · ${displayEmail(acc.email)}`
          : displayEmail(acc.email)
        : getAccountPrimaryTitle(acc, displayEmail);
    let quotaText: string;
    let fullLabel: string;
    if (prov === 'ssh') {
      const slots = getSSHSlotCounts(acc);
      const exp = getSSHRentalExpiryStatus(acc.provider_meta?.rental_expires_at, zh);
      quotaText = `${slots.free}/${slots.total} GPU`;
      fullLabel = `${identityLabel} · ${slots.free}/${slots.total} ${zh ? '空闲 GPU' : 'free GPUs'}${exp.hasExpiry ? ` · ${exp.badgeText}` : ''}`;
    } else if (acc.subscription_tier === 'FREE' && acc.paid_cu_balance <= 0) {
      const freeCu = Math.max(0, acc.free_quota?.remaining_free_cu ?? 0);
      quotaText = `${formatCU(freeCu, 0)} CU`;
      fullLabel = `${identityLabel} · ${zh ? '免费额度' : 'Free'} ${formatCU(freeCu)} CU (${pct}%)`;
    } else {
      quotaText = `${formatCU(usable, 0)} CU`;
      fullLabel = `${identityLabel} · ${formatCU(usable)} / ${formatCU(cap, 0)} CU (${pct}%)`;
    }
    return {
      id: acc.id,
      shortLabel: deriveShortAccountLabel(acc, idx, zh, privacyMask, schedulingAccounts),
      identityLabel,
      quotaText,
      fullLabel,
      pct,
      cu: usable,
      tone,
      isContributor: Boolean(acc.is_contributor),
      healthLabel: deriveAccountHealthBadge(acc, zh),
    };
  });

  const MAX_INLINE_POOL_RINGS = 3;
  const accountRingChips = allAccountRingChips.slice(0, MAX_INLINE_POOL_RINGS);
  const hiddenRingChips = allAccountRingChips.slice(MAX_INLINE_POOL_RINGS);
  const hiddenRingCount = hiddenRingChips.length;
  const hiddenRingHasAlert = hiddenRingChips.some((c) => c.tone === 'coral');

  // Live Tasks (`运行中`) & Quota Watchlist (`额度提醒`)
  const liveTaskRows = buildLiveTaskRows(experiments, sessions, accounts, summary, zh, offlineSnapshot);
  const watchlistNotices = buildWatchlistNotices(schedulingAccounts, zh, privacyMask);
  const visibleAlerts = watchlistNotices.filter((n) => !dismissedAlerts.includes(n.id));

  const dismissAllAlerts = () => {
    setDismissedAlerts((prev) => {
      const next = new Set(prev);
      for (const notice of watchlistNotices) {
        next.add(notice.id);
      }
      return Array.from(next);
    });
  };

  const closeMobileMenu = () => {
    setMobileMenuOpen(false);
    setMobileTokenOpen(false);
  };

  const handleOpenGuide = () => {
    closeMobileMenu();
    openQuickStartGuide({ navigate: route.navigate });
  };

  const showStudioInSidebar = hasRunningMediaSession || studioPinned || route.section === 'studio';

  // Calm 4-item primary workspace navigation (Studio dynamically surfaces when active, pinned, or open!)
  const workspaceItems: FlatNavItem[] = [
    {
      key: 'observatory',
      section: 'observatory',
      href: observatoryHref,
      label: t('nav.observatory'),
      icon: Gauge,
      trailing: (
        <AnimatedNumber
          value={schedulingAvailableCu}
          suffix=" CU"
          className="text-[11px] text-fg-muted"
        />
      ),
    },
    {
      key: 'apps',
      section: 'apps',
      activeSections: showStudioInSidebar ? ['apps', 'chat'] : ['apps', 'chat', 'studio'],
      href: '/apps',
      label: t('nav.apps'),
      icon: Rocket,
      trailing: (
        <span
          className="px-1.5 py-0.5 rounded-full text-[10px] font-semibold"
          style={{ backgroundColor: 'var(--emerald-soft)', color: 'var(--emerald-text)' }}
        >
          {t('nav.apps_sub_chat')}
        </span>
      ),
    },
    ...(showStudioInSidebar
      ? [
          {
            key: 'studio',
            section: 'studio' as AppSection,
            href: '/studio/media',
            label: zh ? '原生创作台' : 'Media Studio',
            icon: Sparkles,
            trailing: hasRunningMediaSession ? (
              <span
                className="px-1.5 py-0.5 rounded-full text-[10px] font-semibold"
                style={{ backgroundColor: 'var(--emerald-soft)', color: 'var(--emerald-text)' }}
              >
                {zh ? '运行中' : 'Live'}
              </span>
            ) : studioPinned ? (
              <span className="px-1.5 py-0.5 rounded-full text-[10px] font-medium text-fg-muted bg-surface-2">
                {zh ? '已固定' : 'Pinned'}
              </span>
            ) : undefined,
          },
        ]
      : []),
    {
      key: 'savings',
      section: 'savings',
      href: '/savings',
      label: t('nav.savings'),
      icon: Award,
    },
    {
      key: 'pool',
      section: 'pool',
      href: '/pool',
      label: t('nav.pool'),
      icon: Users,
      trailing: (
        <span className="ch-num text-[11px] text-fg-muted">
          {poolSchedulingCount}/{poolTotalCount}
        </span>
      ),
    },
  ];

  // Collapsible Developer & Advanced Tools group (collapsed by default unless active)
  const devToolItems: FlatNavItem[] = [
    {
      key: 'workbench',
      section: 'workbench',
      href: '/exp',
      label: t('nav.workbench'),
      icon: TerminalSquare,
      liveDot: workbenchActiveGpuCount > 0 ? (isBurning ? 'coral' : 'emerald') : undefined,
      trailing:
        workbenchActiveGpuCount > 0 ? (
          <span className="ch-num text-[11px] font-medium text-fg-secondary">
            {workbenchActiveGpuCount} {zh ? '卡' : 'GPU'}
          </span>
        ) : undefined,
    },
    {
      key: 'router',
      section: 'router',
      href: '/router',
      label: t('nav.router'),
      icon: Route,
      trailing: <span className="ch-num text-[10.5px] text-fg-muted">MCP</span>,
    },
    {
      key: 'settings',
      section: 'settings',
      href: '/cfg',
      label: t('nav.settings'),
      icon: KeyRound,
      trailing: <span className="ch-num text-[10.5px] text-fg-muted">AES</span>,
    },
  ];

  const isNavItemActive = (item: FlatNavItem) =>
    Boolean(
      (item.activeSections && item.activeSections.includes(route.section)) ||
        (item.section && item.section === route.section),
    );

  const isDevToolSectionActive = devToolItems.some(isNavItemActive);
  const allRouteNavItems = [...workspaceItems, ...devToolItems];
  const activeNavItem = allRouteNavItems.find(isNavItemActive);
  const currentGroupLabel = workspaceItems.some(isNavItemActive)
    ? t('nav.group_workspace')
    : t('nav.group_devtools');
  const currentPageLabel =
    route.section === 'chat' ? t('nav.chat') : (activeNavItem?.label ?? t('app.name'));

  // Quick-jump items for Cmd+K modal
  const quickJumpItems: QuickJumpItem[] = [
    ...workspaceItems
      .filter((i) => i.href)
      .map((i) => {
        const Icon = i.icon;
        return {
          id: `nav-${i.key}`,
          group: t('nav.group_workspace'),
          title: i.label,
          subtitle: i.href!,
          icon: <Icon />,
          onSelect: () => route.navigate(i.href!),
        };
      }),
    {
      id: 'nav-apps-llm',
      group: t('nav.apps'),
      title: t('nav.chat'),
      subtitle: '/apps/llm',
      icon: <Zap />,
      onSelect: () => route.navigate('/apps/llm'),
    },
    ...devToolItems.map((i) => {
      const Icon = i.icon;
      return {
        id: `dev-${i.key}`,
        group: t('nav.group_devtools'),
        title: i.label,
        subtitle: i.href ?? '',
        icon: <Icon />,
        onSelect: () => {
          if (i.href) route.navigate(i.href);
        },
      };
    }),
    {
      id: 'sys-quick-guide',
      group: t('nav.group_system'),
      title: t('nav.quick_guide'),
      subtitle: t('nav.quick_guide_hint'),
      icon: <Sparkles />,
      onSelect: handleOpenGuide,
    },
    ...supportedAccounts.map((acc) => {
      const prov = getAccountProvider(acc);
      const pct = computeAccountPct(acc);
      const tone = deriveAccountRingTone(acc, pct);
      const subtitle =
        prov === 'ssh'
          ? `SSH · ${formatSSHGpuSummaryPill(acc, zh)}`
          : `${acc.subscription_tier} · ${formatCU(acc.schedulable_cu)} CU ${zh ? '可用' : 'usable'}`;
      return {
        id: `acc-${acc.id}`,
        group: zh ? '账号池' : 'Account',
        title: getAccountPrimaryTitle(acc, displayEmail),
        subtitle,
        badge: <CircularQuotaRing value={pct} size={28} strokeWidth={2.8} tone={tone} />,
        icon: <Users />,
        onSelect: () => route.navigate('/pool'),
      };
    }),
    ...liveTaskRows.map((task) => ({
      id: `task-${task.id}`,
      group: t('nav.live_tasks'),
      title: task.title,
      subtitle: task.subtitle,
      badge: (
        <span className="ch-tier-tag text-[10.5px] font-semibold text-fg">{task.gpuTag}</span>
      ),
      icon: <TerminalSquare />,
      onSelect: () => route.navigate(task.href),
    })),
    {
      id: 'tool-connect-ai',
      group: 'AI MCP',
      title: zh ? '一键接入 Antigravity / Claude Code / Codex / Cursor' : '1-Click Connect AI Coding Assistants',
      subtitle: zh ? '打开右侧 MCP 自动写入抽屉' : 'Open 1-Click MCP config sync drawer',
      icon: <Zap />,
      onSelect: () => onOpenConnectDrawer(),
    },
  ];

  // --- Local daemon health status --------------------------------------------
  const healthState: 'ready' | 'preview' | 'degraded' = offlineSnapshot
    ? 'preview'
    : health.healthy
      ? 'ready'
      : 'degraded';
  const healthColor =
    healthState === 'ready'
      ? 'var(--emerald)'
      : healthState === 'preview'
        ? 'var(--amber)'
        : 'var(--coral)';
  const healthLabel =
    healthState === 'ready'
      ? t('nav.status_connected')
      : healthState === 'preview'
        ? t('nav.status_demo')
        : t('nav.status_degraded');
  const latencyLabel = wsState.latencyMs ? `· ${wsState.latencyMs}ms` : '';
  const wsLabel = wsState.connected
    ? `${zh ? '已连接' : 'Connected'}${wsState.latencyMs ? ` · ${wsState.latencyMs}ms` : ''}`
    : wsState.reconnecting
      ? zh
        ? '重连中…'
        : 'Reconnecting…'
      : zh
        ? '待命'
        : 'Standby';

  const healthRows: { label: string; value: string }[] = [
    { label: zh ? '版本' : 'Version', value: `v${health.version || '1.0'}` },
    { label: zh ? '防掉线保活' : 'Keep-alive', value: `${health.keepalive_loop_sec || 8}s` },
    {
      label: zh ? '卡死任务清理' : 'Stuck-job cleanup',
      value: health.anti_zombie_armed ? (zh ? '已开启' : 'On') : zh ? '待命' : 'Standby',
    },
    { label: zh ? '登录凭证加密' : 'Sign-in encryption', value: 'AES-256-GCM' },
    { label: zh ? '实时连接' : 'Live link', value: wsLabel },
  ];

  const handleRetrySync = () => {
    setRetrying(true);
    onRefreshTelemetry();
  };

  const handleSaveAdminToken = (e: React.FormEvent) => {
    e.preventDefault();
    const token = adminTokenDraft.trim();
    setStoredAdminToken(token || null);
    setHasAdminToken(Boolean(token));
    setAuthPopoverOpen(false);
    setMobileTokenOpen(false);
    onRefreshTelemetry();
  };

  const healthDetails = (
    <div
      role="tooltip"
      className={cn(
        'ui-float ui-float-pop pointer-events-none absolute z-50 w-64 rounded-xl p-3',
        'invisible opacity-0 transition-opacity duration-150',
        'group-hover/health:visible group-hover/health:opacity-100',
        'group-focus-within/health:visible group-focus-within/health:opacity-100',
        collapsed ? 'left-full bottom-0 ml-3' : 'left-0 bottom-full mb-2',
      )}
    >
      <div className="flex items-center gap-2 text-[12.5px] font-semibold text-fg">
        <span className="w-1.5 h-1.5 rounded-full" style={{ backgroundColor: healthColor }} />
        {healthLabel}
      </div>
      {healthState === 'preview' && (
        <p className="mt-1.5 text-[11.5px] leading-relaxed text-fg-secondary">
          {zh
            ? '还没连上本地 ColabHive 服务（默认端口 7860），现在看到的是演示数据。点击可重试连接。'
            : 'The local ColabHive service (default port 7860) is not reachable, so demo data is shown. Click to retry.'}
        </p>
      )}
      <dl className="mt-2.5 space-y-1.5">
        {healthRows.map((row) => (
          <div key={row.label} className="flex items-center justify-between gap-3 text-[11.5px]">
            <dt className="text-fg-muted">{row.label}</dt>
            <dd className="ch-num text-fg-secondary">{row.value}</dd>
          </div>
        ))}
      </dl>
    </div>
  );

  const privacyTitle = zh
    ? '一键遮住所有邮箱、代理 IP 和密钥，截图分享更安心'
    : 'Hide every email, proxy IP and secret so screenshots are safe to share';

  const renderFlatNavRow = (item: FlatNavItem) => {
    const Icon = item.icon;
    const active = isNavItemActive(item);
    const rowClass = cn(
      'ui-nav-zone w-full text-left',
      collapsed ? 'justify-center h-9' : 'gap-2.5 h-9 px-2.5',
    );

    const inner = (
      <>
        <span className="ui-nav-zone-icon relative">
          {active && !collapsed ? (
            <span
              className="w-2 h-2 rounded-full"
              style={{
                backgroundColor:
                  item.liveDot === 'coral' ? 'var(--coral)' : 'var(--emerald)',
              }}
            />
          ) : (
            <Icon className="w-[15px] h-[15px]" />
          )}
          {collapsed && item.liveDot && (
            <span
              className="absolute -top-0.5 -right-0.5 w-1.5 h-1.5 rounded-full"
              style={{
                backgroundColor:
                  item.liveDot === 'coral' ? 'var(--coral)' : 'var(--emerald)',
              }}
            />
          )}
        </span>
        {!collapsed && (
          <>
            <span className="flex-1 min-w-0 truncate text-[14px] leading-5">{item.label}</span>
            {item.liveDot && !active && (
              <span
                className={item.liveDot === 'coral' ? 'ch-burn-dot' : 'ch-live-dot'}
                aria-hidden="true"
              />
            )}
            {item.trailing != null && <span className="shrink-0">{item.trailing}</span>}
            {item.externalHint && (
              <ArrowUpRight className="w-3.5 h-3.5 shrink-0 text-fg-muted" />
            )}
          </>
        )}
      </>
    );

    if (item.href) {
      return (
        <a
          key={item.key}
          href={item.href}
          data-active={active}
          aria-current={active ? 'page' : undefined}
          title={collapsed ? item.label : undefined}
          onMouseEnter={() => preloadRouteSection(item.section)}
          onFocus={() => preloadRouteSection(item.section)}
          className={rowClass}
        >
          {inner}
        </a>
      );
    }

    return (
      <button
        key={item.key}
        type="button"
        onClick={item.onClick}
        title={collapsed ? item.label : undefined}
        className={rowClass}
      >
        {inner}
      </button>
    );
  };

  const mobileTabs: {
    key: string;
    section: AppSection;
    activeSections?: AppSection[];
    href: string;
    label: string;
    icon: FlatNavItem['icon'];
    live?: boolean;
  }[] = [
    { key: 'observatory', section: 'observatory', href: observatoryHref, label: zh ? '总览' : 'Overview', icon: Gauge },
    { key: 'apps', section: 'apps', activeSections: ['apps', 'chat', 'studio'], href: '/apps', label: zh ? '应用店' : 'Apps', icon: Rocket },
    { key: 'savings', section: 'savings', href: '/savings', label: zh ? '省钱账单' : 'Savings', icon: Award },
    { key: 'pool', section: 'pool', href: '/pool', label: zh ? '算力池' : 'Pool', icon: Users },
  ];

  return (
    <div className="min-h-dvh flex">
      {/* ================================================================== */}
      {/* Left Sidebar (`268px` Stardust Warm Stone Rail — Zero Dead Space!)  */}
      {/* ================================================================== */}
      <aside
        className={cn(
          'ui-chrome-sidebar hidden md:flex flex-col shrink-0 sticky top-0 h-dvh z-40',
          'transition-[width] duration-300 ease-[cubic-bezier(0.22,1,0.36,1)]',
          collapsed ? 'w-[64px]' : 'w-[268px]',
        )}
      >
        {/* 1. Brand + Collapse + Quick Search Input (`⌘K`) */}
        <div
          data-colabhive-drag
          className={cn(
            'h-13 shrink-0 flex items-center',
            collapsed ? 'justify-center pt-2' : 'justify-between pl-3.5 pr-2.5 pt-1.5',
          )}
          style={
            !collapsed && macTrafficInset > 0
              ? { paddingLeft: macTrafficInset + 8 }
              : collapsed && macTrafficInset > 0
                ? { marginTop: 26 }
                : undefined
          }
        >
          <a
            href={observatoryHref}
            className="flex items-center gap-2 min-w-0 no-underline"
            title={t('app.name')}
          >
            <BrandMark />
            {!collapsed && (
              <span className="ui-title text-[14.5px] font-semibold truncate">
                {t('app.name')}
              </span>
            )}
          </a>
          {!collapsed && (
            <IconButton
              label={zh ? '收起侧栏' : 'Collapse sidebar'}
              size="sm"
              onClick={() => setCollapsed(true)}
            >
              <PanelLeftClose className="w-4 h-4" />
            </IconButton>
          )}
        </div>

        {collapsed ? (
          <div className="flex flex-col items-center gap-1.5 py-2">
            <IconButton
              label={zh ? '展开侧栏' : 'Expand sidebar'}
              onClick={() => setCollapsed(false)}
            >
              <PanelLeftOpen className="w-4 h-4" />
            </IconButton>
            <IconButton
              label={`${t('nav.search_placeholder')} (⌘K)`}
              onClick={() => setSearchOpen(true)}
            >
              <Search className="w-4 h-4" />
            </IconButton>
          </div>
        ) : (
          <div className="shrink-0 px-3 pt-1 pb-2.5">
            <button
              type="button"
              onClick={() => setSearchOpen(true)}
              className="flex items-center gap-2 w-full h-8.5 px-2.5 rounded-[10px] border text-left cursor-pointer transition-[background-color,border-color,box-shadow] duration-150 hover:border-line-strong"
              style={{
                backgroundColor: 'var(--surface-2)',
                borderColor: 'var(--border-subtle)',
                boxShadow: 'var(--shadow-control)',
              }}
            >
              <Search className="w-3.5 h-3.5 shrink-0 text-fg-muted" />
              <span className="flex-1 min-w-0 truncate text-[12.5px] text-fg-muted">
                {t('nav.search_placeholder')}
              </span>
              <kbd className="ch-num shrink-0 px-1.5 py-0.5 rounded text-[10.5px] text-fg-muted bg-[var(--neutral-soft)]">
                ⌘K
              </kbd>
            </button>
          </div>
        )}

        {/* Scrollable Structured Middle Body */}
        <div className="flex-1 min-h-0 overflow-y-auto px-3 pb-2 space-y-4">
          {/* 1. Primary 4-Item Workspace Navigation */}
          <nav aria-label={t('nav.group_workspace')} className="space-y-0.5">
            {!collapsed && (
              <div className="px-1 pb-1 text-[11px] font-semibold tracking-wide text-fg-muted">
                {t('nav.group_workspace')}
              </div>
            )}
            {workspaceItems.map(renderFlatNavRow)}
          </nav>

          {/* 2. Collapsible Developer & Advanced Tools Accordion */}
          <nav aria-label={t('nav.group_devtools')} className="space-y-0.5">
            {collapsed ? (
              <>
                <div
                  className="mx-2 my-1.5 border-t"
                  style={{ borderColor: 'var(--border-faint)' }}
                  aria-hidden="true"
                />
                {devToolItems.map(renderFlatNavRow)}
              </>
            ) : (
              <>
                <button
                  type="button"
                  aria-expanded={devToolsOpen}
                  onMouseEnter={() => preloadDevToolsGroup(true)}
                  onFocus={() => preloadDevToolsGroup(false)}
                  onClick={() => {
                    if (!devToolsOpen) {
                      preloadDevToolsGroup(true);
                    }
                    setDevToolsOpen((v) => !v);
                  }}
                  className="flex items-center justify-between gap-2 w-full px-1.5 py-1.5 rounded-lg text-left text-[11px] font-semibold tracking-wide text-fg-muted hover:text-fg hover:bg-[var(--hover-fill)] transition-colors cursor-pointer bg-transparent border-0"
                >
                  <span className="flex items-center gap-1.5 min-w-0">
                    <span className="truncate">{t('nav.group_devtools')}</span>
                    {!devToolsOpen && isDevToolSectionActive && (
                      <span
                        className="w-1.5 h-1.5 rounded-full shrink-0"
                        style={{ backgroundColor: 'var(--emerald)' }}
                      />
                    )}
                    {!devToolsOpen && workbenchActiveGpuCount > 0 && (
                      <span className="ch-num px-1.5 py-0.2 rounded-full text-[10px] font-semibold bg-[var(--neutral-soft)] text-fg-secondary">
                        {workbenchActiveGpuCount} {zh ? '卡' : 'GPU'}
                      </span>
                    )}
                  </span>
                  {devToolsOpen ? (
                    <ChevronDown className="w-3.5 h-3.5 shrink-0" />
                  ) : (
                    <ChevronRight className="w-3.5 h-3.5 shrink-0" />
                  )}
                </button>
                {devToolsOpen && (
                  <div className="space-y-0.5 pt-0.5">{devToolItems.map(renderFlatNavRow)}</div>
                )}
              </>
            )}
          </nav>

          {/* 3. Live Tasks (`运行中`, shown ONLY when active tasks exist for calm zero-clutter rail) */}
          {!collapsed && liveTaskRows.length > 0 && (
            <section aria-label={t('nav.live_tasks')} className="space-y-1.5 pt-1 border-t border-line-faint">
              <div className="flex items-center justify-between px-1 pt-1">
                <span className="text-[11px] font-semibold tracking-wide text-fg-muted">
                  {t('nav.live_tasks')}
                </span>
                <span className="ch-num text-[11px] font-medium text-fg-muted">
                  {liveTaskRows.length}
                </span>
              </div>

              <div className="space-y-1">
                {liveTaskRows.slice(0, 3).map((task, idx) => (
                  <button
                    key={task.id}
                    type="button"
                    onClick={() => route.navigate(task.href)}
                    className={cn(
                      'flex flex-col gap-0.5 w-full px-2.5 py-2 rounded-[11px] text-left cursor-pointer transition-colors',
                      idx === 0
                        ? 'bg-surface-2 border border-line shadow-[var(--shadow-control)] hover:border-line-strong'
                        : 'hover:bg-[var(--hover-fill)]',
                    )}
                  >
                    <span className="flex items-center justify-between gap-2 min-w-0">
                      <span className="flex items-center gap-1.5 min-w-0">
                        <span
                          className="w-1.5 h-1.5 rounded-full shrink-0"
                          style={{
                            backgroundColor:
                              task.tone === 'coral' ? 'var(--coral)' : 'var(--emerald)',
                          }}
                        />
                        <span className="truncate text-[12.5px] font-semibold text-fg">
                          {task.title}
                        </span>
                      </span>
                      <span className="ch-num shrink-0 text-[10.5px] font-medium px-1.5 py-0.5 rounded-md bg-[var(--neutral-soft)] text-fg-secondary">
                        {task.gpuTag}
                      </span>
                    </span>
                    <span className="pl-3 truncate text-[11px] text-fg-muted">
                      {task.subtitle}
                    </span>
                  </button>
                ))}
                {liveTaskRows.length > 3 && (
                  <button
                    type="button"
                    onClick={() => route.navigate('/exp')}
                    className="w-full flex items-center justify-between px-2.5 py-1.5 rounded-[10px] text-[11px] text-fg-muted hover:text-fg hover:bg-[var(--hover-fill)] cursor-pointer transition-colors"
                  >
                    <span>
                      {zh
                        ? `还有 +${liveTaskRows.length - 3} 台运行中`
                        : `+${liveTaskRows.length - 3} more running`}
                    </span>
                    <span className="font-medium text-fg-secondary">
                      {zh ? '查看全部 →' : 'View all →'}
                    </span>
                  </button>
                )}
              </div>
            </section>
          )}

          {/* 4. `额度提醒` Watchlist Block (hidden completely when visibleAlerts.length === 0) */}
          {!collapsed && visibleAlerts.length > 0 && (
            <section aria-label={t('nav.watchlist')} className="space-y-1 pt-1 border-t border-line-faint">
              <div className="flex items-center justify-between px-1 pt-1">
                <div className="flex items-center gap-1.5 min-w-0">
                  <span className="text-[11px] font-semibold tracking-wide text-fg-muted">
                    {t('nav.watchlist')}
                  </span>
                  <span
                    className="ch-num inline-flex items-center justify-center min-w-[18px] h-[18px] px-1.5 rounded-full text-[10.5px] font-bold text-white"
                    style={{ backgroundColor: 'var(--coral)' }}
                  >
                    {visibleAlerts.length}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={dismissAllAlerts}
                  title={zh ? '忽略全部当前提醒' : 'Dismiss all current alerts'}
                  className="text-[11px] font-medium text-fg-muted hover:text-fg px-1.5 py-0.5 rounded-md transition-colors hover:bg-[var(--hover-fill)] cursor-pointer bg-transparent border-0"
                >
                  {zh ? '忽略全部' : 'Clear'}
                </button>
              </div>

              <div className="space-y-0.5">
                {visibleAlerts.map((alert) => {
                  const dotColor =
                    alert.tone === 'coral'
                      ? 'var(--coral)'
                      : alert.tone === 'amber'
                        ? 'var(--amber)'
                        : 'var(--emerald)';
                  const subColor =
                    alert.tone === 'coral'
                      ? 'var(--coral-text)'
                      : alert.tone === 'amber'
                        ? 'var(--amber-text)'
                        : 'var(--emerald-text)';
                  return (
                    <div
                      key={alert.id}
                      role="button"
                      tabIndex={0}
                      onClick={() => route.navigate(alert.href)}
                      onKeyDown={(e) => {
                        if (e.target !== e.currentTarget) return;
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault();
                          route.navigate(alert.href);
                        }
                      }}
                      className="group/alert flex items-start justify-between gap-1.5 w-full pl-2.5 pr-1.5 py-1.5 rounded-[10px] text-left cursor-pointer transition-colors hover:bg-[var(--hover-fill)]"
                    >
                      <span className="flex flex-col gap-0.5 min-w-0 flex-1">
                        <span className="flex items-center gap-1.5 min-w-0">
                          <span
                            className="w-1.5 h-1.5 rounded-full shrink-0"
                            style={{ backgroundColor: dotColor }}
                          />
                          <span className="truncate text-[12.5px] font-medium text-fg">
                            {alert.title}
                          </span>
                        </span>
                        <span
                          className="pl-3 truncate text-[11px] font-medium"
                          style={{ color: subColor }}
                        >
                          {alert.subtitle}
                        </span>
                      </span>
                      <button
                        type="button"
                        aria-label={zh ? '忽略此提醒' : 'Dismiss alert'}
                        title={zh ? '忽略此提醒' : 'Dismiss'}
                        onClick={(e) => {
                          e.stopPropagation();
                          dismissAlert(alert.id);
                        }}
                        className="shrink-0 inline-flex items-center justify-center w-5 h-5 mt-0.5 rounded-md text-fg-muted hover:text-fg hover:bg-surface-2 transition-colors cursor-pointer bg-transparent border-0"
                      >
                        <X className="w-3.5 h-3.5" />
                      </button>
                    </div>
                  );
                })}
              </div>
            </section>
          )}
        </div>

        {/* 5. Bottom Cluster: `卡池实时余量` Mini Account Rings + Utility Bar */}
        <div
          className="shrink-0 px-3 pt-2.5 pb-2.5 border-t space-y-2"
          style={{ borderColor: 'var(--border-faint)' }}
        >
          {!collapsed && accountRingChips.length > 0 && (
            <button
              type="button"
              onClick={() => route.navigate('/pool')}
              className="w-full rounded-xl border p-2 text-left cursor-pointer transition-colors hover:border-line-strong"
              style={{
                backgroundColor: 'var(--surface-2)',
                borderColor: 'var(--border-subtle)',
                boxShadow: 'var(--shadow-control)',
              }}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="inline-flex items-center gap-1 text-[11px] font-semibold text-fg-muted">
                  <span>{t('nav.pool_rings')}</span>
                  {allAccountRingChips.length > 1 && (
                    <span className="ch-num text-[10px] font-medium opacity-75">
                      ({allAccountRingChips.length})
                    </span>
                  )}
                </span>
                <span className="ch-num text-[11px] font-semibold text-fg">{poolCuText}</span>
              </div>
              <div className="mt-1.5 space-y-1">
                {accountRingChips.map((chip) => (
                  <div
                    key={chip.id}
                    title={chip.fullLabel}
                    className="flex items-center gap-1.5 min-w-0 px-1.5 py-0.5 rounded-md bg-[var(--neutral-soft)]"
                  >
                    <CircularQuotaRing
                      value={chip.pct}
                      size={14}
                      strokeWidth={2.3}
                      tone={chip.tone}
                      showValue={false}
                    />
                    <span className="truncate text-[11px] font-medium text-fg-secondary">
                      {chip.shortLabel}
                    </span>
                    <span className="ch-num ml-auto shrink-0 text-[10px] text-fg-muted">
                      {chip.quotaText}
                    </span>
                    <span
                      className="ch-num shrink-0 w-[30px] text-right text-[10.5px] font-semibold"
                      style={{ color: ringToneTextColor(chip.tone) }}
                    >
                      {chip.pct}%
                    </span>
                  </div>
                ))}
              </div>
              {hiddenRingCount > 0 && (
                <div
                  className="mt-1.5 pt-1 border-t flex items-center justify-between gap-1 text-[10.5px] font-medium text-fg-muted"
                  style={{ borderColor: 'var(--border-faint)' }}
                >
                  <span className="inline-flex items-center gap-1.5">
                    {hiddenRingHasAlert && (
                      <span
                        className="w-1.5 h-1.5 rounded-full shrink-0"
                        style={{ backgroundColor: 'var(--coral)' }}
                      />
                    )}
                    <span>
                      {zh
                        ? `还有 +${hiddenRingCount} 个账号`
                        : `+${hiddenRingCount} more account${hiddenRingCount > 1 ? 's' : ''}`}
                    </span>
                  </span>
                  <span className="text-fg-secondary">{zh ? '查看全部 →' : 'View all →'}</span>
                </div>
              )}
            </button>
          )}

          {/* Compact Bottom Utility Strip: Health Dot + 中文/EN + 浅色/深色 + 隐藏隐私 + 晒图卡 + 锁 */}
          <div
            className={cn(
              'relative flex',
              collapsed ? 'flex-col items-center gap-1' : 'items-center justify-between gap-1',
            )}
          >
            <div className="group/health min-w-0">
              <button
                type="button"
                onClick={healthState === 'preview' ? handleRetrySync : undefined}
                aria-label={`${healthLabel} ${latencyLabel}`.trim()}
                className={cn(
                  'inline-flex items-center gap-1.5 h-7 rounded-lg text-[11.5px] text-fg-secondary transition-colors hover:bg-[var(--hover-fill)]',
                  collapsed ? 'w-7 justify-center' : 'px-1.5 max-w-[106px]',
                  healthState === 'preview' ? 'cursor-pointer hover:text-fg' : 'cursor-default',
                )}
              >
                {retrying ? (
                  <RefreshCw className="w-3 h-3 shrink-0 animate-spin" />
                ) : (
                  <span
                    className="w-1.5 h-1.5 rounded-full shrink-0"
                    style={{ backgroundColor: healthColor }}
                  />
                )}
                {!collapsed && (
                  <span className="truncate">
                    {healthState === 'ready'
                      ? zh
                        ? '已连接'
                        : 'Live'
                      : healthState === 'preview'
                        ? zh
                          ? '演示'
                          : 'Demo'
                        : zh
                          ? '异常'
                          : 'Issue'}
                  </span>
                )}
              </button>
              {healthDetails}
            </div>

            <div
              className={cn(
                'flex shrink-0',
                collapsed ? 'flex-col items-center gap-1' : 'items-center gap-0.5',
              )}
            >
              <button
                type="button"
                onClick={toggleLocale}
                title={languageSwitchTitle}
                aria-label={languageSwitchTitle}
                className="ui-icon-btn w-7 h-7 text-[11px] font-semibold"
              >
                {zh ? '中' : 'EN'}
              </button>

              <IconButton
                size="sm"
                className="w-7 h-7"
                label={themeSwitchTitle}
                onClick={handleToggleTheme}
              >
                {theme === 'dark' ? (
                  <Moon className="w-[14px] h-[14px]" />
                ) : (
                  <Sun className="w-[14px] h-[14px]" />
                )}
              </IconButton>

              <IconButton
                size="sm"
                className="w-7 h-7"
                label={privacyMask ? t('nav.privacy_mask_on') : t('nav.privacy_mask')}
                title={privacyTitle}
                onClick={togglePrivacyMask}
                style={
                  privacyMask
                    ? { color: 'var(--emerald-text)', backgroundColor: 'var(--emerald-soft)' }
                    : undefined
                }
              >
                {privacyMask ? (
                  <EyeOff className="w-[14px] h-[14px]" />
                ) : (
                  <Eye className="w-[14px] h-[14px]" />
                )}
              </IconButton>

              <IconButton
                size="sm"
                className="w-7 h-7"
                label={t('nav.share_card')}
                onClick={() => setShareModalOpen(true)}
              >
                <Camera className="w-[14px] h-[14px]" />
              </IconButton>

              <div data-dismiss-scope="admin-token" className="inline-flex items-center gap-0.5">
                {health.auth_required && hasAdminToken && !collapsed && (
                  <button
                    type="button"
                    onClick={handleLockConsole}
                    title={zh ? '退出登录并锁定管理控制台' : 'Sign out and lock console'}
                    className="inline-flex items-center gap-1 h-7 px-2 rounded-lg text-[11px] font-medium transition-colors hover:bg-[var(--hover-fill)] cursor-pointer bg-transparent border-0"
                    style={{ color: 'var(--text-secondary)' }}
                  >
                    <LogOut className="w-3.5 h-3.5" />
                    <span>{zh ? '锁定' : 'Lock'}</span>
                  </button>
                )}

                <IconButton
                  size="sm"
                  className="w-7 h-7"
                  label={
                    health.auth_required
                      ? zh
                        ? '管理员访问口令与锁定'
                        : 'Admin token & lock'
                      : zh
                        ? '管理员访问口令（可选）'
                        : 'Admin access token (optional)'
                  }
                  aria-expanded={authPopoverOpen}
                  onClick={() => setAuthPopoverOpen((v) => !v)}
                >
                  <Lock
                    className="w-[14px] h-[14px]"
                    style={hasAdminToken ? { color: 'var(--emerald-text)' } : undefined}
                  />
                </IconButton>

                {authPopoverOpen && (
                  <div
                    className={cn(
                      'ui-float ui-float-pop ui-anim-pop absolute z-50 w-72 rounded-xl p-3.5',
                      collapsed ? 'left-full bottom-0 ml-3' : 'left-0 bottom-full mb-2',
                    )}
                  >
                    <AdminTokenForm
                      zh={zh}
                      draft={adminTokenDraft}
                      authRequired={health.auth_required}
                      hasToken={hasAdminToken}
                      onDraftChange={setAdminTokenDraft}
                      onSubmit={handleSaveAdminToken}
                      onLock={handleLockConsole}
                      onCancel={() => setAuthPopoverOpen(false)}
                      saveLabel={t('common.save')}
                      cancelLabel={t('common.cancel')}
                    />
                  </div>
                )}
              </div>
            </div>
          </div>
        </div>
      </aside>

      {/* ================================================================== */}
      {/* Main Column: Top Ring Header + L0 Warm Stone Canvas                 */}
      {/* ================================================================== */}
      <div className="flex-1 min-w-0 flex flex-col">
        <header
          data-colabhive-drag
          className="ui-chrome ui-chrome-top sticky top-0 z-30 h-14 shrink-0 px-4 sm:px-6 flex items-center justify-between gap-3"
        >
          {/* Left: Stardust Breadcrumb + Demo Status Pill */}
          <div className="flex items-center gap-2.5 min-w-0">
            <a href={observatoryHref} className="md:hidden shrink-0" aria-label={t('app.name')}>
              <BrandMark />
            </a>

            {IS_STATIC_DEMO_BUILD && (
              <button
                type="button"
                onClick={() => route.navigate('/')}
                className="ui-btn ui-btn-secondary ui-btn-xs shrink-0"
                title={zh ? '返回 ColabHive 产品主页' : 'Back to ColabHive Product Home'}
              >
                <ArrowLeft className="w-3 h-3" />
                <span>{zh ? '返回产品主页' : 'Product Home'}</span>
              </button>
            )}

            <nav
              aria-label={zh ? '当前位置' : 'Breadcrumb'}
              className="flex items-center gap-2 min-w-0 whitespace-nowrap text-[13px]"
            >
              <Sparkles
                className="hidden sm:block w-3.5 h-3.5 shrink-0"
                style={{ color: 'var(--coral)' }}
                aria-hidden="true"
              />
              <span
                className={cn(
                  'shrink-0 whitespace-nowrap text-fg-muted',
                  route.experimentId ? 'hidden xl:inline' : 'hidden sm:inline',
                )}
              >
                {currentGroupLabel}
              </span>
              <span
                className={cn(
                  'shrink-0 text-fg-muted opacity-45',
                  route.experimentId ? 'hidden xl:inline' : 'hidden sm:inline',
                )}
              >
                /
              </span>
              {route.section === 'chat' ? (
                <>
                  <a
                    href="/apps"
                    className="shrink-0 whitespace-nowrap no-underline text-fg-secondary transition-colors hover:text-fg"
                  >
                    {t('nav.apps')}
                  </a>
                  <span className="shrink-0 text-fg-muted opacity-45">/</span>
                  <span className="min-w-0 truncate font-semibold text-fg">{t('nav.chat')}</span>
                </>
              ) : route.experimentId ? (
                <>
                  <a
                    href="/exp"
                    className="shrink-0 whitespace-nowrap no-underline text-fg-secondary transition-colors hover:text-fg"
                  >
                    {currentPageLabel}
                  </a>
                  <span className="shrink-0 text-fg-muted opacity-45">/</span>
                  <span className="ch-num min-w-0 truncate text-[13px] font-semibold text-fg">
                    {route.experimentId}
                  </span>
                </>
              ) : (
                <span className="min-w-0 truncate font-semibold text-fg">{currentPageLabel}</span>
              )}
            </nav>

            {!offlineSnapshot && health.deployment_mode === 'cloud' && (
              <StatusPill tone="sky" icon={<Cloud />} className="hidden lg:inline-flex shrink-0">
                {zh ? '云端模式 · Cloud' : 'Cloud Server'}
              </StatusPill>
            )}

            {offlineSnapshot && (
              <StatusPill tone="amber" dot className="hidden lg:inline-flex shrink-0 pr-1">
                <span>{t('nav.status_demo')}</span>
                <button
                  type="button"
                  onClick={handleRetrySync}
                  title={t('nav.retry_connect')}
                  aria-label={t('nav.retry_connect')}
                  className="inline-flex items-center justify-center w-4 h-4 rounded-full cursor-pointer transition-colors hover:bg-[var(--amber-soft)]"
                >
                  <RefreshCw className={cn('w-2.5 h-2.5', retrying && 'animate-spin')} />
                </button>
              </StatusPill>
            )}
          </div>

          {/* Right: Inline Top-3 Account SVG Progress Rings Capsule + Ink CTA Pill */}
          <div className="flex items-center gap-2 shrink-0">
            <IconButton
              label={`${t('nav.search_placeholder')} (⌘K)`}
              onClick={() => setSearchOpen(true)}
              className="md:hidden"
            >
              <Search className="w-4 h-4" />
            </IconButton>

            {accountRingChips.length > 0 && (
              <div className="relative hidden sm:block" data-dismiss-scope="pool-rings">
                <button
                  type="button"
                  aria-expanded={poolPopoverOpen}
                  onClick={() => setPoolPopoverOpen((v) => !v)}
                  title={
                    zh
                      ? `${t('nav.top_pool_label')}：共 ${allAccountRingChips.length} 个账号 · ${poolCuText} · ${activeLabel}（点击展开全部账号余量）`
                      : `${t('nav.top_pool_label')}: ${allAccountRingChips.length} accounts · ${poolCuText} · ${activeLabel} (click to view all)`
                  }
                  className={cn(
                    'inline-flex items-center gap-2.5 h-8.5 pl-3 pr-2.5 rounded-full border cursor-pointer transition-[border-color,background-color,box-shadow,transform] duration-200 hover:border-line-strong active:scale-[0.98]',
                    poolPopoverOpen && 'border-line-strong',
                  )}
                  style={{
                    backgroundColor: 'var(--surface-2)',
                    borderColor: poolPopoverOpen ? 'var(--border-strong)' : 'var(--border-subtle)',
                    boxShadow: 'var(--shadow-control)',
                  }}
                >
                  <span className="hidden xl:inline text-[11.5px] font-medium text-fg-muted whitespace-nowrap">
                    {t('nav.top_pool_label')}
                  </span>
                  {accountRingChips.map((chip, idx) => (
                    <React.Fragment key={chip.id}>
                      {idx > 0 && (
                        <span
                          className={cn(
                            'hidden md:inline-block w-px h-3 shrink-0',
                            idx >= 2 && 'md:hidden lg:inline-block',
                          )}
                          style={{ backgroundColor: 'var(--border-subtle)' }}
                          aria-hidden="true"
                        />
                      )}
                      <span
                        className={cn(
                          'inline-flex items-center gap-1.5 text-[12px] min-w-0',
                          idx >= 2 && 'hidden lg:inline-flex',
                        )}
                      >
                        <CircularQuotaRing
                          value={chip.pct}
                          size={16}
                          strokeWidth={2.5}
                          tone={chip.tone}
                          showValue={false}
                        />
                        <span className="font-semibold text-fg max-w-[84px] truncate whitespace-nowrap">
                          {chip.shortLabel}
                        </span>
                        <span
                          className="ch-num font-semibold shrink-0"
                          style={{ color: ringToneTextColor(chip.tone) }}
                        >
                          {chip.pct}%
                        </span>
                      </span>
                    </React.Fragment>
                  ))}

                  {allAccountRingChips.length > 2 && (
                    <>
                      <span
                        className={cn(
                          'w-px h-3 shrink-0',
                          hiddenRingCount > 0 ? 'inline-block' : 'inline-block lg:hidden',
                        )}
                        style={{ backgroundColor: 'var(--border-subtle)' }}
                        aria-hidden="true"
                      />
                      {hiddenRingCount > 0 && (
                        <span
                          className="hidden lg:inline-flex items-center gap-1 px-1.5 py-0.5 rounded-full text-[11px] font-semibold ch-num shrink-0"
                          style={{
                            backgroundColor: hiddenRingHasAlert
                              ? 'var(--coral-soft)'
                              : 'var(--neutral-soft)',
                            color: hiddenRingHasAlert
                              ? 'var(--coral-text)'
                              : 'var(--text-secondary)',
                          }}
                        >
                          {hiddenRingHasAlert && (
                            <span
                              className="w-1.5 h-1.5 rounded-full"
                              style={{ backgroundColor: 'var(--coral)' }}
                            />
                          )}
                          +{hiddenRingCount}
                        </span>
                      )}
                      <span
                        className="inline-flex lg:hidden items-center gap-1 px-1.5 py-0.5 rounded-full text-[11px] font-semibold ch-num shrink-0"
                        style={{
                          backgroundColor: allAccountRingChips
                            .slice(2)
                            .some((c) => c.tone === 'coral')
                            ? 'var(--coral-soft)'
                            : 'var(--neutral-soft)',
                          color: allAccountRingChips.slice(2).some((c) => c.tone === 'coral')
                            ? 'var(--coral-text)'
                            : 'var(--text-secondary)',
                        }}
                      >
                        {allAccountRingChips.slice(2).some((c) => c.tone === 'coral') && (
                          <span
                            className="w-1.5 h-1.5 rounded-full"
                            style={{ backgroundColor: 'var(--coral)' }}
                          />
                        )}
                        +{allAccountRingChips.length - 2}
                      </span>
                    </>
                  )}

                  <ChevronDown
                    className={cn(
                      'w-3 h-3 text-fg-muted shrink-0 transition-transform duration-150',
                      poolPopoverOpen && 'rotate-180',
                    )}
                    aria-hidden="true"
                  />
                </button>

                {poolPopoverOpen && (
                  <div className="ui-float ui-float-pop ui-anim-pop absolute right-0 top-full mt-2 z-50 w-[340px] max-w-[calc(100vw-24px)] rounded-2xl p-3">
                    <div
                      className="flex items-start justify-between gap-3 pb-2.5 border-b"
                      style={{ borderColor: 'var(--border-faint)' }}
                    >
                      <div className="min-w-0">
                        <div className="text-[12.5px] font-semibold text-fg">
                          {zh
                            ? `池内全部账号 (${allAccountRingChips.length})`
                            : `All Pooled Accounts (${allAccountRingChips.length})`}
                        </div>
                        <div className="ch-num text-[11px] text-fg-muted mt-0.5">
                          {poolSchedulingCount}/{poolTotalCount}{' '}
                          {zh ? '参与调度' : 'scheduling'} · {activeLabel}
                        </div>
                      </div>
                      <div className="ch-num text-[13px] font-semibold text-fg shrink-0">
                        {poolCuText}
                      </div>
                    </div>

                    <div className="mt-2 max-h-[300px] overflow-y-auto pr-0.5 space-y-1">
                      {allAccountRingChips.map((chip) => (
                        <button
                          key={chip.id}
                          type="button"
                          onClick={() => {
                            setPoolPopoverOpen(false);
                            route.navigate('/pool');
                          }}
                          className="w-full flex items-center gap-2.5 px-2 py-1.5 rounded-xl text-left cursor-pointer transition-colors hover:bg-[var(--hover-fill)]"
                        >
                          <CircularQuotaRing
                            value={chip.pct}
                            size={18}
                            strokeWidth={2.6}
                            tone={chip.tone}
                            showValue={false}
                          />
                          <div className="min-w-0 flex-1">
                            <div className="flex items-center gap-1.5 min-w-0">
                              <span className="truncate text-[12px] font-semibold text-fg">
                                {chip.shortLabel}
                              </span>
                              {chip.isContributor &&
                                chip.shortLabel !== '共享' &&
                                chip.shortLabel !== 'Shared' && (
                                <span
                                  className="px-1.5 py-0.2 rounded-full text-[9.5px] font-semibold shrink-0"
                                  style={{
                                    backgroundColor: 'var(--sky-soft)',
                                    color: 'var(--sky-text)',
                                  }}
                                >
                                  {zh ? '好友共享' : 'Shared'}
                                </span>
                              )}
                              {chip.healthLabel && (
                                <span
                                  className="px-1.5 py-0.2 rounded-full text-[9.5px] font-semibold shrink-0"
                                  style={{
                                    backgroundColor: 'var(--coral-soft)',
                                    color: 'var(--coral-text)',
                                  }}
                                >
                                  {chip.healthLabel}
                                </span>
                              )}
                            </div>
                            <div className="truncate text-[11px] text-fg-muted">
                              {chip.identityLabel}
                            </div>
                          </div>
                          <div className="shrink-0 text-right ch-num">
                            <div
                              className="text-[12px] font-semibold leading-tight"
                              style={{ color: ringToneTextColor(chip.tone) }}
                            >
                              {chip.pct}%
                            </div>
                            <div className="text-[10.5px] text-fg-muted leading-tight mt-0.5">
                              {chip.quotaText}
                            </div>
                          </div>
                        </button>
                      ))}
                    </div>

                    <div
                      className="mt-2 pt-2 border-t flex items-center justify-between gap-2"
                      style={{ borderColor: 'var(--border-faint)' }}
                    >
                      <span className="text-[11px] text-fg-muted">
                        {zh
                          ? '顶部最多显示 3 个，其余自动折叠至此'
                          : 'Top bar caps at 3; scroll here for all'}
                      </span>
                      <button
                        type="button"
                        onClick={() => {
                          setPoolPopoverOpen(false);
                          route.navigate('/pool');
                        }}
                        className="inline-flex items-center gap-1 text-[11.5px] font-semibold text-fg hover:underline cursor-pointer shrink-0"
                      >
                        <span>{zh ? '管理算力池' : 'Manage Pool'}</span>
                        <ArrowUpRight className="w-3 h-3" />
                      </button>
                    </div>
                  </div>
                )}
              </div>
            )}

            <button
              type="button"
              onClick={() => onOpenConnectDrawer()}
              aria-label={t('nav.connect_agent')}
              title={
                connectedAgentCount > 0
                  ? zh
                    ? `已接入 ${connectedAgentCount} 个 AI 助手 · 点击管理或接入更多`
                    : `${connectedAgentCount} AI assistant(s) connected — click to manage`
                  : t('nav.connect_agent')
              }
              className="ui-btn ui-btn-primary ui-btn-md"
            >
              <Zap className="w-3.5 h-3.5" />
              <span className="hidden min-[420px]:inline">{t('nav.connect_agent')}</span>
              {connectedAgentCount > 0 && (
                <span className="inline-flex items-center gap-1 px-1.5 py-0.5 rounded-full bg-white/15 dark:bg-black/15 text-[11px] font-semibold ch-num leading-none">
                  <span className="w-1.5 h-1.5 rounded-full bg-emerald-400" />
                  {connectedAgentCount}
                </span>
              )}
            </button>

            <div className="md:hidden" data-dismiss-scope="mobile-menu">
              <IconButton
                label={zh ? '更多' : 'More'}
                aria-expanded={mobileMenuOpen}
                onClick={() => {
                  setMobileMenuOpen((v) => !v);
                  setMobileTokenOpen(false);
                }}
              >
                <MoreHorizontal className="w-4 h-4" />
              </IconButton>
            </div>

            <WindowsCaptionButtons zh={zh} />
          </div>
        </header>

        {/* Mobile utility popover */}
        {mobileMenuOpen && (
          <div
            data-dismiss-scope="mobile-menu"
            className="ui-float ui-float-pop ui-anim-pop md:hidden fixed right-3 top-[60px] z-40 w-64 rounded-2xl p-2"
          >
            {mobileTokenOpen ? (
              <div className="p-1.5">
                <AdminTokenForm
                  zh={zh}
                  draft={adminTokenDraft}
                  authRequired={health.auth_required}
                  hasToken={hasAdminToken}
                  onDraftChange={setAdminTokenDraft}
                  onSubmit={handleSaveAdminToken}
                  onLock={handleLockConsole}
                  onCancel={() => setMobileTokenOpen(false)}
                  saveLabel={t('common.save')}
                  cancelLabel={t('common.cancel')}
                />
              </div>
            ) : (
              <>
                <button
                  type="button"
                  onClick={healthState === 'preview' ? handleRetrySync : undefined}
                  className="flex items-center gap-2 w-full px-2.5 pt-1.5 pb-1 text-left text-[12px] text-fg-secondary"
                >
                  <span
                    className="w-1.5 h-1.5 rounded-full shrink-0"
                    style={{ backgroundColor: healthColor }}
                  />
                  <span className="flex-1 truncate">
                    {healthLabel}
                    {latencyLabel && <span className="ch-num text-fg-muted"> {latencyLabel}</span>}
                  </span>
                  {healthState === 'preview' && (
                    <RefreshCw className={cn('w-3 h-3 shrink-0', retrying && 'animate-spin')} />
                  )}
                </button>
                <div className="ch-num px-2.5 pb-2 text-[11.5px] text-fg-muted">
                  {poolCuText} · {activeLabel} · {formatCU(summary.active_burn_rate_cu_hr)} CU/h
                </div>
                <div className="mx-1 mb-1 border-t" style={{ borderColor: 'var(--border-faint)' }} />
                <MenuRow
                  icon={<Sparkles />}
                  label={t('nav.quick_guide')}
                  value={zh ? '3 步' : '3 steps'}
                  onClick={handleOpenGuide}
                />
                <MenuRow
                  icon={<Globe />}
                  label={zh ? '语言' : 'Language'}
                  value={zh ? '中文' : 'English'}
                  onClick={toggleLocale}
                />
                <MenuRow
                  icon={theme === 'dark' ? <Moon /> : <Sun />}
                  label={zh ? '主题' : 'Theme'}
                  value={themeLabel}
                  onClick={handleToggleTheme}
                />
                <MenuRow
                  icon={privacyMask ? <EyeOff /> : <Eye />}
                  label={t('nav.privacy_mask')}
                  value={privacyMask ? (zh ? '已开启' : 'On') : zh ? '已关闭' : 'Off'}
                  active={privacyMask}
                  onClick={togglePrivacyMask}
                />
                <MenuRow
                  icon={<TerminalSquare />}
                  label={t('nav.workbench')}
                  href="/exp"
                  onClick={closeMobileMenu}
                />
                <MenuRow
                  icon={<Route />}
                  label={t('nav.router')}
                  href="/router"
                  onClick={closeMobileMenu}
                />
                <MenuRow
                  icon={<KeyRound />}
                  label={t('nav.settings')}
                  href="/cfg"
                  onClick={closeMobileMenu}
                />
                <MenuRow
                  icon={<Lock />}
                  label={zh ? '管理员口令' : 'Admin token'}
                  value={hasAdminToken ? (zh ? '已设置' : 'Set') : undefined}
                  active={hasAdminToken}
                  onClick={() => setMobileTokenOpen(true)}
                />
                {health.auth_required && hasAdminToken && (
                  <MenuRow
                    icon={<LogOut />}
                    label={zh ? '退出登录 / 锁定' : 'Lock / Sign Out'}
                    onClick={handleLockConsole}
                  />
                )}
              </>
            )}
          </div>
        )}

        {/* Content canvas (L0) */}
        <main className="flex-1 min-w-0 overflow-x-clip">
          <div className="max-w-[1600px] w-full mx-auto px-5 py-6 sm:px-8 sm:py-7">{children}</div>
          <div className="h-16 md:hidden" aria-hidden="true" />
        </main>
      </div>

      {/* ================================================================== */}
      {/* Mobile Bottom Tab Bar (<768px): Clean 4 Primary Sections            */}
      {/* ================================================================== */}
      <nav
        aria-label={zh ? '主导航' : 'Primary'}
        className="ui-chrome ui-chrome-bottom md:hidden fixed bottom-0 inset-x-0 z-30 grid grid-cols-4 pb-[env(safe-area-inset-bottom)]"
      >
        {mobileTabs.map((tab) => {
          const Icon = tab.icon;
          const active = tab.activeSections
            ? tab.activeSections.includes(route.section)
            : route.section === tab.section;
          return (
            <a
              key={tab.key}
              href={tab.href}
              aria-current={active ? 'page' : undefined}
              className={cn(
                'flex flex-col items-center justify-center gap-1 h-14 no-underline text-[10px] font-medium transition-colors',
                active ? 'text-fg font-semibold' : 'text-fg-muted',
              )}
            >
              <span
                className="relative flex items-center justify-center w-10 h-6 rounded-full transition-colors duration-200"
                style={active ? { backgroundColor: 'var(--accent-soft)' } : undefined}
              >
                <Icon className="w-4 h-4" />
                {tab.live && (
                  <span
                    className="absolute top-0.5 right-1.5 w-1.5 h-1.5 rounded-full"
                    style={{
                      backgroundColor: isBurning ? 'var(--coral)' : 'var(--emerald)',
                    }}
                  />
                )}
              </span>
              <span className="max-w-[68px] truncate">{tab.label}</span>
            </a>
          );
        })}
      </nav>

      <QuickSearchModal
        open={searchOpen}
        onClose={() => setSearchOpen(false)}
        zh={zh}
        placeholder={t('nav.search_placeholder')}
        items={quickJumpItems}
      />

      <ShareQuotaModal
        open={shareModalOpen}
        onClose={() => setShareModalOpen(false)}
        summary={summary}
      />
    </div>
  );
}
