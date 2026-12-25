import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  AlertCircle,
  ArrowRight,
  Check,
  CheckCircle2,
  ChevronRight,
  Clock,
  Cloud,
  Cpu,
  Download,
  Eraser,
  ExternalLink,
  Eye,
  EyeOff,
  FileJson,
  Flame,
  FolderSearch,
  GripVertical,
  HardDrive,
  Info,
  KeyRound,
  Loader2,
  Lock,
  MemoryStick,
  Monitor,
  PauseCircle,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  SearchX,
  Server,
  Settings2,
  ShieldCheck,
  Sparkles,
  Terminal,
  Trash2,
  Upload,
  Wifi,
  X,
  Zap,
} from 'lucide-react';
import type {
  AcceleratorType,
  Account,
  AccountVerifyResult,
  BrowserBridgeConnection,
  BrowserBridgeStatus,
  ContributorGuardrails,
  DiscoveredLocalCredential,
  GPUEntitlementStatus,
  ImportConflictStrategy,
  OAuthPendingSession,
  ProviderType,
  ProviderWipeResult,
  ProxyConfig,
  ProxyProbeResult,
  SubscriptionTier,
  SystemSelfTestResult,
  VerifyStepResult,
} from '../types';
import { ALL_ACCELERATORS } from '../types';
import { api, formatBytes, formatCU, formatHours } from '../lib/api';
import { isDemoSiteMode } from '../lib/demoSiteAdapter';
import {
  classifyGPUEntitlement,
  filterLegacyUnsupportedAccounts,
  filterSupportedPoolAccounts,
  formatFriendlyGpuReason,
  formatGBCompact,
  formatHourlyRate,
  formatSSHAuthBadge,
  formatSSHGpuSummaryPill,
  formatSSHHostSpecsCompact,
  getAccountPrimaryTitle,
  getAccountProvider,
  getSSHRentalExpiryStatus,
  getSSHSlotCounts,
  isAccountHealthCritical,
  shortenGPUModelName,
} from '../lib/providers';
import { getSSHNodeDisplayState } from '../lib/sshNodeState';
import {
  loadAccountOrder,
  loadHideNonScheduling,
  partitionAndSortAccounts,
  reorderAccountIds,
  saveAccountOrder,
  saveHideNonScheduling,
} from '../lib/accountOrder';
import { isoToLocalDatetimeInput } from '../lib/format';
import { useI18n } from '../i18n';
import {
  AccountHealthBadge,
  CopyButton,
  DEMO_PROXIES,
  formatRelativeCountdown,
  HardwareTierBadge,
  PlatformProviderBadge,
  SubscriptionTierBadge,
} from '../components/layout/telemetryUi';
import {
  DeleteAccountConfirmModal,
  SSHConnectModal,
} from '../components/providers/ProviderModals';
import {
  ActionButton,
  AnimatedNumber,
  CircularQuotaRing,
  cn,
  DialogModal,
  EmptyState,
  IconButton,
  InsetWell,
  LayeredCard,
  PageHeader,
  SegmentedQuotaBar,
  SegmentedTabs,
  SlideOver,
  StatusPill,
  Switch,
  type QuotaRingTone,
  type SemanticTone,
} from '../components/ui/primitives';
import { BrowserBridgePanel } from '../components/bridge/BrowserBridgePanel';
import { PublicAPIV2Panel } from '../components/bridge/PublicAPIV2Panel';

export interface AccountPoolPageProps {
  accounts: Account[];
  proxies?: ProxyConfig[];
  deploymentMode?: 'local' | 'cloud';
  onAccountsChanged: () => void;
}

// Smart client-side extractor for pasted localhost callback URLs or raw Google auth codes
function extractAuthCodePreview(raw: string): {
  valid: boolean;
  code: string;
  stateFromUrl?: string;
  sourceKind: 'url' | 'raw' | 'empty';
} {
  const trimmed = raw.trim();
  if (!trimmed) return { valid: false, code: '', sourceKind: 'empty' };

  if (trimmed.startsWith('http://') || trimmed.startsWith('https://') || trimmed.includes('code=')) {
    try {
      const normalized = trimmed.startsWith('http') ? trimmed : `http://localhost/?${trimmed}`;
      const u = new URL(normalized);
      const code = u.searchParams.get('code') || '';
      const st = u.searchParams.get('state') || undefined;
      return {
        valid: code.length >= 10,
        code,
        stateFromUrl: st,
        sourceKind: 'url',
      };
    } catch {
      const m = trimmed.match(/[?&]code=([^&#\s]+)/);
      if (m) {
        const code = decodeURIComponent(m[1]);
        return { valid: code.length >= 10, code, sourceKind: 'url' };
      }
    }
  }

  return {
    valid: trimmed.length >= 10,
    code: trimmed,
    sourceKind: 'raw',
  };
}

// ============================================================================
// Shared building blocks
// ============================================================================

const LIST_GPU_ORDER: AcceleratorType[] = ['G4', 'H100', 'A100', 'L4', 'T4'];
const CYCLE_QUOTA_PRESETS = [2500, 1000, 500, 100] as const;
const MAX_VMS_PRESETS = [1, 2, 3, 4, 5] as const;

const fmtCU = (v: number) => formatCU(v);
const fmtSmartCU = (v: number) =>
  Math.abs(v - Math.round(v)) < 0.005 ? formatCU(v, 0) : formatCU(v, 2);
const fmtHours = (v: number) => formatHours(v);

function defaultMaxVmsForTier(tier: SubscriptionTier): number {
  switch (tier) {
    case 'AI_ULTRA':
    case 'PRO_PLUS':
      return 5;
    case 'PRO':
    case 'PAYG':
      return 2;
    default:
      return 1;
  }
}

function defaultCycleCuForTier(tier: SubscriptionTier): number {
  switch (tier) {
    case 'AI_ULTRA':
      return 2500;
    case 'PRO_PLUS':
      return 500;
    case 'PRO':
      return 100;
    case 'PAYG':
      return 100;
    default:
      return 100;
  }
}

/** Dual-segment quota geometry shared by the list rows and the drawer. */
function computeQuota(account: Account) {
  const hasIssue = isAccountHealthCritical(account.health);

  if (account.subscription_tier === 'FREE' && account.paid_cu_balance <= 0) {
    const freeCu = Math.max(0, account.free_quota?.remaining_free_cu ?? 0);
    const pct = Math.min(100, (freeCu / 15) * 100);
    return {
      isColabFreeOnly: true,
      reserveCu: 0,
      cycleTotalCu: 15,
      cycleMax: 15,
      schedulableCu: freeCu,
      reservePct: 0,
      schedulablePct: pct,
      remainingPct: pct,
      ringValue: pct,
      ringTone: (hasIssue ? 'coral' : 'sky') as QuotaRingTone,
      barTone: (hasIssue ? 'coral' : 'sky') as 'emerald' | 'coral' | 'amber' | 'sky',
      barValue: pct,
      g4Hours: freeCu / 1.96,
    };
  }

  const reserveCu = Math.max(0, account.guardrails?.min_reserve_cu || 0);
  const baseCycleCu =
    account.reference_cycle_cu > 0
      ? account.reference_cycle_cu
      : defaultCycleCuForTier(account.subscription_tier);
  const cycleTotalCu = Math.max(baseCycleCu, account.paid_cu_balance, 1);
  const cycleMax = Math.max(cycleTotalCu, reserveCu, 1);
  const schedulableCu = Math.max(0, account.schedulable_cu ?? account.paid_cu_balance - reserveCu);
  const reservePct = Math.min(100, (reserveCu / cycleMax) * 100);
  const schedulablePct = Math.min(100, (schedulableCu / cycleMax) * 100);
  const remainingPct = Math.min(100, (account.paid_cu_balance / cycleMax) * 100);
  const ringValue = account.is_contributor ? schedulablePct : remainingPct;
  const g4Rate = account.gpu_entitlements?.G4?.calibrated_burn_rate || 9.66;

  let ringTone: QuotaRingTone = 'emerald';
  let barTone: 'emerald' | 'coral' | 'amber' | 'sky' = 'emerald';

  if (hasIssue || ringValue <= 15) {
    ringTone = 'coral';
    barTone = 'coral';
  } else if (account.expiring_soon_cu > 0) {
    ringTone = 'coral';
    barTone = ringValue <= 35 ? 'coral' : 'emerald';
  } else if (ringValue <= 35) {
    ringTone = 'amber';
    barTone = 'amber';
  } else if (account.is_contributor) {
    ringTone = 'emerald';
    barTone = 'sky';
  }

  return {
    isColabFreeOnly: false,
    reserveCu,
    cycleTotalCu,
    cycleMax,
    schedulableCu,
    reservePct,
    schedulablePct,
    remainingPct,
    ringValue,
    ringTone,
    barTone,
    barValue: ringValue,
    g4Hours: schedulableCu / g4Rate,
  };
}

function resolveGpuStatus(account: Account, acc: AcceleratorType): GPUEntitlementStatus {
  const cls = classifyGPUEntitlement(account, acc);
  if (cls.state === 'cooldown') return 'COOLDOWN';
  const allowedByContrib =
    !account.is_contributor ||
    account.guardrails.allowed_gpus.length === 0 ||
    account.guardrails.allowed_gpus.includes(acc);
  return !allowedByContrib ? 'INELIGIBLE' : account.gpu_entitlements?.[acc]?.status || 'AVAILABLE';
}

function gpuDotColor(status: GPUEntitlementStatus): string {
  if (status === 'TIER_RESTRICTED' || status === 'COOLDOWN') return 'var(--amber)';
  if (status === 'INELIGIBLE' || status === 'UNKNOWN') return 'var(--border-strong)';
  return 'var(--emerald)';
}

/** Raw runtime channel protocol. Technical: shown only inside the inspector drawer. */
function backendSummary(account: Account): string {
  if (account.public_api_supported && account.tunnel_api_supported) return 'v1beta + /tun/m';
  if (account.public_api_supported) return 'v1beta';
  if (account.tunnel_api_supported) return '/tun/m';
  return '—';
}

/** One plain sentence for what `backendSummary` means. */
function backendExplanation(account: Account, zh: boolean): string {
  if (account.public_api_supported && account.tunnel_api_supported) {
    return zh
      ? '已启用推荐的 VS Code v2 官方新协议（最长 200s 异步等卡、更稳更抗 503），同时保留隧道兜底'
      : 'Recommended official VS Code v2 protocol active (200s async allocation) with tunnel fallback';
  }
  if (account.public_api_supported) {
    return zh
      ? '已启用推荐的 VS Code v2 官方新协议（colaboratory.googleapis.com），支持最长 200s 异步等卡'
      : 'Recommended official VS Code v2 protocol active (colaboratory.googleapis.com)';
  }
  if (account.tunnel_api_supported) {
    return zh
      ? '当前仍在使用旧隧道协议（/tun/m/assign，约 30s 易报 503 且 Google 将逐步下线），强烈建议在上方「VS Code v2 新协议通道」一键升级'
      : 'Still on legacy /tun/m/assign tunnel (30s 503 cutoffs, being retired by Google) — strongly recommended to upgrade to v2 above';
  }
  return zh
    ? '还没有探测到可用通道，刷新余额后会自动重试'
    : 'No channel detected yet — refreshing the balance retries automatically';
}

/** Short channel status for pills (`v2 新协议就绪` / `旧隧道（建议升级）`). */
function backendShortLabel(account: Account, zh: boolean): string {
  if (account.public_api_supported) {
    return zh ? 'v2 新协议就绪' : 'v2 protocol ready';
  }
  if (account.tunnel_api_supported) return zh ? '旧隧道 · 建议升级 v2' : 'Legacy · upgrade to v2';
  return zh ? '等待探测' : 'Pending';
}

/** Plain tooltip for one GPU availability dot. */
function gpuDotTitle(
  acc: AcceleratorType,
  status: GPUEntitlementStatus,
  reason: string | undefined,
  zh: boolean,
): string {
  const clsState =
    status === 'COOLDOWN'
      ? 'cooldown'
      : status === 'INELIGIBLE' || status === 'TIER_RESTRICTED'
        ? 'locked'
        : 'available';
  const localized = formatFriendlyGpuReason(reason, clsState, zh);
  if (localized) return `${acc}${zh ? '：' : ': '}${localized}`;
  if (status === 'AVAILABLE') return zh ? `${acc}：可用` : `${acc}: available`;
  if (status === 'COOLDOWN') {
    return zh
      ? `${acc}：区域暂时缺卡（冷却中），稍后自动恢复`
      : `${acc}: capacity cooldown, recovers automatically`;
  }
  if (status === 'TIER_RESTRICTED') {
    return zh
      ? `${acc}：当前套餐受限`
      : `${acc}: restricted on current plan`;
  }
  if (status === 'INELIGIBLE') {
    return zh ? `${acc}：号主未开放或套餐不支持` : `${acc}: not enabled by the owner or the plan`;
  }
  return zh ? `${acc}：尚未验证` : `${acc}: not verified yet`;
}

function splitCsv(value: string): string[] {
  return value
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/** Quiet semantic message strip (success / error feedback). */
function Notice({
  tone,
  icon,
  children,
  onDismiss,
  dismissLabel = 'Dismiss',
}: {
  tone: Extract<SemanticTone, 'emerald' | 'rose' | 'amber' | 'accent'>;
  icon?: React.ReactNode;
  children: React.ReactNode;
  onDismiss?: () => void;
  dismissLabel?: string;
}) {
  return (
    <div
      data-tone={tone}
      role={tone === 'rose' ? 'alert' : tone === 'accent' ? 'note' : 'status'}
      className="flex items-start gap-2 rounded-xl border px-3.5 py-2.5 text-[12.5px] leading-relaxed"
      style={{
        color: 'var(--tone-fg)',
        backgroundColor: 'var(--tone-soft)',
        borderColor: 'var(--tone-border)',
      }}
    >
      {icon != null && (
        <span className="shrink-0 mt-px [&>svg]:w-4 [&>svg]:h-4">{icon}</span>
      )}
      <span className="flex-1 min-w-0">{children}</span>
      {onDismiss && (
        <IconButton label={dismissLabel} size="sm" onClick={onDismiss} className="-my-0.5 -mr-1.5">
          <X className="w-3.5 h-3.5" />
        </IconButton>
      )}
    </div>
  );
}

function Field({
  label,
  htmlFor,
  hint,
  children,
  className,
}: {
  label: React.ReactNode;
  htmlFor?: string;
  hint?: React.ReactNode;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <div className={cn('space-y-1.5', className)}>
      <div className="flex items-baseline justify-between gap-2">
        <label htmlFor={htmlFor} className="block text-[11.5px] font-medium text-fg-secondary">
          {label}
        </label>
        {hint != null && <span className="text-[11.5px] text-fg-muted">{hint}</span>}
      </div>
      {children}
    </div>
  );
}

/** Pill toggle for an accelerator tier (sits on an L1 well, so the idle fill is L2). */
function GpuPillToggle({
  accelerator,
  active,
  onToggle,
}: {
  accelerator: AcceleratorType;
  active: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      aria-pressed={active}
      onClick={onToggle}
      className={cn(
        'rounded-full px-3 py-1 text-xs ch-num font-semibold border transition-colors cursor-pointer',
        active
          ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
          : 'bg-surface-2 text-fg-muted border-line hover:text-fg-secondary hover:border-line-strong',
      )}
    >
      {accelerator}
    </button>
  );
}

function SwitchRow({
  label,
  description,
  checked,
  onChange,
  disabled,
}: {
  label: string;
  description?: React.ReactNode;
  checked: boolean;
  onChange: (next: boolean) => void;
  disabled?: boolean;
}) {
  return (
    <label
      className={cn(
        'flex items-center justify-between gap-3',
        disabled ? 'cursor-not-allowed' : 'cursor-pointer',
      )}
    >
      <span className="min-w-0">
        <span className="block text-[12.5px] text-fg">{label}</span>
        {description != null && (
          <span className="block text-[11.5px] leading-relaxed text-fg-muted">{description}</span>
        )}
      </span>
      <Switch checked={checked} onChange={onChange} label={label} disabled={disabled} />
    </label>
  );
}

function ProbeReadout({
  probe,
  displayIP,
  zh,
}: {
  probe: ProxyProbeResult;
  displayIP: (ip: string | undefined | null) => string;
  zh: boolean;
}) {
  return probe.healthy ? (
    <div className="flex flex-wrap items-center gap-2 text-[12px]">
      <StatusPill tone="emerald" size="xs" dot mono>
        {probe.latency_ms} ms
      </StatusPill>
      <span className="ch-num text-fg-secondary">
        {zh ? '出口 IP' : 'Exit IP'} {displayIP(probe.exit_ip)} ·{' '}
        {probe.region || (zh ? '已连通' : 'Verified')}
      </span>
    </div>
  ) : (
    <div className="flex flex-wrap items-center gap-2 text-[12px]">
      <StatusPill tone="rose" size="xs" dot>
        {zh ? '连不上' : 'Unreachable'}
      </StatusPill>
      <span className="text-fg-secondary">
        {probe.error || (zh ? '网络不通，请检查代理地址' : 'Unreachable')}
      </span>
    </div>
  );
}

// ============================================================================
// Page
// ============================================================================

export function AccountPoolPage({
  accounts,
  proxies: propProxies,
  deploymentMode,
  onAccountsChanged,
}: AccountPoolPageProps) {
  const { locale, t, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const [detectedMode, setDetectedMode] = useState<'local' | 'cloud'>(deploymentMode ?? 'local');
  useEffect(() => {
    if (deploymentMode) {
      setDetectedMode(deploymentMode);
      return;
    }
    api
      .getHealth()
      .then((h) => {
        if (h?.deployment_mode) setDetectedMode(h.deployment_mode);
      })
      .catch(() => {});
  }, [deploymentMode]);
  const isCloudMode = (deploymentMode ?? detectedMode) === 'cloud';

  // Browser Bridge connection status is shared with the account cards so each Colab
  // account can show whether its real-browser channel is online or offline.
  const [bridgeStatus, setBridgeStatus] = useState<BrowserBridgeStatus | null>(null);
  const bridgeConnectionsByAccount = useMemo(() => {
    const map = new Map<string, BrowserBridgeConnection>();
    for (const conn of bridgeStatus?.connections || []) {
      map.set(conn.account_id, conn);
    }
    return map;
  }, [bridgeStatus]);
  const scrollToBrowserBridge = useCallback(() => {
    window.dispatchEvent(new CustomEvent('colabhive:open-browser-bridge'));
    document.getElementById('browser-bridge-panel')?.scrollIntoView({
      behavior: 'smooth',
      block: 'start',
    });
  }, []);
  const scrollToPublicAPIV2 = useCallback((accountId?: string) => {
    window.dispatchEvent(new CustomEvent('colabhive:open-public-api-v2', { detail: { accountId } }));
    document.getElementById('public-api-v2-panel')?.scrollIntoView({
      behavior: 'smooth',
      block: 'start',
    });
  }, []);

  const [proxies, setProxies] = useState<ProxyConfig[]>(() =>
    propProxies || (isDemoSiteMode() ? DEMO_PROXIES : []),
  );
  const [search, setSearch] = useState('');
  const [providerFilter, setProviderFilter] = useState<'all' | ProviderType>('all');
  const [groupFilter, setGroupFilter] = useState<string>('all');
  const [customOrder, setCustomOrder] = useState<string[]>(() => loadAccountOrder());
  const [hideNonScheduling, setHideNonScheduling] = useState<boolean>(() =>
    loadHideNonScheduling(),
  );
  const [draggingId, setDraggingId] = useState<string | null>(null);
  const [draggingGroup, setDraggingGroup] = useState<'scheduling' | 'nonScheduling' | null>(null);
  const [dropIndicator, setDropIndicator] = useState<{
    group: 'scheduling' | 'nonScheduling';
    targetId: string;
    position: 'before' | 'after';
  } | null>(null);
  const justDraggedRef = useRef(false);
  const dragClickResetRef = useRef<number | null>(null);
  const pointerDownBlockedDragRef = useRef(false);
  const customOrderMountedRef = useRef(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [banner, setBanner] = useState<{
    kind: 'ok' | 'err';
    text: string;
    diagAccount?: Account;
  } | null>(null);

  // Active overlays
  const [oauthWizardOpen, setOauthWizardOpen] = useState(false);
  const [sshModalOpen, setSshModalOpen] = useState(false);
  const [editingSshAccount, setEditingSshAccount] = useState<Account | null>(null);
  const [deleteConfirmAccount, setDeleteConfirmAccount] = useState<Account | null>(null);
  const [deletingAccount, setDeletingAccount] = useState(false);
  const [transferHubOpen, setTransferHubOpen] = useState(false);
  const [transferInitialTab, setTransferInitialTab] = useState<TransferTab>('scan');
  const [transferInitialVaultMode, setTransferInitialVaultMode] = useState<'export' | 'import'>(
    'export',
  );
  const [selfTestOpen, setSelfTestOpen] = useState(false);
  const [selectedAccountId, setSelectedAccountId] = useState<string | null>(null);
  const [focusQuotaSection, setFocusQuotaSection] = useState(false);
  const [focusWipeSection, setFocusWipeSection] = useState(false);
  const [diagAccountId, setDiagAccountId] = useState<string | null>(null);
  const [diagFallbackAccount, setDiagFallbackAccount] = useState<Account | null>(null);

  // The drawer & diagnostic modal always read the live account so telemetry stays fresh after a refresh.
  const editingAccount = useMemo(
    () => accounts.find((a) => a.id === selectedAccountId) ?? null,
    [accounts, selectedAccountId],
  );

  const activeDiagAccount = useMemo(() => {
    if (!diagAccountId) return null;
    return accounts.find((a) => a.id === diagAccountId) ?? diagFallbackAccount;
  }, [accounts, diagAccountId, diagFallbackAccount]);

  const openAccountDiagnostic = useCallback((acct: Account) => {
    setDiagFallbackAccount(acct);
    setDiagAccountId(acct.id);
  }, []);

  const closeAccountDiagnostic = useCallback(() => {
    setDiagAccountId(null);
    setDiagFallbackAccount(null);
  }, []);

  useEffect(() => {
    api
      .listProxies()
      .then((list) => {
        if (list) setProxies(list);
      })
      .catch(() => {
        if (propProxies) setProxies(propProxies);
      });
  }, [propProxies]);

  // All v1.2 first-class executable GPU providers: Google Colab + SSH GPU machines
  const activeTabAccounts = useMemo(
    () => filterSupportedPoolAccounts(accounts),
    [accounts],
  );
  // Archived legacy unsupported provider rows (e.g., RunPod/Vast.ai from older builds) shown in delete-only section (P1-7)
  const legacyAccounts = useMemo(
    () => filterLegacyUnsupportedAccounts(accounts),
    [accounts],
  );

  const providerCounts = useMemo(() => {
    const counts: Record<'all' | 'colab' | 'ssh', number> = {
      all: activeTabAccounts.length,
      colab: 0,
      ssh: 0,
    };
    for (const a of activeTabAccounts) {
      const p = getAccountProvider(a);
      if (p === 'colab' || p === 'ssh') counts[p] += 1;
    }
    return counts;
  }, [activeTabAccounts]);

  const allGroups = useMemo(() => {
    const s = new Set<string>();
    for (const a of activeTabAccounts) {
      if (providerFilter !== 'all' && getAccountProvider(a) !== providerFilter) continue;
      for (const g of a.groups || []) s.add(g);
    }
    return Array.from(s);
  }, [activeTabAccounts, providerFilter]);

  useEffect(() => {
    return () => {
      if (dragClickResetRef.current !== null) {
        window.clearTimeout(dragClickResetRef.current);
      }
    };
  }, []);

  // AGY-08: Persist customOrder in an effect (outside React state updater to avoid StrictMode double side effects)
  useEffect(() => {
    if (!customOrderMountedRef.current) {
      customOrderMountedRef.current = true;
      return;
    }
    saveAccountOrder(customOrder);
  }, [customOrder]);

  // AGY-18: Reset groupFilter to 'all' if the currently selected group disappears from allGroups
  useEffect(() => {
    if (groupFilter !== 'all' && !allGroups.includes(groupFilter)) {
      setGroupFilter('all');
    }
  }, [groupFilter, allGroups]);

  // AGY-18: Prune stale IDs from customOrder ONLY against authoritative unfiltered activeTabAccounts
  useEffect(() => {
    if (activeTabAccounts.length === 0) return;
    const validIds = new Set(activeTabAccounts.map((a) => a.id));
    setCustomOrder((prev) => {
      if (prev.length === 0) return prev;
      const pruned = prev.filter((id) => validIds.has(id));
      return pruned.length === prev.length ? prev : pruned;
    });
  }, [activeTabAccounts]);

  const hasEffectiveCustomOrder = useMemo(() => {
    if (customOrder.length === 0 || activeTabAccounts.length < 2) return false;
    const validIds = new Set(activeTabAccounts.map((a) => a.id));
    let matched = 0;
    for (const id of customOrder) {
      if (validIds.has(id)) matched += 1;
    }
    return matched >= 2;
  }, [customOrder, activeTabAccounts]);

  const handleToggleHideNonScheduling = useCallback((next: boolean) => {
    setHideNonScheduling(next);
    saveHideNonScheduling(next);
  }, []);

  const handleResetCustomOrder = useCallback(() => {
    setCustomOrder([]);
  }, []);

  const filteredBase = useMemo(() => {
    return activeTabAccounts.filter((a) => {
      if (providerFilter !== 'all' && getAccountProvider(a) !== providerFilter) return false;
      if (groupFilter !== 'all' && !(a.groups || []).includes(groupFilter)) return false;
      if (search.trim()) {
        const q = search.toLowerCase();
        const hay = `${a.email} ${a.alias || ''} ${a.display_name || ''} ${a.provider || 'colab'} ${a.provider_meta?.ssh_host || ''} ${a.provider_meta?.remote_vendor || ''} ${a.provider_meta?.default_gpu_name || ''} ${(a.groups || []).join(' ')} ${a.notes || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  }, [activeTabAccounts, providerFilter, groupFilter, search]);

  const { scheduling: schedulingAccounts, nonScheduling: nonSchedulingAccounts } = useMemo(
    () => partitionAndSortAccounts(filteredBase, customOrder),
    [filteredBase, customOrder],
  );

  const visibleNonSchedulingAccounts = useMemo(
    () => (hideNonScheduling ? [] : nonSchedulingAccounts),
    [hideNonScheduling, nonSchedulingAccounts],
  );
  const hiddenNonSchedulingCount = hideNonScheduling ? nonSchedulingAccounts.length : 0;
  const visibleAccountCount = schedulingAccounts.length + visibleNonSchedulingAccounts.length;

  const commitReorderInGroup = useCallback(
    (
      group: 'scheduling' | 'nonScheduling',
      draggedId: string,
      targetId: string,
      position: 'before' | 'after',
    ) => {
      const groupList = group === 'scheduling' ? schedulingAccounts : nonSchedulingAccounts;
      const groupIds = groupList.map((a) => a.id);
      // AGY-08: Strictly validate that BOTH source and target belong to the SAME partition!
      if (!groupIds.includes(draggedId) || !groupIds.includes(targetId) || draggedId === targetId) {
        return;
      }
      const allIds = activeTabAccounts.map((a) => a.id);
      setCustomOrder((prev) =>
        reorderAccountIds(allIds, prev, groupIds, draggedId, targetId, position),
      );
    },
    [activeTabAccounts, nonSchedulingAccounts, schedulingAccounts],
  );

  const markDragEnded = useCallback(() => {
    pointerDownBlockedDragRef.current = false;
    setDraggingId(null);
    setDraggingGroup(null);
    setDropIndicator(null);
    justDraggedRef.current = true;
    if (dragClickResetRef.current !== null) {
      window.clearTimeout(dragClickResetRef.current);
    }
    dragClickResetRef.current = window.setTimeout(() => {
      justDraggedRef.current = false;
      dragClickResetRef.current = null;
    }, 120);
  }, []);

  const handleRefreshOne = useCallback(
    async (id: string) => {
      setBusyId(id);
      try {
        await api.refreshAccountQuota(id);
        onAccountsChanged();
        setBanner({
          kind: 'ok',
          text: zh ? '已同步最新算力余额与显卡状态' : 'Synced latest compute balance & GPU status',
        });
      } catch (err) {
        setBanner({
          kind: 'err',
          text: err instanceof Error ? err.message : 'Refresh failed',
        });
      } finally {
        setBusyId(null);
      }
    },
    [onAccountsChanged, zh],
  );

  const handleToggleEnabled = useCallback(
    async (acct: Account) => {
      setBusyId(acct.id);
      const nextEnabled = !acct.enabled;
      try {
        await api.updateAccount(acct.id, { enabled: nextEnabled });
        onAccountsChanged();
        const label = getAccountPrimaryTitle(acct, displayEmail);
        if (!nextEnabled) {
          setBanner({
            kind: 'ok',
            text: hideNonScheduling
              ? zh
                ? `已取消调度 ${label} 并自动隐藏（点击「已隐藏非调度」可随时查看或恢复）`
                : `Paused scheduling for ${label} and hid it (toggle "Hidden non-scheduling" anytime to view)`
              : zh
                ? `已取消调度 ${label}，卡片已自动排至列表末尾`
                : `Paused scheduling for ${label} — moved to the bottom of the list`,
          });
        }
      } catch (err) {
        setBanner({
          kind: 'err',
          text: err instanceof Error ? err.message : 'Update failed',
        });
      } finally {
        setBusyId(null);
      }
    },
    [displayEmail, hideNonScheduling, onAccountsChanged, zh],
  );

  /** Opens crisp in-app confirmation modal (replaces browser `window.confirm`). */
  const requestDeleteAccount = useCallback((acct: Account) => {
    setDeleteConfirmAccount(acct);
  }, []);

  /** Confirms and deletes the account on the server. */
  const handleConfirmDeleteAccount = useCallback(
    async (acct: Account) => {
      setDeletingAccount(true);
      setBusyId(acct.id);
      setBanner(null);
      try {
        await api.deleteAccount(acct.id);
        setDeleteConfirmAccount(null);
        setCustomOrder((prev) => prev.filter((id) => id !== acct.id));
        if (selectedAccountId === acct.id) {
          setFocusQuotaSection(false);
          setFocusWipeSection(false);
          setSelectedAccountId(null);
        }
        onAccountsChanged();
        setBanner({
          kind: 'ok',
          text: zh
            ? `已移出算力池：${getAccountPrimaryTitle(acct, displayEmail)}`
            : `Removed from pool: ${getAccountPrimaryTitle(acct, displayEmail)}`,
        });
      } catch (err) {
        setDeleteConfirmAccount(null);
        setBanner({
          kind: 'err',
          text:
            err instanceof Error
              ? err.message
              : zh
                ? '移出账号失败，请检查网络连接或服务状态后重试'
                : 'Delete failed. Please check your connection and try again.',
        });
      } finally {
        setDeletingAccount(false);
        setBusyId(null);
      }
    },
    [displayEmail, onAccountsChanged, selectedAccountId, zh],
  );

  // First-class v1.2 multi-provider onboarding cards (Google Colab + SSH GPU machines)
  const onboardingWays: {
    key: string;
    primary?: boolean;
    tint: 'accent' | 'emerald' | 'sky' | 'amber';
    badge?: string;
    icon: React.ReactNode;
    title: string;
    body: string;
    onClick: () => void;
  }[] = [
    {
      key: 'oauth',
      primary: true,
      tint: 'accent',
      badge: zh ? '免费 T4 / Pro / Ultra' : 'Free T4 / Pro / Ultra',
      icon: <Plus />,
      title: isCloudMode
        ? zh
          ? 'Google Colab（远程 PKCE）'
          : 'Google Colab (Remote PKCE)'
        : zh
          ? 'Google Colab 账号'
          : 'Google Colab Account',
      body: zh
        ? '走 Google 官方登录粘贴授权码即可，零密码暴露，支持多账号池化与自动接力。'
        : 'Official Google OAuth sign-in with zero password exposure, pooling, and auto-failover.',
      onClick: () => setOauthWizardOpen(true),
    },
    {
      key: 'ssh',
      tint: 'emerald',
      badge: zh ? 'AutoDL / 云租机 / 实验室' : 'AutoDL / Cloud SSH / Lab',
      icon: <Server />,
      title: zh ? 'SSH 显卡机器' : 'SSH GPU Machine',
      body: zh
        ? '粘贴一行 ssh -p 命令即连 AutoDL、Vast.ai/RunPod 租机、闲鱼多卡、实验室或家用机；自动探测每张卡槽位与退租清理。'
        : 'Paste a 1-line ssh command for AutoDL, Vast.ai/RunPod SSH instances, shared multi-GPU rigs, lab or home PCs with live GPU slot probing.',
      onClick: () => setSshModalOpen(true),
    },
  ];

  return (
    <div className="space-y-5">
      <PageHeader
        title={zh ? '账号与算力池' : 'Accounts & Compute Pool'}
        subtitle={
          zh
            ? '统一汇聚 Google Colab 与 SSH 显卡机器（AutoDL / 云租机 / 闲鱼多卡 / 实验室），一池调度、自动避坑与无缝跨节点接力。'
            : 'Unify Google Colab and SSH GPU machines (AutoDL / Cloud SSH / Shared Multi-GPU / Lab) into one smart compute pool.'
        }
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <ActionButton
              variant="primary"
              size="md"
              icon={<Plus />}
              onClick={() => setOauthWizardOpen(true)}
            >
              {zh ? '添加 Colab' : 'Add Colab'}
            </ActionButton>
            <ActionButton
              variant="secondary"
              size="md"
              icon={<Server />}
              onClick={() => setSshModalOpen(true)}
            >
              {zh ? '接入 SSH 显卡' : 'Add SSH GPU'}
            </ActionButton>
            <ActionButton
              variant="secondary"
              size="md"
              icon={isCloudMode ? <Upload /> : <FolderSearch />}
              onClick={() => {
                setTransferInitialTab(isCloudMode ? 'vault' : 'scan');
                setTransferInitialVaultMode('export');
                setTransferHubOpen(true);
              }}
            >
              {isCloudMode
                ? zh
                  ? '.chvault 迁移包'
                  : '.chvault Vault'
                : zh
                  ? '本地导入/备份'
                  : 'Import / Vault'}
            </ActionButton>
            <ActionButton
              variant="secondary"
              size="md"
              icon={<Activity />}
              onClick={() => setSelfTestOpen(true)}
              title={
                zh
                  ? '系统功能自检：检测加密保险箱、网络连通性与 MCP 路由'
                  : 'System Self-Test: check encrypted vault, connectivity & MCP router'
              }
            >
              {zh ? '系统自检' : 'Self-Test'}
            </ActionButton>
          </div>
        }
      />

      {/* Official VS Code v2 New Protocol (`colaboratory.googleapis.com`) — Recommended Primary Channel */}
      <PublicAPIV2Panel
        accounts={accounts}
        onAddColab={() => setOauthWizardOpen(true)}
        onAccountsChanged={onAccountsChanged}
      />

      {/* Real-Browser Grab Channel (Browser Bridge) optional companion channel */}
      <BrowserBridgePanel
        accounts={accounts}
        isCloudMode={isCloudMode}
        onAddColab={() => setOauthWizardOpen(true)}
        onStatusChange={setBridgeStatus}
      />

      {/* 3-Way Compute Node Onboarding */}
      <>
          <LayeredCard padding="sm" staggerIndex={0}>
            <div className="mb-3 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 px-0.5">
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="text-[13.5px] font-semibold text-fg">
                  {zh ? '接入新的算力节点' : 'Add Compute Nodes'}
                </h2>
                <StatusPill tone="emerald" size="xs">
                  {zh ? 'Google Colab · SSH 显卡机器' : 'Google Colab · SSH GPU'}
                </StatusPill>
              </div>
              <span className="inline-flex items-center gap-1.5 text-[11.5px] text-fg-muted">
                <ShieldCheck className="w-3.5 h-3.5 shrink-0 text-[var(--emerald-text)]" />
                {zh
                  ? '所有凭证经 AES-256-GCM 加密保存在本机，永不上传第三方'
                  : 'All credentials AES-256-GCM encrypted locally — never leaves your host'}
              </span>
            </div>

            <div className="ui-stagger grid grid-cols-1 gap-3.5 sm:grid-cols-2">
              {onboardingWays.map((way) => (
                <button
                  key={way.key}
                  type="button"
                  onClick={way.onClick}
                  className="ui-bento-tile group items-stretch gap-3 text-left cursor-pointer"
                >
                  <span className="flex items-start justify-between gap-2">
                    <span className="flex items-center gap-2 min-w-0">
                      <span
                        className={cn(
                          'flex items-center justify-center w-9 h-9 shrink-0 rounded-xl [&>svg]:w-[18px] [&>svg]:h-[18px]',
                          way.primary && 'ui-glow-badge',
                        )}
                        style={
                          way.primary
                            ? undefined
                            : { color: `var(--${way.tint}-text)`, backgroundColor: `var(--${way.tint}-soft)` }
                        }
                      >
                        {way.icon}
                      </span>
                      {way.badge && (
                        <StatusPill tone={way.primary ? 'neutral' : way.tint} size="xs">
                          {way.badge}
                        </StatusPill>
                      )}
                    </span>
                    <ArrowRight className="w-4 h-4 mt-1 shrink-0 text-fg-muted transition-transform duration-200 group-hover:translate-x-0.5 group-hover:text-accent-text" />
                  </span>
                  <span className="block min-w-0 space-y-1">
                    <span className="block text-[13.5px] font-semibold text-fg">{way.title}</span>
                    <span className="block text-[12px] leading-relaxed text-fg-secondary">
                      {way.body}
                    </span>
                  </span>
                </button>
              ))}
            </div>
          </LayeredCard>
        </>

      {banner && (
        <Notice
          tone={banner.kind === 'ok' ? 'emerald' : 'rose'}
          icon={banner.kind === 'ok' ? <CheckCircle2 /> : <AlertCircle />}
          onDismiss={() => setBanner(null)}
          dismissLabel={zh ? '关闭提示' : 'Dismiss'}
        >
          <span className="inline-flex flex-wrap items-center gap-2.5">
            <span>{banner.text}</span>
            {banner.diagAccount && (
              <ActionButton
                variant="secondary"
                size="xs"
                icon={<Activity />}
                onClick={() => openAccountDiagnostic(banner.diagAccount!)}
              >
                {zh ? '立即连通自检' : 'Test Now'}
              </ActionButton>
            )}
          </span>
        </Notice>
      )}

      {/* Filters: Provider Tabs + Optional Group Pills + Search */}
      {activeTabAccounts.length > 0 && (
        <div className="space-y-2.5">
          <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
            <SegmentedTabs<'all' | ProviderType>
              size="sm"
              aria-label={zh ? '平台筛选' : 'Provider filter'}
              className="min-w-0"
              value={providerFilter}
              onChange={(next) => {
                setProviderFilter(next);
                setGroupFilter('all');
              }}
              options={[
                {
                  value: 'all',
                  label: zh ? '全部节点' : 'All Nodes',
                  count: providerCounts.all,
                },
                {
                  value: 'colab',
                  label: 'Colab',
                  count: providerCounts.colab,
                },
                {
                  value: 'ssh',
                  label: zh ? 'SSH 显卡' : 'SSH GPU',
                  count: providerCounts.ssh,
                },
              ]}
            />

            <div className="relative w-full sm:w-64 shrink-0">
              <Search className="w-3.5 h-3.5 absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-muted pointer-events-none" />
              <input
                type="text"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder={
                  zh ? '搜索邮箱 / SSH 主机 / 显卡 / 分组…' : 'Search email / SSH host / GPU / group…'
                }
                className="ui-input pl-8 w-full sm:w-64"
              />
            </div>
          </div>

          {/* Secondary Filter Bar: Group Pills + Hide Non-Scheduling Toggle + Reset Custom Order */}
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              {allGroups.length > 0 && (
                <>
                  <button
                    type="button"
                    onClick={() => setGroupFilter('all')}
                    className={cn(
                      'rounded-full px-2.5 py-0.5 text-[11px] font-medium border transition-colors cursor-pointer',
                      groupFilter === 'all'
                        ? 'bg-surface-2 text-fg border-[var(--accent)] font-semibold'
                        : 'bg-surface-1 text-fg-muted border-line-faint hover:text-fg',
                    )}
                  >
                    {zh ? '全部分组' : 'All groups'}
                  </button>
                  {allGroups.map((g) => {
                    const active = groupFilter === g;
                    return (
                      <button
                        key={g}
                        type="button"
                        onClick={() => setGroupFilter(active ? 'all' : g)}
                        className={cn(
                          'rounded-full px-2.5 py-0.5 text-[11px] ch-num font-medium border transition-colors cursor-pointer',
                          active
                            ? 'bg-surface-2 text-fg border-[var(--accent)] font-semibold'
                            : 'bg-surface-1 text-fg-muted border-line-faint hover:text-fg',
                        )}
                      >
                        #{g}
                      </button>
                    );
                  })}
                </>
              )}
            </div>

            <div className="flex flex-wrap items-center gap-2 shrink-0 ml-auto">
              {hasEffectiveCustomOrder && (
                <button
                  type="button"
                  onClick={handleResetCustomOrder}
                  className="inline-flex items-center gap-1 rounded-full px-2.5 py-1 text-[11px] font-medium border border-line-faint bg-surface-1 text-fg-muted hover:text-fg hover:bg-surface-2 hover:border-line-strong transition-colors cursor-pointer"
                  title={zh ? '清除手动拖动排序，恢复默认顺序' : 'Clear custom drag order'}
                >
                  <RotateCcw className="w-3 h-3" />
                  <span>{zh ? '恢复默认顺序' : 'Reset order'}</span>
                </button>
              )}

              <button
                type="button"
                aria-pressed={hideNonScheduling}
                onClick={() => handleToggleHideNonScheduling(!hideNonScheduling)}
                className={cn(
                  'inline-flex items-center gap-1.5 rounded-full px-3 py-1 text-[11.5px] font-medium border transition-all cursor-pointer whitespace-nowrap',
                  hideNonScheduling
                    ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-transparent font-semibold shadow-[var(--shadow-control)]'
                    : 'bg-surface-2 text-fg-secondary border-line-faint hover:text-fg hover:border-line-strong shadow-[var(--shadow-control)]',
                )}
                title={
                  zh
                    ? '仅隐藏已关闭调度的停用账号（已开启调度的账号即使状态异常也保持显示）'
                    : 'Hide disabled accounts only (enabled accounts stay visible even during errors)'
                }
              >
                {hideNonScheduling ? (
                  <Eye className="w-3.5 h-3.5 shrink-0" />
                ) : (
                  <EyeOff className="w-3.5 h-3.5 shrink-0" />
                )}
                <span>
                  {hideNonScheduling
                    ? zh
                      ? '已隐藏非调度账号'
                      : 'Hiding non-scheduling'
                    : zh
                      ? '隐藏非调度账号'
                      : 'Hide non-scheduling'}
                </span>
                {nonSchedulingAccounts.length > 0 && (
                  <span
                    className={cn(
                      'ch-num inline-flex items-center justify-center min-w-[18px] h-[17px] px-1.5 rounded-full text-[10.5px] font-semibold',
                      !hideNonScheduling && 'bg-surface-1 text-fg-muted',
                    )}
                    style={
                      hideNonScheduling
                        ? {
                            backgroundColor:
                              'color-mix(in srgb, var(--accent-fg) 15%, transparent)',
                            color: 'var(--accent-fg)',
                          }
                        : undefined
                    }
                  >
                    {nonSchedulingAccounts.length}
                  </span>
                )}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Airy account cards — draggable to reorder, non-scheduling always pinned at bottom */}
      {visibleAccountCount === 0 ? (
        <LayeredCard padding="none" staggerIndex={1}>
          {activeTabAccounts.length === 0 ? (
            <EmptyState
              icon={<ShieldCheck />}
              title={zh ? '还没有接入算力节点，先添加第一个吧' : 'No compute nodes yet — add your first one'}
                description={
                  zh
                    ? '支持 Google Colab OAuth 与 AutoDL / 云租机 / 闲鱼 SSH 多卡机器一键接入。'
                    : 'Connect Google Colab via OAuth or any SSH GPU machine (AutoDL, rented cloud SSH, shared rigs, or lab servers).'
                }
                action={
                  <div className="flex flex-wrap items-center justify-center gap-2">
                    <ActionButton
                      variant="primary"
                      icon={<Plus />}
                      onClick={() => setOauthWizardOpen(true)}
                    >
                      {zh ? '添加 Colab 账号' : 'Add Colab Account'}
                    </ActionButton>
                    <ActionButton
                      variant="secondary"
                      icon={<Server />}
                      onClick={() => setSshModalOpen(true)}
                    >
                      {zh ? '接入 SSH 显卡机器' : 'Add SSH GPU Machine'}
                    </ActionButton>
                  </div>
                }
              />
          ) : hiddenNonSchedulingCount > 0 ? (
            <EmptyState
              icon={<EyeOff />}
              title={zh ? '当前筛选下没有已开启调度的账号' : 'No enabled scheduling nodes here'}
              description={
                zh
                  ? `已隐藏 ${hiddenNonSchedulingCount} 个已关闭调度的停用账号，可点击下方按钮展开查看。`
                  : `${hiddenNonSchedulingCount} disabled account(s) are currently hidden.`
              }
              action={
                <ActionButton
                  variant="primary"
                  icon={<Eye />}
                  onClick={() => handleToggleHideNonScheduling(false)}
                >
                  {zh
                    ? `显示这 ${hiddenNonSchedulingCount} 个非调度账号`
                    : `Show ${hiddenNonSchedulingCount} hidden account(s)`}
                </ActionButton>
              }
            />
          ) : (
            <EmptyState
              icon={<SearchX />}
              title={zh ? '没有找到匹配的算力节点' : 'No matching compute nodes'}
              description={
                zh ? '换一个平台或分组筛选，或清空搜索关键字试试。' : 'Try another provider, group, or clear the search.'
              }
              action={
                <ActionButton
                  variant="secondary"
                  onClick={() => {
                    setProviderFilter('all');
                    setGroupFilter('all');
                    setSearch('');
                  }}
                >
                  {zh ? '重置筛选' : 'Reset filters'}
                </ActionButton>
              }
            />
          )}
        </LayeredCard>
      ) : (
        (() => {
          const renderAccountCard = (
            acct: Account,
            index: number,
            group: 'scheduling' | 'nonScheduling',
            groupList: Account[],
          ) => {
            const prov = getAccountProvider(acct);
            const isSSH = prov === 'ssh';
            const bridgeConn = bridgeConnectionsByAccount.get(acct.id);
            const quota = computeQuota(acct);
            const sshSlots = isSSH ? getSSHSlotCounts(acct) : null;
            const sshState = isSSH ? getSSHNodeDisplayState(acct, zh) : null;
            const sshExpiry = isSSH
              ? getSSHRentalExpiryStatus(acct.provider_meta?.rental_expires_at, zh)
              : null;

            const ringValue = isSSH && sshState ? sshState.ringPct : quota.ringValue;
            const ringLabel = isSSH && sshState ? sshState.ringLabel : undefined;
            const ringTone: QuotaRingTone =
              isSSH && sshState ? sshState.ringTone : quota.ringTone;

            const rowBusy = busyId === acct.id;
            const live = acct.live_burn_rate_cu_hr > 0 || acct.active_assignments > 0;
            const proxyLabel = acct.proxy ? acct.proxy.region || acct.proxy.name : '';
            const primaryTitle = getAccountPrimaryTitle(acct, displayEmail);
            const sshHourlyRate = isSSH
              ? formatHourlyRate(acct.provider_meta?.cost_usd_per_hr, acct.provider_meta?.currency, zh)
              : '';

            const canDrag = !rowBusy && groupList.length > 1;
            const isBeingDragged = draggingId === acct.id;
            const showDropBefore =
              draggingGroup === group &&
              draggingId !== null &&
              draggingId !== acct.id &&
              dropIndicator?.group === group &&
              dropIndicator?.targetId === acct.id &&
              dropIndicator.position === 'before';
            const showDropAfter =
              draggingGroup === group &&
              draggingId !== null &&
              draggingId !== acct.id &&
              dropIndicator?.group === group &&
              dropIndicator?.targetId === acct.id &&
              dropIndicator.position === 'after';

            const handleKeyboardStep = (dir: -1 | 1) => {
              const targetIdx = index + dir;
              if (targetIdx < 0 || targetIdx >= groupList.length) return;
              const targetAcct = groupList[targetIdx];
              if (!targetAcct) return;
              commitReorderInGroup(group, acct.id, targetAcct.id, dir < 0 ? 'before' : 'after');
            };

            return (
              <div key={acct.id} className="relative">
                {showDropBefore && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute -top-[7px] inset-x-3 z-20 flex items-center"
                  >
                    <span
                      className="w-2 h-2 rounded-full shrink-0"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                    <span
                      className="h-[2.5px] flex-1 rounded-full"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                    <span
                      className="w-2 h-2 rounded-full shrink-0"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                  </div>
                )}

                <LayeredCard
                  interactive
                  padding="sm"
                  staggerIndex={Math.min(index + 1, 8)}
                  draggable={canDrag}
                  onPointerDownCapture={(e) => {
                    const targetEl = e.target instanceof Element ? e.target : null;
                    pointerDownBlockedDragRef.current = Boolean(
                      targetEl &&
                        !targetEl.closest('[data-drag-handle="true"]') &&
                        targetEl.closest('button, a, input, select, textarea, [role="switch"]'),
                    );
                  }}
                  onDragStart={(e) => {
                    if (!canDrag || pointerDownBlockedDragRef.current) {
                      e.preventDefault();
                      pointerDownBlockedDragRef.current = false;
                      return;
                    }
                    const targetEl = e.target instanceof Element ? e.target : null;
                    if (
                      targetEl &&
                      !targetEl.closest('[data-drag-handle="true"]') &&
                      targetEl.closest('button, a, input, select, textarea, [role="switch"]')
                    ) {
                      e.preventDefault();
                      return;
                    }
                    e.dataTransfer.effectAllowed = 'move';
                    e.dataTransfer.setData('text/plain', acct.id);
                    setDraggingId(acct.id);
                    setDraggingGroup(group);
                  }}
                  onDragOver={(e) => {
                    if (!draggingId) return;
                    if (draggingGroup !== group) {
                      if (dropIndicator !== null) setDropIndicator(null);
                      return;
                    }
                    e.preventDefault();
                    e.dataTransfer.dropEffect = 'move';
                    if (draggingId === acct.id) {
                      if (dropIndicator !== null) setDropIndicator(null);
                      return;
                    }
                    const rect = e.currentTarget.getBoundingClientRect();
                    const pos: 'before' | 'after' =
                      e.clientY < rect.top + rect.height / 2 ? 'before' : 'after';
                    if (
                      dropIndicator?.group !== group ||
                      dropIndicator?.targetId !== acct.id ||
                      dropIndicator.position !== pos
                    ) {
                      setDropIndicator({ group, targetId: acct.id, position: pos });
                    }
                  }}
                  onDrop={(e) => {
                    e.preventDefault();
                    e.stopPropagation();
                    if (draggingGroup !== group) {
                      markDragEnded();
                      return;
                    }
                    const sourceId = draggingId || e.dataTransfer.getData('text/plain');
                    const rect = e.currentTarget.getBoundingClientRect();
                    const pos: 'before' | 'after' =
                      dropIndicator?.group === group && dropIndicator?.targetId === acct.id
                        ? dropIndicator.position
                        : e.clientY < rect.top + rect.height / 2
                          ? 'before'
                          : 'after';
                    if (sourceId && sourceId !== acct.id) {
                      commitReorderInGroup(group, sourceId, acct.id, pos);
                    }
                    markDragEnded();
                  }}
                  onDragEnd={markDragEnded}
                  className={cn(
                    'rounded-[20px] transition-all',
                    isBeingDragged && 'opacity-45 scale-[0.992] border-dashed border-[var(--sky)]',
                    group === 'nonScheduling' && !isBeingDragged && 'bg-surface-1/75',
                  )}
                  aria-label={
                    zh ? `查看节点 ${primaryTitle}` : `Inspect ${primaryTitle}`
                  }
                  onClick={() => {
                    if (justDraggedRef.current) return;
                    setFocusQuotaSection(false);
                    setFocusWipeSection(false);
                    setSelectedAccountId(acct.id);
                  }}
                >
                  <div className="flex flex-col lg:flex-row lg:items-center justify-between gap-x-6 gap-y-4">
                    {/* Leading Drag Grip + CircularQuotaRing(38) + Identity & status */}
                    <div
                      className={cn(
                        'min-w-0 flex-1 flex items-center gap-3',
                        !acct.enabled && 'opacity-65',
                      )}
                    >
                      {canDrag && (
                        <span
                          data-drag-handle="true"
                          role="button"
                          tabIndex={0}
                          aria-label={
                            zh
                              ? `拖动调整 ${primaryTitle} 的显示顺序（也可用方向键 ↑↓ 移动）`
                              : `Drag to reorder ${primaryTitle} (or use Arrow Up/Down)`
                          }
                          title={
                            zh
                              ? '按住拖动调整顺序（聚焦后也可用 ↑ ↓ 微调）'
                              : 'Drag to reorder (or press ↑ / ↓ when focused)'
                          }
                          onClick={(e) => e.stopPropagation()}
                          onKeyDown={(e) => {
                            if (e.key === 'ArrowUp') {
                              e.preventDefault();
                              e.stopPropagation();
                              handleKeyboardStep(-1);
                            } else if (e.key === 'ArrowDown') {
                              e.preventDefault();
                              e.stopPropagation();
                              handleKeyboardStep(1);
                            }
                          }}
                          className="-ml-1 flex items-center justify-center w-6 h-8 rounded-lg text-fg-muted/55 hover:text-fg hover:bg-surface-1 cursor-grab active:cursor-grabbing shrink-0 transition-colors"
                        >
                          <GripVertical className="w-4 h-4" />
                        </span>
                      )}

                      <CircularQuotaRing
                        value={ringValue}
                        size={38}
                        strokeWidth={3.3}
                        tone={ringTone}
                        label={ringLabel}
                      />

                      <div className="min-w-0 flex-1 space-y-1.5">
                        <div className="flex flex-wrap items-center gap-x-2 gap-y-1.5">
                          <span className="ch-num text-[14px] font-bold text-fg truncate max-w-full">
                            {prov === 'colab' ? displayEmail(acct.email) : primaryTitle}
                          </span>
                          <PlatformProviderBadge account={acct} />
                          {prov === 'colab' && (
                            <SubscriptionTierBadge tier={acct.subscription_tier} />
                          )}
                          <AccountHealthBadge health={acct.health} />
                          {prov === 'colab' && bridgeStatus?.enabled && (
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                scrollToBrowserBridge();
                              }}
                              className="inline-flex items-center rounded-full bg-transparent border-0 p-0 cursor-pointer"
                              title={
                                bridgeConn
                                  ? zh
                                    ? '真实浏览器抢卡通道在线，点击查看 Browser Bridge 状态'
                                    : 'Real-browser grab channel online — click to view Browser Bridge status'
                                  : zh
                                    ? '真实浏览器抢卡通道离线（自动回退 OAuth），点击查看连接引导'
                                    : 'Real-browser channel offline (OAuth fallback) — click for connection guide'
                              }
                            >
                              <StatusPill
                                tone={
                                  bridgeConn ? (bridgeConn.busy ? 'amber' : 'emerald') : 'neutral'
                                }
                                size="xs"
                                dot={Boolean(bridgeConn)}
                                icon={<Monitor />}
                              >
                                {bridgeConn
                                  ? bridgeConn.busy
                                    ? zh
                                      ? '浏览器抢卡中'
                                      : 'Browser busy'
                                    : zh
                                      ? '浏览器通道在线'
                                      : 'Browser online'
                                  : zh
                                    ? '浏览器通道离线'
                                    : 'Browser offline'}
                              </StatusPill>
                            </button>
                          )}
                          {prov === 'colab' && (acct.enabled || acct.public_api_supported) && (
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                scrollToPublicAPIV2(acct.id);
                              }}
                              className="inline-flex items-center rounded-full bg-transparent border-0 p-0 cursor-pointer"
                              title={
                                acct.public_api_supported
                                  ? zh
                                    ? `已启用推荐的 VS Code v2 新协议（配额项目：${acct.quota_project || '已绑定'}），抢卡自动优先使用`
                                    : `Recommended VS Code v2 protocol active (${acct.quota_project || 'bound'})`
                                  : zh
                                    ? '当前仍走旧隧道协议（易 30s 503 且 Google 将逐步下线），强烈建议点击升级到官方 VS Code v2 新协议'
                                    : 'Still on legacy tunnel — click to upgrade to the recommended VS Code v2 protocol'
                              }
                            >
                              <StatusPill
                                tone={acct.public_api_supported ? 'emerald' : 'amber'}
                                size="xs"
                                dot={acct.public_api_supported}
                                icon={<Cloud />}
                              >
                                {acct.public_api_supported
                                  ? zh
                                    ? 'v2 新协议'
                                    : 'v2 protocol'
                                  : zh
                                    ? '建议升级 v2'
                                    : 'Upgrade to v2'}
                              </StatusPill>
                            </button>
                          )}

                          {/* SSH Multi-GPU / CPU-Only Pill + Auth Mode + CUDA + Low Disk + Rental Expiry */}
                          {isSSH && sshState && (
                            <StatusPill
                              tone={sshState.tone}
                              size="xs"
                              mono
                              icon={<Cpu />}
                              title={sshState.healthReason || undefined}
                            >
                              {formatSSHGpuSummaryPill(acct, zh)}
                            </StatusPill>
                          )}
                          {isSSH && (
                            <StatusPill
                              tone="neutral"
                              size="xs"
                              mono
                              icon={acct.provider_meta?.ssh_auth_mode === 'password' ? <Lock /> : <KeyRound />}
                            >
                              {formatSSHAuthBadge(acct.provider_meta, zh)}
                            </StatusPill>
                          )}
                          {isSSH && acct.provider_meta?.cuda_version && (
                            <StatusPill tone="sky" size="xs" mono>
                              CUDA {acct.provider_meta.cuda_version}
                            </StatusPill>
                          )}
                          {isSSH &&
                            acct.provider_meta?.disk_free_gb != null &&
                            acct.provider_meta.disk_free_gb > 0 &&
                            acct.provider_meta.disk_free_gb < 15 && (
                              <StatusPill tone="coral" size="xs" mono icon={<HardDrive />}>
                                {zh
                                  ? `磁盘紧张 ${formatGBCompact(acct.provider_meta.disk_free_gb)}`
                                  : `Low disk ${formatGBCompact(acct.provider_meta.disk_free_gb)}`}
                              </StatusPill>
                            )}
                          {isSSH && sshExpiry?.hasExpiry && (
                            <StatusPill
                              tone={
                                sshExpiry.urgent
                                  ? 'coral'
                                  : sshExpiry.warning
                                    ? 'amber'
                                    : 'neutral'
                              }
                              size="xs"
                              mono
                              icon={<Clock />}
                            >
                              {sshExpiry.badgeText}
                            </StatusPill>
                          )}

                          {/* Colab Expiring CU */}
                          {prov === 'colab' && acct.expiring_soon_cu > 0 && (
                            <StatusPill tone="coral" size="xs" mono>
                              {zh
                                ? `临期 ${formatCU(acct.expiring_soon_cu, 0)} CU`
                                : `${formatCU(acct.expiring_soon_cu, 0)} CU exp`}
                            </StatusPill>
                          )}
                          {!acct.enabled && (
                            <StatusPill tone="neutral" size="xs">
                              {zh ? '已停用' : 'Disabled'}
                            </StatusPill>
                          )}
                        </div>

                        <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[11.5px] text-fg-muted">
                          {prov === 'colab' && acct.alias && (
                            <span className="font-medium text-fg-secondary">{acct.alias}</span>
                          )}
                          {isSSH && acct.provider_meta?.ssh_host && (
                            <span className="ch-num font-medium text-fg-secondary">
                              {`${acct.provider_meta.ssh_user || 'root'}@${acct.provider_meta.ssh_host}:${acct.provider_meta.ssh_port || 22}`}
                            </span>
                          )}
                          {(acct.groups || []).map((g) => (
                            <span key={g} className="ch-num">
                              #{g}
                            </span>
                          ))}
                          <StatusPill
                            tone="neutral"
                            size="xs"
                            icon={<Wifi />}
                            title={
                              acct.proxy
                                ? zh
                                  ? '已绑定独立代理，点开卡片可查看完整地址'
                                  : 'Pinned to a dedicated proxy — open the card for the full address'
                                : zh
                                  ? '本机直接联网，未绑定代理'
                                  : 'Direct connection, no proxy bound'
                            }
                          >
                            {acct.proxy ? proxyLabel : zh ? '直连' : 'Direct'}
                          </StatusPill>
                        </div>
                        {acct.health_reason && (isAccountHealthCritical(acct.health) || (isSSH && sshState && !sshState.schedulable)) && (
                          <div className="flex flex-wrap items-center gap-2 text-[11px] text-[var(--coral-text)]">
                            <span className="truncate max-w-[440px]" title={acct.health_reason}>
                              {acct.health_reason}
                            </span>
                            {isSSH && sshState?.isHostKeyMismatch && (
                              <button
                                type="button"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  setEditingSshAccount(acct);
                                  setSshModalOpen(true);
                                }}
                                className="inline-flex items-center gap-1 font-semibold underline underline-offset-2 cursor-pointer bg-transparent border-0 p-0 text-[var(--amber-text)] hover:opacity-85 shrink-0"
                              >
                                {zh ? '编辑并信任新指纹' : 'Edit & Trust New FP'}
                              </button>
                            )}
                          </div>
                        )}
                      </div>
                    </div>

                    {/* Middle Telemetry Column (Provider-Aware!) */}
                    <div
                      className={cn(
                        'w-full sm:w-[320px] lg:shrink-0 space-y-2',
                        !acct.enabled && 'opacity-65',
                      )}
                    >
                      {isSSH && sshSlots && sshState ? (
                        <>
                          <div className="flex items-center justify-between gap-2">
                            <span className="ch-num text-[14px] leading-5 font-bold text-fg">
                              {sshState.kind === 'cpu_only'
                                ? zh
                                  ? '纯 CPU 节点 (0 GPU)'
                                  : 'CPU-Only Node (0 GPUs)'
                                : zh
                                  ? `${sshState.freeSlots} / ${sshSlots.total} 张显卡空闲`
                                  : `${sshState.freeSlots} / ${sshSlots.total} GPUs Free`}
                              <span className="ml-1.5 text-[11px] font-semibold text-fg-muted">
                                · {sshState.barPct}%
                              </span>
                            </span>
                            {sshHourlyRate ? (
                              <StatusPill tone="neutral" size="xs" mono>
                                {sshHourlyRate}
                              </StatusPill>
                            ) : (
                              <StatusPill tone="emerald" size="xs" mono>
                                {zh ? '自有 / 包月' : 'Dedicated'}
                              </StatusPill>
                            )}
                          </div>

                          <SegmentedQuotaBar
                            value={sshState.barPct}
                            segments={Math.max(8, Math.min(18, sshSlots.total > 0 ? sshSlots.total * 2 : 16))}
                            tone={sshState.barTone}
                          />

                          <div className="ch-num text-[11px] text-fg-muted flex flex-wrap items-center justify-between gap-x-2.5 gap-y-0.5">
                            <span className="truncate">
                              {formatSSHHostSpecsCompact(acct.provider_meta, zh) ||
                                (zh
                                  ? `${sshSlots.busy} 张占用 · 工作区 ${acct.provider_meta?.ssh_work_dir || '~/.colabhive_work'}`
                                  : `${sshSlots.busy} busy · workdir ${acct.provider_meta?.ssh_work_dir || '~/.colabhive_work'}`)}
                            </span>
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                setFocusQuotaSection(false);
                                setFocusWipeSection(true);
                                setSelectedAccountId(acct.id);
                              }}
                              className="inline-flex items-center gap-1 text-[11px] font-semibold text-fg-secondary hover:text-fg underline decoration-dotted underline-offset-2 cursor-pointer bg-transparent border-0 p-0 shrink-0"
                            >
                              <Eraser className="w-3 h-3" />
                              <span>{zh ? '退租清理' : 'Pre-Checkout Wipe'}</span>
                            </button>
                          </div>
                        </>
                      ) : (
                        <>
                          <div className="flex items-center justify-between gap-2">
                            {quota.isColabFreeOnly ? (
                              <>
                                <span className="ch-num text-[14px] leading-5 font-bold text-fg">
                                  {zh ? 'Colab 免费动态窗口' : 'Colab Free Window'}
                                  <span className="ml-1.5 text-[11px] font-semibold text-fg-muted">
                                    · {Math.round(quota.ringValue)}%
                                  </span>
                                </span>
                                <StatusPill tone="sky" size="xs" mono>
                                  T4 16GB · $0
                                </StatusPill>
                              </>
                            ) : (
                              <>
                                <span className="ch-num text-[14.5px] leading-5 font-bold text-fg">
                                  <AnimatedNumber
                                    value={acct.is_contributor ? quota.schedulableCu : acct.paid_cu_balance}
                                    format={fmtCU}
                                  />
                                  <span className="mx-1 text-[12px] font-medium text-fg-muted">/</span>
                                  <span className="text-[13px] font-semibold text-fg-secondary">
                                    {fmtSmartCU(quota.cycleTotalCu)} CU
                                  </span>
                                  <span className="ml-1.5 text-[11px] font-semibold text-fg-muted">
                                    · {Math.round(quota.ringValue)}%
                                  </span>
                                </span>
                                <StatusPill
                                  tone={acct.expiring_soon_cu > 0 ? 'coral' : live ? 'accent' : 'emerald'}
                                  size="xs"
                                  mono
                                  title={
                                    zh
                                      ? '这个账号可自由支配的额度，大约能跑这么久的 G4 显卡'
                                      : 'Roughly how long this account’s ready-to-use quota runs a G4'
                                  }
                                >
                                  ≈ <AnimatedNumber value={quota.g4Hours} format={fmtHours} /> G4
                                </StatusPill>
                              </>
                            )}
                          </div>

                          <SegmentedQuotaBar
                            value={quota.barValue}
                            segments={18}
                            tone={quota.barTone}
                          />

                          <div className="ch-num text-[11px] text-fg-muted flex flex-wrap items-center justify-between gap-x-2.5 gap-y-0.5">
                            <span className="inline-flex flex-wrap items-center gap-x-2.5 gap-y-0.5">
                              <span className={cn(acct.active_assignments > 0 && 'font-medium text-fg-secondary')}>
                                {`${acct.active_assignments}/${acct.max_concurrent_vms} ${zh ? '台运行' : 'running'}`}
                                {acct.custom_max_concurrent_vms ? (
                                  <span className="ml-1 text-[10px] text-fg-muted">
                                    ({zh ? '手动' : 'custom'})
                                  </span>
                                ) : null}
                              </span>
                              {acct.is_contributor ? (
                                <span className="text-fg-secondary">
                                  {zh
                                    ? `保底 ${formatCU(quota.reserveCu, 0)} CU`
                                    : `${formatCU(quota.reserveCu, 0)} CU reserve`}
                                </span>
                              ) : quota.reserveCu > 0 ? (
                                <span className="text-[var(--sky-text)]">
                                  {zh ? '保底自留' : 'Reserved'} {formatCU(quota.reserveCu, 0)} CU
                                </span>
                              ) : (
                                <span>{zh ? '全部可自由支配' : 'All ready'}</span>
                              )}
                              {acct.live_burn_rate_cu_hr > 0 && (
                                <span className="inline-flex items-center gap-1 font-semibold text-[var(--coral-text)]">
                                  <Flame className="w-3 h-3" />
                                  {formatCU(acct.live_burn_rate_cu_hr)} CU/h
                                </span>
                              )}
                            </span>

                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                setFocusWipeSection(false);
                                setFocusQuotaSection(true);
                                setSelectedAccountId(acct.id);
                              }}
                              className="inline-flex items-center gap-1 text-[11px] font-semibold text-fg-secondary hover:text-fg underline decoration-dotted underline-offset-2 cursor-pointer bg-transparent border-0 p-0 shrink-0"
                            >
                              <Settings2 className="w-3 h-3" />
                              <span>{zh ? '额度与并发' : 'Quota & Slots'}</span>
                            </button>
                          </div>
                        </>
                      )}
                    </div>

                    {/* GPU availability dots (SSH shows live #0..#7 slot pills; Colab/Cloud shows tier dots) */}
                    <div
                      className={cn(
                        'flex flex-wrap items-center gap-x-2 gap-y-1 lg:w-[144px] lg:shrink-0',
                        !acct.enabled && 'opacity-65',
                      )}
                    >
                      {isSSH && sshSlots && sshSlots.slots.length > 0 ? (
                        sshSlots.slots.slice(0, 8).map((slot) => (
                          <span
                            key={slot.index}
                            title={`GPU #${slot.index}: ${slot.name} · ${(slot.vram_used_mb / 1024).toFixed(1)}/${Math.round(slot.vram_total_mb / 1024)}GB · ${slot.idle ? (zh ? '空闲' : 'Idle') : zh ? '占用中' : 'Busy'}`}
                            className="inline-flex items-center gap-1 text-[10.5px] ch-num text-fg-secondary"
                          >
                            <span
                              className="w-1.5 h-1.5 rounded-full shrink-0"
                              style={{
                                backgroundColor: slot.idle ? 'var(--emerald)' : 'var(--amber)',
                              }}
                            />
                            #{slot.index}
                          </span>
                        ))
                      ) : (
                        LIST_GPU_ORDER.map((g) => {
                          const status = resolveGpuStatus(acct, g);
                          const ent = acct.gpu_entitlements?.[g];
                          return (
                            <span
                              key={g}
                              title={gpuDotTitle(g, status, ent?.reason, zh)}
                              className={cn(
                                'inline-flex items-center gap-1.5 text-[11px] ch-num text-fg-secondary',
                                status === 'INELIGIBLE' && 'opacity-55',
                              )}
                            >
                              <span
                                className="w-1.5 h-1.5 rounded-full shrink-0"
                                style={{ backgroundColor: gpuDotColor(status) }}
                              />
                              {g}
                            </span>
                          );
                        })
                      )}
                    </div>

                    {/* Trailing quick controls (including direct 2-click Quick-Delete Trash icon!) */}
                    <div
                      className="flex items-center gap-1.5 shrink-0"
                      onClick={(e) => e.stopPropagation()}
                      onKeyDown={(e) => e.stopPropagation()}
                    >
                      <ActionButton
                        variant="secondary"
                        size="xs"
                        icon={<Activity />}
                        onClick={() => openAccountDiagnostic(acct)}
                        title={
                          zh
                            ? '连通自检：验证网络连通、凭证有效性与实时显卡/余额状态'
                            : 'Run 1-click connectivity, auth & live hardware/balance diagnostic'
                        }
                      >
                        {zh ? '自检' : 'Test'}
                      </ActionButton>
                      <IconButton
                        label={zh ? '刷新状态' : 'Refresh status'}
                        disabled={rowBusy}
                        onClick={() => handleRefreshOne(acct.id)}
                      >
                        <RefreshCw className={cn('w-3.5 h-3.5', rowBusy && 'animate-spin')} />
                      </IconButton>
                      <IconButton
                        label={zh ? '快速移除此节点' : 'Remove this node'}
                        disabled={rowBusy}
                        onClick={() => requestDeleteAccount(acct)}
                        className="text-fg-muted hover:text-[var(--coral-text)] hover:bg-[var(--coral-soft)]"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </IconButton>
                      <Switch
                        checked={acct.enabled}
                        onChange={() => handleToggleEnabled(acct)}
                        disabled={rowBusy}
                        label={
                          acct.enabled
                            ? zh
                              ? '暂停使用这个节点'
                              : 'Pause this node'
                            : zh
                              ? '恢复使用这个节点'
                              : 'Resume this node'
                        }
                      />
                      <ChevronRight className="w-4 h-4 text-fg-muted" aria-hidden="true" />
                    </div>
                  </div>
                </LayeredCard>

                {showDropAfter && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute -bottom-[7px] inset-x-3 z-20 flex items-center"
                  >
                    <span
                      className="w-2 h-2 rounded-full shrink-0"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                    <span
                      className="h-[2.5px] flex-1 rounded-full"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                    <span
                      className="w-2 h-2 rounded-full shrink-0"
                      style={{ backgroundColor: 'var(--sky)' }}
                    />
                  </div>
                )}
              </div>
            );
          };

          const makePartitionDnDHandlers = (partition: 'scheduling' | 'nonScheduling') => ({
            onDragOver: (e: React.DragEvent<HTMLDivElement>) => {
              if (!draggingId) return;
              if (draggingGroup !== partition) {
                if (dropIndicator !== null) setDropIndicator(null);
                return;
              }
              e.preventDefault();
              e.dataTransfer.dropEffect = 'move';
            },
            onDragLeave: (e: React.DragEvent<HTMLDivElement>) => {
              if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
                setDropIndicator((prev) => (prev?.group === partition ? null : prev));
              }
            },
            onDrop: (e: React.DragEvent<HTMLDivElement>) => {
              e.preventDefault();
              if (
                draggingId &&
                draggingGroup === partition &&
                dropIndicator &&
                dropIndicator.group === partition &&
                dropIndicator.targetId !== draggingId
              ) {
                commitReorderInGroup(
                  partition,
                  draggingId,
                  dropIndicator.targetId,
                  dropIndicator.position,
                );
              }
              markDragEnded();
            },
          });

          return (
            <div className="space-y-3">
              {/* Scheduling-active accounts (always displayed first, draggable in custom order) */}
              {schedulingAccounts.length > 0 && (
                <div className="space-y-3" {...makePartitionDnDHandlers('scheduling')}>
                  {schedulingAccounts.map((acct, index) =>
                    renderAccountCard(acct, index, 'scheduling', schedulingAccounts),
                  )}
                </div>
              )}

              {/* Bottom partition for paused / cancelled / non-scheduling accounts */}
              {!hideNonScheduling && visibleNonSchedulingAccounts.length > 0 && (
                <>
                  <div
                    className="pt-2 pb-0.5 flex items-center gap-3"
                    onDragOver={() => {
                      if (dropIndicator !== null) setDropIndicator(null);
                    }}
                  >
                    <div className="h-px flex-1 bg-line-faint" />
                    <div className="inline-flex items-center gap-2 text-[11.5px] font-medium text-fg-muted">
                      <PauseCircle className="w-3.5 h-3.5 shrink-0" />
                      <span>
                        {zh
                          ? `非调度中 / 已取消调度（${visibleNonSchedulingAccounts.length}）`
                          : `Not Scheduling / Paused (${visibleNonSchedulingAccounts.length})`}
                      </span>
                      <button
                        type="button"
                        onClick={() => handleToggleHideNonScheduling(true)}
                        className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium border border-line-faint bg-surface-1 hover:bg-surface-2 hover:border-line-strong text-fg-secondary hover:text-fg transition-colors cursor-pointer"
                      >
                        <EyeOff className="w-3 h-3" />
                        <span>{zh ? '隐藏' : 'Hide'}</span>
                      </button>
                    </div>
                    <div className="h-px flex-1 bg-line-faint" />
                  </div>

                  <div className="space-y-3" {...makePartitionDnDHandlers('nonScheduling')}>
                    {visibleNonSchedulingAccounts.map((acct, index) =>
                      renderAccountCard(
                        acct,
                        index,
                        'nonScheduling',
                        visibleNonSchedulingAccounts,
                      ),
                    )}
                  </div>
                </>
              )}

              {/* Quiet strip at bottom when non-scheduling accounts are hidden */}
              {hiddenNonSchedulingCount > 0 && (
                <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-dashed border-line bg-surface-1/65 px-4 py-2.5 text-[12px] text-fg-muted">
                  <span className="inline-flex items-center gap-2 min-w-0">
                    <EyeOff className="w-3.5 h-3.5 shrink-0" />
                    <span className="truncate">
                      {zh
                        ? `已隐藏 ${hiddenNonSchedulingCount} 个非调度中 / 已取消调度的账号`
                        : `${hiddenNonSchedulingCount} non-scheduling / paused account(s) hidden`}
                    </span>
                  </span>
                  <button
                    type="button"
                    onClick={() => handleToggleHideNonScheduling(false)}
                    className="inline-flex items-center gap-1 px-2.5 py-1 rounded-full text-[11.5px] font-semibold bg-surface-2 border border-line hover:border-line-strong text-fg transition-colors cursor-pointer shrink-0 shadow-[var(--shadow-control)]"
                  >
                    <Eye className="w-3.5 h-3.5" />
                    <span>{zh ? '展开显示' : 'Show all'}</span>
                  </button>
                </div>
              )}
            </div>
          );
        })()
      )}

      {/* Read-only Delete-Only Section for Legacy Unsupported Providers (P1-7) */}
      {legacyAccounts.length > 0 && (
        <LayeredCard padding="md" className="rounded-[20px] border-[var(--amber-border)]">
          <div className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="space-y-0.5">
                <h3 className="text-[13.5px] font-bold text-fg flex items-center gap-2">
                  <AlertCircle className="w-4 h-4 text-[var(--amber-text)] shrink-0" />
                  <span>
                    {zh
                      ? `历史遗留节点（已下线，仅支持清理删除 · ${legacyAccounts.length}）`
                      : `Unsupported Legacy Nodes (Delete Only · ${legacyAccounts.length})`}
                  </span>
                </h3>
                <p className="text-[12px] text-fg-muted">
                  {zh
                    ? '这些节点来自旧版本的已移除平台（如 RunPod / Vast.ai 1-Key），已自动排除出算力统计与调度；如需继续使用这些云主机，请改用「接入 SSH 显卡」。'
                    : 'Imported from retired 1-Key cloud integrations (e.g. RunPod / Vast.ai). Excluded from scheduling and quota totals — remove them here or reconnect via SSH GPU Machine.'}
                </p>
              </div>
            </div>
            <div className="space-y-2">
              {legacyAccounts.map((legacy) => (
                <div
                  key={legacy.id}
                  className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-line-faint bg-surface-2/60 px-3.5 py-2.5"
                >
                  <div className="min-w-0 space-y-0.5">
                    <div className="flex items-center gap-2 min-w-0">
                      <span className="text-[13px] font-semibold text-fg truncate">
                        {legacy.alias || legacy.display_name || displayEmail(legacy.email)}
                      </span>
                      <StatusPill tone="amber" size="xs" mono>
                        {String(legacy.provider || 'legacy')}
                      </StatusPill>
                    </div>
                    <div className="ch-num text-[11.5px] text-fg-muted truncate">
                      {displayEmail(legacy.email)} · ID {legacy.id}
                    </div>
                  </div>
                  <ActionButton
                    variant="danger"
                    size="xs"
                    icon={<Trash2 />}
                    disabled={busyId === legacy.id}
                    onClick={() => requestDeleteAccount(legacy)}
                  >
                    {zh ? '永久移除' : 'Delete'}
                  </ActionButton>
                </div>
              ))}
            </div>
          </div>
        </LayeredCard>
      )}

      {/* Account inspector drawer */}
      {editingAccount && (
        <AccountInspectorDrawer
          key={editingAccount.id}
          account={editingAccount}
          proxies={proxies}
          busy={busyId === editingAccount.id}
          focusQuota={focusQuotaSection}
          focusWipe={focusWipeSection}
          onClose={() => {
            setFocusQuotaSection(false);
            setFocusWipeSection(false);
            setSelectedAccountId(null);
          }}
          onRefresh={() => handleRefreshOne(editingAccount.id)}
          onOpenDiagnostic={() => openAccountDiagnostic(editingAccount)}
          onEditSSH={() => {
            setSelectedAccountId(null);
            setEditingSshAccount(editingAccount);
            setSshModalOpen(true);
          }}
          onToggleEnabled={() => handleToggleEnabled(editingAccount)}
          onDelete={() => requestDeleteAccount(editingAccount)}
          onQuickUpdated={() => onAccountsChanged()}
          onSaved={() => {
            setFocusQuotaSection(false);
            setFocusWipeSection(false);
            setSelectedAccountId(null);
            onAccountsChanged();
          }}
        />
      )}

      {/* Modal A: 4-step headless-safe OAuth2 wizard */}
      {oauthWizardOpen && (
        <OAuthWizardModal
          proxies={proxies}
          onClose={() => setOauthWizardOpen(false)}
          onSuccess={(acct) => {
            onAccountsChanged();
            setBanner({
              kind: 'ok',
              text: zh
                ? '导入成功！点击「立即连通自检」验证登录态与实时额度'
                : 'Account added! Click "Test Now" to verify sign-in & live quota',
              diagAccount: acct,
            });
          }}
          onOpenDiagnostic={(acct) => {
            setOauthWizardOpen(false);
            openAccountDiagnostic(acct);
          }}
        />
      )}

      {/* Modal A2: SSH GPU Machine Connect / Edit & Live Hardware Probe Modal */}
      {(sshModalOpen || editingSshAccount) && (
        <SSHConnectModal
          open
          proxies={proxies}
          editingAccount={editingSshAccount}
          onClose={() => {
            setSshModalOpen(false);
            setEditingSshAccount(null);
          }}
          onConnected={(acct) => {
            const wasEdit = Boolean(editingSshAccount);
            setEditingSshAccount(null);
            setSshModalOpen(false);
            onAccountsChanged();
            setBanner({
              kind: 'ok',
              text: wasEdit
                ? zh
                  ? `SSH 机器配置与凭证已更新：${getAccountPrimaryTitle(acct, displayEmail)}`
                  : `SSH machine updated: ${getAccountPrimaryTitle(acct, displayEmail)}`
                : zh
                  ? `SSH 显卡机器已入池：${getAccountPrimaryTitle(acct, displayEmail)}`
                  : `SSH GPU machine added to pool: ${getAccountPrimaryTitle(acct, displayEmail)}`,
              diagAccount: acct,
            });
          }}
        />
      )}

      {/* Modal A3: Crisp 2-Click In-App Account Delete Confirmation */}
      <DeleteAccountConfirmModal
        account={deleteConfirmAccount}
        deleting={deletingAccount}
        onClose={() => {
          if (!deletingAccount) setDeleteConfirmAccount(null);
        }}
        onConfirm={handleConfirmDeleteAccount}
        onWipeFirst={(acct) => {
          setDeleteConfirmAccount(null);
          setFocusQuotaSection(false);
          setFocusWipeSection(true);
          setSelectedAccountId(acct.id);
        }}
      />

      {/* Modal B: credential transfer hub (`keyringrc`, ADC, `.chvault`) */}
      {transferHubOpen && (
        <CredentialTransferModal
          accounts={accounts}
          proxies={proxies}
          isCloudMode={isCloudMode}
          initialTab={isCloudMode && transferInitialTab === 'scan' ? 'vault' : transferInitialTab}
          initialVaultMode={transferInitialVaultMode}
          onClose={() => setTransferHubOpen(false)}
          onImported={(imported) => {
            onAccountsChanged();
            setBanner({
              kind: 'ok',
              text: zh
                ? '导入成功！点击「立即连通自检」验证登录态与实时额度'
                : 'Import succeeded! Click "Test Now" to verify sign-in & live quota',
              diagAccount: imported[0],
            });
          }}
        />
      )}

      {/* Modal D: System & Environment Self-Test */}
      {selfTestOpen && (
        <SystemSelfTestModal
          onClose={() => setSelfTestOpen(false)}
          onSwitchToScanImport={() => {
            setSelfTestOpen(false);
            setTransferInitialTab('scan');
            setTransferHubOpen(true);
          }}
        />
      )}

      {/* Modal E: Per-Account 4-Step Diagnostic & Live Kernel Smoke Test */}
      {activeDiagAccount && (
        <AccountDiagnosticModal
          key={activeDiagAccount.id}
          account={activeDiagAccount}
          onClose={closeAccountDiagnostic}
          onRefresh={onAccountsChanged}
        />
      )}
    </div>
  );
}

// ============================================================================
// Account detail & edit drawer
// ============================================================================

function AccountInspectorDrawer({
  account,
  proxies,
  busy,
  focusQuota = false,
  focusWipe = false,
  onClose,
  onRefresh,
  onOpenDiagnostic,
  onEditSSH,
  onToggleEnabled,
  onDelete,
  onQuickUpdated,
  onSaved,
}: {
  account: Account;
  proxies: ProxyConfig[];
  busy: boolean;
  focusQuota?: boolean;
  focusWipe?: boolean;
  onClose: () => void;
  onRefresh: () => void;
  onOpenDiagnostic: () => void;
  onEditSSH?: () => void;
  onToggleEnabled: () => void;
  onDelete: () => void;
  onQuickUpdated?: () => void;
  onSaved: () => void;
}) {
  const { locale, t, displayEmail, displayIP, displayProxy } = useI18n();
  const zh = locale === 'zh-CN';
  const prov = getAccountProvider(account);
  const isSSH = prov === 'ssh';
  const isColab = prov === 'colab';
  const reservedLabel = zh ? '为号主保留' : 'Reserved for owner';
  const live = account.live_burn_rate_cu_hr > 0 || account.active_assignments > 0;

  const [subscriptionTier, setSubscriptionTier] = useState<SubscriptionTier>(
    account.subscription_tier,
  );
  const [referenceCycleCu, setReferenceCycleCu] = useState<number>(() =>
    account.reference_cycle_cu > 0
      ? account.reference_cycle_cu
      : defaultCycleCuForTier(account.subscription_tier),
  );
  const [customCycleEdited, setCustomCycleEdited] = useState<boolean>(
    Boolean(account.custom_cycle_cu),
  );
  const [tierDirty, setTierDirty] = useState(false);
  const [cycleDirty, setCycleDirty] = useState(false);
  const [quotaQuickSaved, setQuotaQuickSaved] = useState(false);
  const [quotaSaving, setQuotaSaving] = useState(false);
  const quotaSectionRef = useRef<HTMLDivElement | null>(null);
  const wipeSectionRef = useRef<HTMLDivElement | null>(null);
  const cycleInputRef = useRef<HTMLInputElement | null>(null);

  const [alias, setAlias] = useState(account.alias || '');
  const [groupsCsv, setGroupsCsv] = useState((account.groups || []).join(', '));
  const [proxyId, setProxyId] = useState(account.proxy_id || '');
  const [priority, setPriority] = useState(account.priority || 80);
  const [maxVms, setMaxVms] = useState(
    account.max_concurrent_vms || defaultMaxVmsForTier(account.subscription_tier),
  );
  const [customMaxVmsEdited, setCustomMaxVmsEdited] = useState<boolean>(
    Boolean(account.custom_max_concurrent_vms),
  );
  const [maxVmsDirty, setMaxVmsDirty] = useState<boolean>(false);
  const [minReserve, setMinReserve] = useState(account.guardrails?.min_reserve_cu || 0);
  const [allowPaidBurn, setAllowPaidBurn] = useState(account.guardrails?.allow_paid_cu_burn ?? true);
  const [allowedGpus, setAllowedGpus] = useState<AcceleratorType[]>(
    account.guardrails?.allowed_gpus || [],
  );
  const [notes, setNotes] = useState(account.notes || '');
  const [saving, setSaving] = useState(false);

  // v1.2 SSH editable metadata
  const [sshVendor, setSshVendor] = useState<string>(account.provider_meta?.remote_vendor || '');
  const [sshWorkDir, setSshWorkDir] = useState<string>(
    account.provider_meta?.ssh_work_dir || '~/.colabhive_work',
  );
  const [sshRentalExpiryLocal, setSshRentalExpiryLocal] = useState<string>(() =>
    isoToLocalDatetimeInput(account.provider_meta?.rental_expires_at),
  );
  const [wiping, setWiping] = useState(false);
  const [wipeConfirmArmed, setWipeConfirmArmed] = useState(false);
  const [wipeResult, setWipeResult] = useState<ProviderWipeResult | null>(null);
  const [wipeError, setWipeError] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);

  // Auto-disarm pre-checkout wipe 2-step confirmation after 5s so stale armed clicks never fire unexpectedly (P2-15).
  useEffect(() => {
    if (!wipeConfirmArmed) return;
    const id = window.setTimeout(() => setWipeConfirmArmed(false), 5000);
    return () => window.clearTimeout(id);
  }, [wipeConfirmArmed]);

  const [probe, setProbe] = useState<ProxyProbeResult | null>(null);
  const [probing, setProbing] = useState(false);

  useEffect(() => {
    if (focusWipe) {
      const timer = window.setTimeout(() => {
        wipeSectionRef.current?.scrollIntoView({ behavior: 'smooth', block: 'center' });
      }, 120);
      return () => window.clearTimeout(timer);
    }
    if (!focusQuota) return;
    const timer = window.setTimeout(() => {
      quotaSectionRef.current?.scrollIntoView({ behavior: 'smooth', block: 'center' });
      cycleInputRef.current?.focus();
      cycleInputRef.current?.select();
    }, 120);
    return () => window.clearTimeout(timer);
  }, [focusQuota, focusWipe]);

  const handleWipeWorkspace = async () => {
    if (!wipeConfirmArmed) {
      setWipeConfirmArmed(true);
      return;
    }
    setWiping(true);
    setWipeError(null);
    setWipeResult(null);
    try {
      const res = await api.wipeAccountWorkspace(account.id);
      setWipeResult(res);
      setWipeConfirmArmed(false);
      if (!res.success && res.error) {
        setWipeError(res.error);
      } else {
        onQuickUpdated?.();
      }
    } catch (err) {
      setWipeError(
        err instanceof Error
          ? err.message
          : zh
            ? '远端清理请求失败，请检查网络连接'
            : 'Workspace wipe request failed',
      );
    } finally {
      setWiping(false);
    }
  };

  const effectiveCycleCu = Math.max(
    1,
    Number.isFinite(referenceCycleCu) && referenceCycleCu > 0
      ? referenceCycleCu
      : defaultCycleCuForTier(subscriptionTier),
  );

  const quota = useMemo(
    () =>
      computeQuota({
        ...account,
        subscription_tier: subscriptionTier,
        reference_cycle_cu: effectiveCycleCu,
        guardrails: {
          ...account.guardrails,
          min_reserve_cu: minReserve,
        },
      }),
    [account, subscriptionTier, effectiveCycleCu, minReserve],
  );

  const handleTierChange = (nextTier: SubscriptionTier) => {
    const prevDefault = defaultCycleCuForTier(subscriptionTier);
    setSubscriptionTier(nextTier);
    setTierDirty(true);
    setQuotaQuickSaved(false);
    if (!customCycleEdited || referenceCycleCu === prevDefault) {
      setReferenceCycleCu(defaultCycleCuForTier(nextTier));
    }
    if (!customMaxVmsEdited) {
      setMaxVms(defaultMaxVmsForTier(nextTier));
    }
  };

  const handleQuickSaveQuota = async () => {
    setQuotaSaving(true);
    setQuotaQuickSaved(false);
    setSaveError(null);
    try {
      const clampedMaxVms = Math.min(16, Math.max(1, Math.round(maxVms || defaultMaxVmsForTier(subscriptionTier))));
      await api.updateAccount(account.id, {
        ...(tierDirty ? { subscription_tier: subscriptionTier } : {}),
        ...(cycleDirty || tierDirty ? { reference_cycle_cu: effectiveCycleCu } : {}),
        ...(maxVmsDirty
          ? { max_concurrent_vms: customMaxVmsEdited ? clampedMaxVms : 0 }
          : {}),
      });
      setQuotaQuickSaved(true);
      setTierDirty(false);
      setCycleDirty(false);
      setMaxVmsDirty(false);
      onQuickUpdated?.();
    } catch (err) {
      setSaveError(
        err instanceof Error && err.message
          ? err.message
          : zh
            ? '保存额度配置失败，请检查网络连接后重试'
            : 'Failed to save quota configuration',
      );
    } finally {
      setQuotaSaving(false);
    }
  };

  const handleSave = async () => {
    setSaveError(null);
    let parsedRentalExpiryIso: string | undefined;
    if (isSSH && sshRentalExpiryLocal.trim()) {
      const ts = Date.parse(sshRentalExpiryLocal);
      if (Number.isNaN(ts)) {
        setSaveError(
          zh ? '租期到期时间格式无效，请重新选择' : 'Invalid rental expiry date/time format',
        );
        return;
      }
      parsedRentalExpiryIso = new Date(ts).toISOString();
    }

    setSaving(true);
    try {
      const sshAutoDefault = Math.max(1, account.provider_meta?.gpu_count || 1);
      const clampedMaxVms = Math.min(
        16,
        Math.max(1, Math.round(maxVms || (isColab ? defaultMaxVmsForTier(subscriptionTier) : sshAutoDefault))),
      );
      await api.updateAccount(account.id, {
        alias: alias.trim(),
        notes: notes.trim(),
        groups: splitCsv(groupsCsv),
        proxy_id: proxyId || '',
        priority,
        ...(maxVmsDirty
          ? { max_concurrent_vms: customMaxVmsEdited ? clampedMaxVms : 0 }
          : {}),
        ...(isColab && tierDirty ? { subscription_tier: subscriptionTier } : {}),
        ...(isColab && cycleDirty ? { reference_cycle_cu: effectiveCycleCu } : {}),
        ...(isSSH
          ? {
              provider_meta_patch: {
                remote_vendor: sshVendor.trim(),
                ssh_work_dir: sshWorkDir.trim() || '~/.colabhive_work',
                ...(parsedRentalExpiryIso
                  ? { rental_expires_at: parsedRentalExpiryIso }
                  : { clear_rental_expires_at: true }),
              },
            }
          : {}),
        guardrails: {
          ...account.guardrails,
          min_reserve_cu: minReserve,
          allow_paid_cu_burn: allowPaidBurn,
          allowed_gpus: allowedGpus,
        },
      });
      onSaved();
    } catch (err) {
      setSaveError(
        err instanceof Error && err.message
          ? err.message
          : zh
            ? '保存设置失败，请检查输入项后重试'
            : 'Failed to save settings — please check your inputs and try again',
      );
    } finally {
      setSaving(false);
    }
  };

  const handleTestProxy = async () => {
    const target = proxies.find((p) => p.id === proxyId);
    setProbing(true);
    try {
      const res = await api.testProxy(target ? target.url || target.masked_url : 'direct');
      setProbe(res);
    } catch (err) {
      if (isDemoSiteMode()) {
        setProbe({
          healthy: true,
          exit_ip: target?.exit_ip || '38.142.90.14',
          region: target?.region || 'Verified',
          latency_ms: target?.latency_ms || 54,
          status_code: 200,
          checked_at: new Date().toISOString(),
        });
      } else {
        setProbe({
          healthy: false,
          latency_ms: 0,
          error:
            err instanceof Error && err.message
              ? err.message
              : zh
                ? '代理连通测试失败，请检查代理地址与本地服务状态'
                : 'Proxy connectivity probe failed',
          checked_at: new Date().toISOString(),
        });
      }
    } finally {
      setProbing(false);
    }
  };

  const toggleGpu = (g: AcceleratorType) => {
    setAllowedGpus((prev) => (prev.includes(g) ? prev.filter((x) => x !== g) : [...prev, g]));
  };

  const statusMeta: Record<GPUEntitlementStatus, { tone: SemanticTone; label: string }> = {
    AVAILABLE: { tone: 'emerald', label: zh ? '可用' : 'Available' },
    TIER_RESTRICTED: { tone: 'amber', label: zh ? '套餐受限' : 'Restricted' },
    COOLDOWN: { tone: 'amber', label: zh ? '冷却中' : 'Cooldown' },
    INELIGIBLE: { tone: 'neutral', label: zh ? '不可用' : 'Ineligible' },
    UNKNOWN: { tone: 'neutral', label: zh ? '未验证' : 'Unverified' },
  };

  const sshSlots = isSSH ? getSSHSlotCounts(account) : null;
  const sshExpiry = isSSH
    ? getSSHRentalExpiryStatus(account.provider_meta?.rental_expires_at, zh)
    : null;

  return (
    <SlideOver
      open
      onClose={onClose}
      width="xl"
      icon={isSSH ? <Server /> : <Settings2 />}
      title={
        <span className="ch-num">
          {isColab ? displayEmail(account.email) : getAccountPrimaryTitle(account, displayEmail)}
        </span>
      }
      subtitle={
        <span className="inline-flex flex-wrap items-center gap-1.5 align-middle">
          <PlatformProviderBadge account={account} />
          {isColab && <SubscriptionTierBadge tier={subscriptionTier} />}
          <AccountHealthBadge health={account.health} />
          {isSSH && sshExpiry?.hasExpiry && (
            <StatusPill tone={sshExpiry.urgent ? 'coral' : sshExpiry.warning ? 'amber' : 'neutral'} size="xs" mono>
              {sshExpiry.badgeText}
            </StatusPill>
          )}
          {account.is_contributor && (
            <StatusPill tone="emerald" size="xs">
              {t('pool.contributor_badge')}
            </StatusPill>
          )}
        </span>
      }
      headerActions={
        <div className="flex items-center gap-1.5 mr-1">
          <ActionButton
            variant="secondary"
            size="xs"
            icon={<Activity />}
            onClick={onOpenDiagnostic}
          >
            {zh ? '连通自检' : 'Test'}
          </ActionButton>
          <IconButton label={zh ? '刷新状态' : 'Refresh status'} disabled={busy} onClick={onRefresh}>
            <RefreshCw className={cn('w-3.5 h-3.5', busy && 'animate-spin')} />
          </IconButton>
        </div>
      }
      footer={
        <div className="space-y-2.5">
          {saveError && (
            <div
              role="alert"
              className="rounded-xl border px-3 py-2 text-[12px] flex items-start gap-2"
              style={{
                backgroundColor: 'var(--coral-soft)',
                borderColor: 'var(--coral-border)',
                color: 'var(--coral-text)',
              }}
            >
              <AlertCircle className="w-3.5 h-3.5 shrink-0 mt-0.5" />
              <span className="min-w-0 break-words">{saveError}</span>
            </div>
          )}
          <div className="flex justify-end gap-2">
            <ActionButton variant="ghost" onClick={onClose}>
              {t('common.cancel')}
            </ActionButton>
            <ActionButton variant="primary" loading={saving} onClick={handleSave}>
              {t('common.save')}
            </ActionButton>
          </div>
        </div>
      }
      className="space-y-4"
    >
      {/* Surface health_reason prominently when account has a health alert (P1-8) */}
      {account.health_reason && (
        <div
          className="rounded-xl border px-3.5 py-2.5 text-[12px] flex flex-wrap items-center justify-between gap-2"
          style={{
            backgroundColor: isAccountHealthCritical(account.health) ? 'var(--coral-soft)' : 'var(--amber-soft)',
            borderColor: isAccountHealthCritical(account.health) ? 'var(--coral-border)' : 'var(--amber-border)',
            color: isAccountHealthCritical(account.health) ? 'var(--coral-text)' : 'var(--amber-text)',
          }}
        >
          <div className="flex items-start gap-2 min-w-0 flex-1">
            <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
            <span className="break-words leading-relaxed">{account.health_reason}</span>
          </div>
          {isSSH && /host\s*key|fingerprint|mismatch|tofu/i.test(account.health_reason) && onEditSSH && (
            <ActionButton
              variant="secondary"
              size="xs"
              onClick={() => {
                onClose();
                onEditSSH();
              }}
            >
              {zh ? '编辑并信任新指纹' : 'Edit & Trust New FP'}
            </ActionButton>
          )}
        </div>
      )}

      {/* Provider-Aware Summary Card */}
      {isSSH && sshSlots ? (
        <>
          <InsetWell
            label={zh ? 'SSH 多卡硬件与实时槽位' : 'SSH Multi-GPU Hardware & Live Slots'}
            headerRight={
              <StatusPill tone={sshSlots.free > 0 ? 'emerald' : 'amber'} size="xs" mono>
                {zh ? `${sshSlots.free}/${sshSlots.total} 空闲` : `${sshSlots.free}/${sshSlots.total} free`}
              </StatusPill>
            }
            className="space-y-3.5"
          >
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              {sshSlots.slots.map((slot) => {
                const usedGb = slot.vram_used_mb / 1024;
                const totalGb = Math.max(0.1, slot.vram_total_mb / 1024);
                const pct = Math.min(100, Math.round((usedGb / totalGb) * 100));
                return (
                  <div
                    key={slot.index}
                    className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="ch-num text-[11.5px] font-bold text-fg truncate">
                        GPU #{slot.index} · {shortenGPUModelName(slot.name)}
                      </span>
                      <StatusPill tone={slot.idle ? 'emerald' : 'amber'} size="xs" dot>
                        {slot.idle ? (zh ? '空闲' : 'Idle') : zh ? '占用' : 'Busy'}
                      </StatusPill>
                    </div>
                    <div className="flex items-center justify-between text-[11px] ch-num text-fg-muted">
                      <span>
                        {usedGb.toFixed(1)} / {totalGb.toFixed(0)} GB
                      </span>
                      <span>
                        SM {slot.utilization_pct}%
                        {slot.temp_c > 0 ? ` · ${slot.temp_c}°C` : ''}
                        {slot.power_watts && slot.power_watts > 0 ? ` · ${slot.power_watts}W` : ''}
                      </span>
                    </div>
                    <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                      <div
                        className="h-full rounded-full"
                        style={{
                          width: `${Math.max(2, pct)}%`,
                          backgroundColor: slot.idle ? 'var(--emerald)' : 'var(--amber)',
                        }}
                      />
                    </div>
                  </div>
                );
              })}
            </div>

            {/* Host CPU / RAM / Disk Capacity Breakdown */}
            {(account.provider_meta?.cpu_cores ||
              account.provider_meta?.ram_total_gb ||
              account.provider_meta?.disk_free_gb ||
              (account.provider_meta?.disks && account.provider_meta.disks.length > 0)) && (
              <div className="pt-3 border-t border-line-faint space-y-2.5">
                <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
                  {/* CPU */}
                  <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-0.5">
                    <div className="flex items-center justify-between text-[11px] text-fg-muted">
                      <span className="inline-flex items-center gap-1">
                        <Cpu className="w-3 h-3 text-[var(--sky-text)]" />
                        CPU
                      </span>
                      {account.provider_meta?.arch && (
                        <span className="ch-num">{account.provider_meta.arch}</span>
                      )}
                    </div>
                    <div className="ch-num text-[12.5px] font-bold text-fg">
                      {account.provider_meta?.cpu_cores ? `${account.provider_meta.cpu_cores} vCPU` : '—'}
                      {account.provider_meta?.load_avg_1m != null && account.provider_meta.load_avg_1m > 0 && (
                        <span className="ml-1 text-[10.5px] font-normal text-fg-muted">
                          load {account.provider_meta.load_avg_1m.toFixed(1)}
                        </span>
                      )}
                    </div>
                    {account.provider_meta?.cpu_model && (
                      <div className="text-[10.5px] text-fg-muted truncate" title={account.provider_meta.cpu_model}>
                        {account.provider_meta.cpu_model}
                      </div>
                    )}
                  </div>

                  {/* RAM */}
                  {(() => {
                    const ramTot = account.provider_meta?.ram_total_gb ?? 0;
                    const ramFree = account.provider_meta?.ram_free_gb ?? 0;
                    const ramUsed = account.provider_meta?.ram_used_gb ?? Math.max(0, ramTot - ramFree);
                    const ramPct = ramTot > 0 ? Math.min(100, Math.round((ramUsed / ramTot) * 100)) : 0;
                    return (
                      <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1">
                        <div className="flex items-center justify-between text-[11px] text-fg-muted">
                          <span className="inline-flex items-center gap-1">
                            <MemoryStick className="w-3 h-3 text-[var(--emerald-text)]" />
                            {zh ? '内存' : 'RAM'}
                          </span>
                          {ramTot > 0 && <span className="ch-num">{ramPct}%</span>}
                        </div>
                        <div className="ch-num text-[12.5px] font-bold text-fg">
                          {ramTot > 0 ? `${formatGBCompact(ramFree)} / ${formatGBCompact(ramTot)}` : '—'}
                          {ramTot > 0 && (
                            <span className="ml-1 text-[10.5px] font-normal text-fg-muted">
                              {zh ? '可用' : 'free'}
                            </span>
                          )}
                        </div>
                        <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                          <div
                            className="h-full rounded-full"
                            style={{
                              width: `${Math.max(ramPct > 0 ? 4 : 0, ramPct)}%`,
                              backgroundColor: ramPct > 85 ? 'var(--coral)' : ramPct > 70 ? 'var(--amber)' : 'var(--emerald)',
                            }}
                          />
                        </div>
                      </div>
                    );
                  })()}

                  {/* Disk */}
                  {(() => {
                    const diskTot = account.provider_meta?.disk_total_gb ?? 0;
                    const diskFree = account.provider_meta?.disk_free_gb ?? 0;
                    const diskUsed = account.provider_meta?.disk_used_gb ?? Math.max(0, diskTot - diskFree);
                    const diskPct = diskTot > 0 ? Math.min(100, Math.round((diskUsed / diskTot) * 100)) : 0;
                    return (
                      <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1">
                        <div className="flex items-center justify-between text-[11px] text-fg-muted">
                          <span className="inline-flex items-center gap-1">
                            <HardDrive className="w-3 h-3 text-[var(--amber-text)]" />
                            {zh ? '工作盘剩余' : 'WorkDir Disk'}
                          </span>
                          {diskTot > 0 && <span className="ch-num">{diskPct}%</span>}
                        </div>
                        <div className="ch-num text-[12.5px] font-bold text-fg">
                          {diskFree > 0 || diskTot > 0
                            ? diskTot > 0
                              ? `${formatGBCompact(diskFree)} / ${formatGBCompact(diskTot)}`
                              : formatGBCompact(diskFree)
                            : '—'}
                        </div>
                        <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                          <div
                            className="h-full rounded-full"
                            style={{
                              width: `${Math.max(diskPct > 0 ? 4 : 0, diskPct)}%`,
                              backgroundColor:
                                diskFree > 0 && diskFree < 15
                                  ? 'var(--coral)'
                                  : diskPct > 80
                                    ? 'var(--amber)'
                                    : 'var(--sky)',
                            }}
                          />
                        </div>
                      </div>
                    );
                  })()}
                </div>

                {/* Multi-Mount Disk Breakdown */}
                {account.provider_meta?.disks && account.provider_meta.disks.length > 0 && (
                  <div className="space-y-1">
                    <div className="text-[11px] font-medium text-fg-muted">
                      {zh ? '挂载分区余量（点击「编辑连接」可一键切数据盘）' : 'Mounted Disk Partitions'}
                    </div>
                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-1.5">
                      {account.provider_meta.disks.map((d) => (
                        <div
                          key={d.mount_point}
                          className="flex items-center justify-between gap-2 rounded-lg bg-surface-2/80 border border-line-faint px-2.5 py-1 text-[11px] ch-num"
                        >
                          <span className="truncate font-medium text-fg">
                            {d.mount_point}
                            {d.recommended && (
                              <span className="ml-1 text-[10px] text-[var(--emerald-text)] font-semibold">
                                ★
                              </span>
                            )}
                          </span>
                          <span className="shrink-0 text-fg-secondary">
                            {zh ? `剩 ${formatGBCompact(d.free_gb)}` : `${formatGBCompact(d.free_gb)} free`} / {formatGBCompact(d.total_gb)}
                          </span>
                        </div>
                      ))}
                    </div>
                  </div>
                )}
              </div>
            )}

            <div className="pt-3 border-t border-line-faint space-y-2 text-[12px] ch-num">
              <div className="flex items-center justify-between gap-2">
                <span className="text-fg-muted">{zh ? 'SSH 连接目标' : 'SSH Endpoint'}</span>
                <span className="font-medium text-fg">
                  {`${account.provider_meta?.ssh_user || 'root'}@${account.provider_meta?.ssh_host || '—'}:${account.provider_meta?.ssh_port || 22}`}
                </span>
              </div>
              <div className="flex items-center justify-between gap-2">
                <span className="text-fg-muted">{zh ? '登录认证方式' : 'Auth Method'}</span>
                <StatusPill
                  tone="neutral"
                  size="xs"
                  mono
                  icon={account.provider_meta?.ssh_auth_mode === 'password' ? <Lock /> : <KeyRound />}
                >
                  {formatSSHAuthBadge(account.provider_meta, zh)}
                </StatusPill>
              </div>
              {(account.provider_meta?.os_info || account.provider_meta?.cuda_version) && (
                <div className="flex items-center justify-between gap-2">
                  <span className="text-fg-muted">{zh ? '系统与环境' : 'OS & Runtime'}</span>
                  <span className="text-fg-secondary truncate max-w-[260px]">
                    {[
                      account.provider_meta?.os_info,
                      account.provider_meta?.cuda_version ? `CUDA ${account.provider_meta.cuda_version}` : null,
                      account.provider_meta?.python_version ? `Py ${account.provider_meta.python_version}` : null,
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </span>
                </div>
              )}
              {account.provider_meta?.ssh_host_key_fp && (
                <div className="flex items-center justify-between gap-2">
                  <span className="text-fg-muted">{zh ? 'TOFU 主机指纹' : 'TOFU Host Key FP'}</span>
                  <span className="inline-flex items-center gap-1.5 min-w-0">
                    <span className="truncate max-w-[200px] text-fg-secondary" title={account.provider_meta.ssh_host_key_fp}>
                      {account.provider_meta.ssh_host_key_fp}
                    </span>
                    <CopyButton text={account.provider_meta.ssh_host_key_fp} />
                  </span>
                </div>
              )}
              {onEditSSH && (
                <div className="pt-1.5">
                  <ActionButton
                    variant="secondary"
                    size="sm"
                    icon={<KeyRound />}
                    onClick={onEditSSH}
                    className="w-full justify-center"
                  >
                    {zh
                      ? '编辑 SSH 连接 / 更换密码或私钥 / 切换数据盘'
                      : 'Edit SSH Host / Rotate Password or Key / Switch Disk'}
                  </ActionButton>
                </div>
              )}
            </div>

            <div className="pt-3 border-t border-line-faint">
              <SwitchRow
                label={zh ? '允许调度这台 SSH 机器' : 'Enable this SSH machine'}
                description={
                  zh
                    ? '关闭后不会再向此节点分发新任务，已有会话不受影响'
                    : 'When off, no new jobs will route to this machine'
                }
                checked={account.enabled}
                onChange={onToggleEnabled}
                disabled={busy}
              />
            </div>
          </InsetWell>

          {/* Pre-Checkout Wipe & Clean Workspace (`退租一键清理远端缓存`) */}
          <InsetWell
            ref={wipeSectionRef}
            label={zh ? '退租隐私与缓存一键清理' : 'Pre-Checkout Wipe & Clean Workspace'}
            headerRight={
              <StatusPill tone="amber" size="xs" icon={<Eraser />}>
                {zh ? '安全隔离目录' : 'Safe Scoped Wipe'}
              </StatusPill>
            }
            className="space-y-3"
          >
            <p className="text-[12px] leading-relaxed text-fg-secondary">
              {zh
                ? `准备退租 AutoDL / 闲鱼多卡前，一键终止残留任务并安全清空远端隔离工作目录（${account.provider_meta?.ssh_work_dir || '~/.colabhive_work'}）及临时隧道缓存，不触碰系统目录，杜绝个人模型与代码残留。`
                : `Before checking out from a rented SSH server, safely stop stray ColabHive workers and wipe ${account.provider_meta?.ssh_work_dir || '~/.colabhive_work'} + temp tunnel caches without touching OS files.`}
            </p>

            {wipeError && (
              <Notice tone="rose" icon={<AlertCircle />}>
                {wipeError}
              </Notice>
            )}

            {wipeResult && wipeResult.success && (
              <Notice tone="emerald" icon={<CheckCircle2 />}>
                <div className="space-y-1">
                  <div className="font-semibold">
                    {zh
                      ? `清理完成（耗时 ${wipeResult.duration_ms} ms）`
                      : `Workspace wiped cleanly (${wipeResult.duration_ms} ms)`}
                  </div>
                  <div className="ch-num text-[11.5px] opacity-90">
                    {zh
                      ? `已清理路径：${(wipeResult.wiped_paths || []).join(', ') || '~/.colabhive_work'} · 终止进程 ${wipeResult.killed_processes ?? 0} 个${wipeResult.bytes_freed ? ` · 释放 ${formatBytes(wipeResult.bytes_freed)}` : ''}`
                      : `Wiped: ${(wipeResult.wiped_paths || []).join(', ') || '~/.colabhive_work'} · Killed ${wipeResult.killed_processes ?? 0} proc(s)${wipeResult.bytes_freed ? ` · Freed ${formatBytes(wipeResult.bytes_freed)}` : ''}`}
                  </div>
                </div>
              </Notice>
            )}

            <div className="flex flex-wrap items-center gap-2">
              <ActionButton
                variant={wipeConfirmArmed ? 'danger' : 'secondary'}
                size="sm"
                icon={<Eraser />}
                loading={wiping}
                onClick={() => void handleWipeWorkspace()}
              >
                {wipeConfirmArmed
                  ? zh
                    ? '再次点击确认执行清理'
                    : 'Click Again to Confirm Wipe'
                  : zh
                    ? '退租一键清理远端缓存'
                    : 'Pre-Checkout Wipe & Clean Workspace'}
              </ActionButton>
              {wipeConfirmArmed && !wiping && (
                <ActionButton
                  variant="ghost"
                  size="xs"
                  onClick={() => setWipeConfirmArmed(false)}
                >
                  {zh ? '取消' : 'Cancel'}
                </ActionButton>
              )}
            </div>
          </InsetWell>

          {/* SSH Rental & Workdir Settings */}
          <InsetWell label={zh ? 'SSH 租期与工作目录设置' : 'SSH Rental & Workspace Settings'}>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <Field label={zh ? '来源标签 (Vendor)' : 'Vendor Tag'} htmlFor="edit-ssh-vendor">
                <input
                  id="edit-ssh-vendor"
                  type="text"
                  value={sshVendor}
                  onChange={(e) => setSshVendor(e.target.value)}
                  className="ui-input"
                />
              </Field>
              <Field label={zh ? '租期到期时间' : 'Rental Expiry'} htmlFor="edit-ssh-expiry">
                <input
                  id="edit-ssh-expiry"
                  type="datetime-local"
                  value={sshRentalExpiryLocal}
                  onChange={(e) => setSshRentalExpiryLocal(e.target.value)}
                  className="ui-input ch-num"
                />
              </Field>
              <Field label={zh ? '隔离工作目录' : 'Work Directory'} htmlFor="edit-ssh-workdir" className="sm:col-span-2">
                <input
                  id="edit-ssh-workdir"
                  type="text"
                  value={sshWorkDir}
                  onChange={(e) => setSshWorkDir(e.target.value)}
                  className="ui-input ch-num"
                />
              </Field>
            </div>
          </InsetWell>
        </>
      ) : (
        <>
          {/* Balance summary (Google Colab) */}
          <InsetWell label={zh ? '余额与用量' : 'Balance & usage'}>
            <div className="space-y-3.5">
              <div className="flex items-center justify-between gap-4">
                <div className="grid grid-cols-3 gap-3 flex-1 min-w-0">
                  <div className="min-w-0">
                    <div className="text-[11.5px] text-fg-muted">
                      {zh ? '剩余 / 周期总额' : 'Balance / Cycle'}
                    </div>
                    <div className="mt-0.5 ch-num text-[15.5px] leading-6 font-bold text-fg">
                      <AnimatedNumber value={account.paid_cu_balance} format={fmtCU} />
                      <span className="mx-1 text-[12px] font-normal text-fg-muted">/</span>
                      <span className="text-[13px] font-semibold text-fg-secondary">
                        {fmtSmartCU(quota.cycleTotalCu)} CU
                      </span>
                    </div>
                  </div>
                  <div className="min-w-0">
                    <div className="text-[11.5px] text-fg-muted">
                      {zh ? '当前可自由支配' : 'Ready to use'}
                    </div>
                    <div className="mt-0.5 ch-num text-[17px] leading-6 font-bold text-fg">
                      <AnimatedNumber value={quota.schedulableCu} format={fmtCU} />
                      <span className="ml-1 text-[11px] font-normal text-fg-muted">CU</span>
                    </div>
                  </div>
                  <div className="min-w-0">
                    <div className="text-[11.5px] text-fg-muted">
                      {zh ? '约可跑 G4 显卡' : 'G4 runtime'}
                    </div>
                    <div className="mt-0.5 ch-num text-[17px] leading-6 font-bold text-fg">
                      ≈ <AnimatedNumber value={quota.g4Hours} format={fmtHours} />
                    </div>
                  </div>
                </div>

                <CircularQuotaRing
                  value={quota.ringValue}
                  size={44}
                  strokeWidth={3.5}
                  tone={quota.ringTone}
                />
              </div>

              <div className="space-y-2">
                <SegmentedQuotaBar
                  value={quota.barValue}
                  segments={18}
                  tone={quota.barTone}
                />
                <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-0.5 ch-num text-[11px] text-fg-muted">
                  <span>
                    {quota.remainingPct.toFixed(0)}% {t('pool.remaining')} ·{' '}
                    {quota.reserveCu > 0
                      ? `${reservedLabel} ${formatCU(quota.reserveCu, 0)} CU`
                      : zh
                        ? '全部可自由支配'
                        : 'All ready to use'}
                  </span>
                  <span className="inline-flex items-center gap-1.5">
                    {`${account.active_assignments}/${account.max_concurrent_vms} ${zh ? '台运行' : 'running'}`}
                    {live && account.live_burn_rate_cu_hr > 0 && (
                      <span className="inline-flex items-center gap-1 font-semibold text-[var(--coral-text)]">
                        <Flame className="w-3 h-3" />
                        {formatCU(account.live_burn_rate_cu_hr)} CU/h
                      </span>
                    )}
                  </span>
                </div>
              </div>

              <div className="pt-3 border-t border-line-faint">
                <SwitchRow
                  label={zh ? '允许使用这个账号' : 'Use this account'}
                  description={
                    zh
                      ? '关闭后不会再在这个账号上启动新的显卡，正在运行的任务不受影响'
                      : 'When off, no new GPUs start on this account; running jobs are not affected'
                  }
                  checked={account.enabled}
                  onChange={onToggleEnabled}
                  disabled={busy}
                />
              </div>
            </div>
          </InsetWell>

          {/* Subscription Tier, Total Cycle Quota (CU) & Max Concurrent VMs */}
          <InsetWell
            ref={quotaSectionRef}
            label={zh ? '套餐档位、总额度与并发上限' : 'Subscription Tier, Cycle Quota & Concurrency'}
            headerRight={
              quotaQuickSaved ? (
                <StatusPill tone="emerald" size="xs" icon={<Check />}>
                  {zh ? '已保存' : 'Saved'}
                </StatusPill>
              ) : (
                <span className="ch-num text-[11px] text-fg-muted">
                  {formatCU(account.paid_cu_balance)} / {fmtSmartCU(quota.cycleTotalCu)} CU (
                  {Math.round(quota.remainingPct)}%)
                </span>
              )
            }
          >
            <div className="space-y-4">
              <Field
                label={zh ? '订阅套餐档位' : 'Subscription Tier'}
                htmlFor="acct-sub-tier"
              >
                <select
                  id="acct-sub-tier"
                  value={subscriptionTier}
                  onChange={(e) => handleTierChange(e.target.value as SubscriptionTier)}
                  className="ui-input"
                >
                  <option value="AI_ULTRA">
                    {zh ? 'AI Ultra · 默认 2500 CU' : 'AI Ultra · Default 2500 CU'}
                  </option>
                  <option value="PRO_PLUS">
                    {zh ? 'Colab Pro+ · 默认 500 CU' : 'Colab Pro+ · Default 500 CU'}
                  </option>
                  <option value="PRO">
                    {zh ? 'Colab Pro · 默认 100 CU' : 'Colab Pro · Default 100 CU'}
                  </option>
                  <option value="PAYG">
                    {zh ? '按量付费 · PAYG' : 'Pay-As-You-Go · PAYG'}
                  </option>
                  <option value="FREE">
                    {zh ? '免费版 · Free' : 'Free Tier · Free'}
                  </option>
                </select>
                <p className="mt-1 text-[11.5px] leading-relaxed text-fg-muted">
                  {zh
                    ? '命令行令牌仅返回实时余额，可在此核对或修正套餐档位'
                    : 'CLI tokens only return live balance; verify or adjust your subscription tier here.'}
                </p>
              </Field>

              <Field
                label={zh ? '本周期总额度基准 (CU)' : 'Total Cycle Quota (CU)'}
                htmlFor="acct-cycle-cu"
                hint={
                  <span className="ch-num">
                    {zh
                      ? `支持结转叠加（如 2500 / 3000 CU）`
                      : 'Supports rollover totals (e.g. 2500 / 3000 CU)'}
                  </span>
                }
              >
                <div className="space-y-2.5">
                  <div className="flex flex-wrap items-center gap-1.5">
                    {CYCLE_QUOTA_PRESETS.map((preset) => {
                      const active = Math.round(referenceCycleCu) === preset;
                      return (
                        <button
                          key={preset}
                          type="button"
                          aria-pressed={active}
                          onClick={() => {
                            setReferenceCycleCu(preset);
                            setCustomCycleEdited(true);
                            setCycleDirty(true);
                            setQuotaQuickSaved(false);
                          }}
                          className={cn(
                            'rounded-full px-3 py-1 text-[11.5px] ch-num font-semibold border transition-colors cursor-pointer',
                            active
                              ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                              : 'bg-surface-2 text-fg-secondary border-line hover:text-fg hover:border-line-strong',
                          )}
                        >
                          {preset.toLocaleString('en-US')} CU
                        </button>
                      );
                    })}
                  </div>

                  <div className="flex items-center gap-2">
                    <div className="relative flex-1 min-w-0">
                      <input
                        ref={cycleInputRef}
                        id="acct-cycle-cu"
                        type="number"
                        min={1}
                        max={100000}
                        step="any"
                        value={referenceCycleCu || ''}
                        onChange={(e) => {
                          const next = Number(e.target.value);
                          setReferenceCycleCu(Number.isNaN(next) ? 0 : next);
                          setCustomCycleEdited(true);
                          setCycleDirty(true);
                          setQuotaQuickSaved(false);
                        }}
                        placeholder={zh ? '输入本周期总额度 (如 2500)' : 'Enter cycle quota (e.g. 2500)'}
                        className="ui-input ch-num pr-10"
                      />
                      <span className="ch-num pointer-events-none absolute right-3 top-1/2 -translate-y-1/2 text-[11.5px] text-fg-muted">
                        CU
                      </span>
                    </div>

                    <ActionButton
                      variant="secondary"
                      size="sm"
                      loading={quotaSaving}
                      onClick={() => void handleQuickSaveQuota()}
                      className="h-8 shrink-0"
                    >
                      {zh ? '立即应用' : 'Apply'}
                    </ActionButton>
                  </div>
                </div>
              </Field>

              <Field
                label={zh ? '单账号最大并发数 (Max VMs)' : 'Max Concurrent VMs'}
                htmlFor="acct-max-vms"
                hint={
                  <span className="ch-num">
                    {customMaxVmsEdited
                      ? zh
                        ? `手动设置（套餐默认 ${defaultMaxVmsForTier(subscriptionTier)} 台）`
                        : `Custom override (tier default: ${defaultMaxVmsForTier(subscriptionTier)})`
                      : zh
                        ? `跟随套餐统一默认：Ultra/Pro+ 5 台 · Pro 2 台 · Free 1 台`
                        : `Unified tier default: Ultra/Pro+ 5 · Pro 2 · Free 1`}
                  </span>
                }
              >
                <div className="space-y-2">
                  <div className="flex flex-wrap items-center gap-1.5">
                    {MAX_VMS_PRESETS.map((preset) => {
                      const active = Math.round(maxVms) === preset;
                      return (
                        <button
                          key={preset}
                          type="button"
                          aria-pressed={active}
                          onClick={() => {
                            setMaxVms(preset);
                            setCustomMaxVmsEdited(true);
                            setMaxVmsDirty(true);
                            setQuotaQuickSaved(false);
                          }}
                          className={cn(
                            'rounded-full px-3 py-1 text-[11.5px] ch-num font-semibold border transition-colors cursor-pointer',
                            active
                              ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                              : 'bg-surface-2 text-fg-secondary border-line hover:text-fg hover:border-line-strong',
                          )}
                        >
                          {preset} {zh ? '台' : 'VMs'}
                        </button>
                      );
                    })}
                    {customMaxVmsEdited && (
                      <button
                        type="button"
                        onClick={() => {
                          setMaxVms(defaultMaxVmsForTier(subscriptionTier));
                          setCustomMaxVmsEdited(false);
                          setMaxVmsDirty(true);
                          setQuotaQuickSaved(false);
                        }}
                        className="rounded-full px-2.5 py-1 text-[11px] font-medium border border-line bg-surface-1 text-fg-muted hover:text-fg hover:border-line-strong transition-colors cursor-pointer"
                      >
                        {zh ? '恢复套餐默认' : 'Reset Default'}
                      </button>
                    )}
                  </div>

                  <div className="flex items-center gap-2">
                    <div className="relative flex-1 min-w-0">
                      <input
                        id="acct-max-vms"
                        type="number"
                        min={1}
                        max={16}
                        value={maxVms || ''}
                        onChange={(e) => {
                          const next = Number(e.target.value);
                          setMaxVms(Number.isNaN(next) ? 1 : next);
                          setCustomMaxVmsEdited(true);
                          setMaxVmsDirty(true);
                          setQuotaQuickSaved(false);
                        }}
                        className="ui-input ch-num pr-10"
                      />
                      <span className="ch-num pointer-events-none absolute right-3 top-1/2 -translate-y-1/2 text-[11.5px] text-fg-muted">
                        {zh ? '台' : 'VMs'}
                      </span>
                    </div>

                    <ActionButton
                      variant="secondary"
                      size="sm"
                      loading={quotaSaving}
                      onClick={() => void handleQuickSaveQuota()}
                      className="h-8 shrink-0"
                    >
                      {zh ? '立即应用' : 'Apply'}
                    </ActionButton>
                  </div>
                </div>
              </Field>
            </div>
          </InsetWell>
        </>
      )}

      {/* Technical readout & Per-GPU entitlements (Colab-specific) */}
      {isColab && (
      <>
      <InsetWell label={zh ? '连接详情（排查问题时参考）' : 'Connection details (for troubleshooting)'}>
        <dl className="space-y-3 text-[12px]">
          <div className="flex flex-col sm:flex-row sm:items-start sm:justify-between gap-x-4 gap-y-1">
            <dt className="shrink-0 text-fg-muted">{zh ? '运行通道协议' : 'Runtime channel'}</dt>
            <dd className="min-w-0 sm:text-right">
              <span className="inline-flex flex-wrap items-center gap-1.5 sm:justify-end">
                <span className="ch-num font-medium text-fg">{backendSummary(account)}</span>
                <StatusPill
                  tone={
                    account.public_api_supported
                      ? 'emerald'
                      : account.tunnel_api_supported
                        ? 'amber'
                        : 'neutral'
                  }
                  size="xs"
                  dot
                >
                  {backendShortLabel(account, zh)}
                </StatusPill>
              </span>
              <span className="mt-0.5 block text-[11.5px] leading-relaxed text-fg-muted">
                {backendExplanation(account, zh)}
              </span>
            </dd>
          </div>

          <div className="flex flex-col sm:flex-row sm:items-start sm:justify-between gap-x-4 gap-y-1 pt-3 border-t border-line-faint">
            <dt className="shrink-0 text-fg-muted">
              {zh ? 'GCP 配额项目 (v2 API)' : 'GCP Quota Project (v2 API)'}
            </dt>
            <dd className="min-w-0 sm:text-right">
              <span className="inline-flex flex-wrap items-center gap-1.5 sm:justify-end">
                <span className="ch-num font-medium text-fg break-all">
                  {account.quota_project || (zh ? '未绑定' : 'Not configured')}
                </span>
                <StatusPill
                  tone={account.public_api_supported ? 'emerald' : 'amber'}
                  size="xs"
                  dot={account.public_api_supported}
                >
                  {account.public_api_supported
                    ? zh
                      ? 'v1beta 已就绪'
                      : 'v1beta ready'
                    : zh
                      ? '待开通'
                      : 'Pending'}
                </StatusPill>
              </span>
              <span className="mt-0.5 block text-[11.5px] leading-relaxed text-fg-muted">
                {account.public_api_supported
                  ? zh
                    ? '已打通官方 VS Code v2 异步抢卡通道（x-goog-user-project），零费用且算力消耗仍走本账号 CU。'
                    : 'Official VS Code v2 async runtime channel active via x-goog-user-project.'
                  : zh
                    ? '可在上方「VS Code v2 官方抢卡通道」面板一键自建独立项目，或由已同意 GCP 条款的免费宿主号 1 对 1 免登录解锁。'
                    : 'Enable in the VS Code v2 Public API panel above (self-owned or 1:1 dedicated host project).'}
              </span>
            </dd>
          </div>

          <div className="flex flex-col sm:flex-row sm:items-start sm:justify-between gap-x-4 gap-y-1 pt-3 border-t border-line-faint">
            <dt className="shrink-0 text-fg-muted">{zh ? '绑定的出口代理' : 'Bound outbound proxy'}</dt>
            <dd className="min-w-0 sm:text-right">
              <span className="ch-num font-medium text-fg break-all">
                {account.proxy
                  ? displayProxy(account.proxy.url || account.proxy.masked_url).replace(/%2A/gi, '*')
                  : zh
                    ? '本机直连 (Direct)'
                    : 'Direct'}
              </span>
              <span className="mt-0.5 block ch-num text-[11.5px] leading-relaxed text-fg-muted">
                {account.proxy
                  ? `${zh ? '出口 IP' : 'Exit IP'} ${
                      account.proxy.exit_ip ? displayIP(account.proxy.exit_ip) : '—'
                    } · ${zh ? '延迟' : 'latency'} ${account.proxy.latency_ms}ms${
                      account.proxy.region ? ` · ${account.proxy.region}` : ''
                    }`
                  : zh
                    ? '未绑定代理：登录刷新、余额查询与代码执行都从本机网络直接发出'
                    : 'No proxy bound: sign-in refresh, balance checks and code execution go out from this machine'}
              </span>
            </dd>
          </div>
        </dl>
      </InsetWell>

      {/* Per-GPU entitlements */}
      <InsetWell label={zh ? '各型号显卡是否可用' : 'GPU availability on this account'}>
        <div className="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-3">
          {ALL_ACCELERATORS.map((acc) => {
            const ent = account.gpu_entitlements?.[acc];
            const cls = classifyGPUEntitlement(account, acc);
            const status = resolveGpuStatus(account, acc);
            const meta = statusMeta[status] ?? statusMeta.UNKNOWN;
            const rate =
              ent?.calibrated_burn_rate ?? account.gpu_equivalence?.[acc]?.burn_rate_cu_hr;
            const note =
              formatFriendlyGpuReason(ent?.reason, cls.state, zh) ||
              (ent?.cooldown_until
                ? `${zh ? '冷却还剩' : 'Cooldown'} ${formatRelativeCountdown(ent.cooldown_until, locale)}`
                : status === 'INELIGIBLE' && !ent
                  ? zh
                    ? '号主未开放此型号显卡'
                    : 'Not enabled by the account owner'
                  : null);
            return (
              <div key={acc} className="min-w-0 space-y-1">
                <div className="flex items-center justify-between gap-2">
                  <HardwareTierBadge accelerator={acc} />
                  <StatusPill tone={meta.tone} size="xs" dot>
                    {meta.label}
                  </StatusPill>
                </div>
                <div className="flex items-baseline justify-between gap-2 text-[11px] text-fg-muted">
                  <span className="truncate" title={note || undefined}>
                    {note || (zh ? '可直接使用' : 'Ready to use')}
                  </span>
                  <span className="ch-num shrink-0">
                    {rate != null ? `${formatCU(rate)} CU/h` : '—'}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      </InsetWell>
      </>
      )}

      {/* Egress proxy & routing */}
      <InsetWell label={zh ? '备注、分组与网络' : 'Alias, groups & network'}>
        <div className="space-y-3.5">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <Field label={zh ? '备注别名' : 'Alias'} htmlFor="acct-alias">
              <input
                id="acct-alias"
                type="text"
                value={alias}
                onChange={(e) => setAlias(e.target.value)}
                className="ui-input"
              />
            </Field>
            <Field label={zh ? '分组（逗号分隔）' : 'Groups (comma-separated)'} htmlFor="acct-groups">
              <input
                id="acct-groups"
                type="text"
                value={groupsCsv}
                onChange={(e) => setGroupsCsv(e.target.value)}
                className="ui-input ch-num"
              />
            </Field>
          </div>

          <Field label={zh ? '这个账号走哪个网络' : 'Network for this account'} htmlFor="acct-proxy">
            <div className="flex gap-2">
              <select
                id="acct-proxy"
                value={proxyId}
                onChange={(e) => {
                  setProxyId(e.target.value);
                  setProbe(null);
                }}
                className="ui-input ch-num flex-1 min-w-0"
              >
                <option value="">{zh ? '本机直连 (Direct)' : 'Direct'}</option>
                {proxies.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name} ({p.latency_ms}ms)
                  </option>
                ))}
              </select>
              <ActionButton
                variant="secondary"
                size="sm"
                icon={<Wifi />}
                loading={probing}
                onClick={handleTestProxy}
                className="h-8 shrink-0"
              >
                {zh ? '测试连通' : 'Test'}
              </ActionButton>
            </div>
            {probe && (
              <div className="pt-1">
                <ProbeReadout probe={probe} displayIP={displayIP} zh={zh} />
              </div>
            )}
          </Field>

          <div className={cn('grid gap-3', !isColab ? 'grid-cols-2' : 'grid-cols-1')}>
            {!isColab && (
              <Field
                label={zh ? '最多同时开几台' : 'Max GPUs at once'}
                htmlFor="acct-max-vms-ext"
                hint={
                  customMaxVmsEdited ? (
                    <button
                      type="button"
                      onClick={() => {
                        setMaxVms(Math.max(1, account.provider_meta?.gpu_count || 1));
                        setCustomMaxVmsEdited(false);
                        setMaxVmsDirty(true);
                      }}
                      className="text-[11px] font-medium text-accent hover:underline cursor-pointer"
                    >
                      {zh
                        ? `恢复跟随 GPU 数 (${Math.max(1, account.provider_meta?.gpu_count || 1)})`
                        : `Auto (${Math.max(1, account.provider_meta?.gpu_count || 1)} GPUs)`}
                    </button>
                  ) : (
                    <span className="text-[11px] text-fg-muted">
                      {zh
                        ? `自动跟随 GPU 数 (${Math.max(1, account.provider_meta?.gpu_count || 1)})`
                        : `Auto (${Math.max(1, account.provider_meta?.gpu_count || 1)} GPUs)`}
                    </span>
                  )
                }
              >
                <input
                  id="acct-max-vms-ext"
                  type="number"
                  min={1}
                  max={16}
                  value={maxVms}
                  onChange={(e) => {
                    setMaxVms(Number(e.target.value));
                    setCustomMaxVmsEdited(true);
                    setMaxVmsDirty(true);
                  }}
                  className="ui-input ch-num"
                />
              </Field>
            )}
            <Field label={zh ? '优先使用程度 (1–100)' : 'Priority (1–100)'} htmlFor="acct-priority">
              <input
                id="acct-priority"
                type="number"
                min={1}
                max={100}
                value={priority}
                onChange={(e) => setPriority(Number(e.target.value))}
                className="ui-input ch-num"
              />
            </Field>
          </div>

          <Field label={zh ? '备注说明' : 'Notes'} htmlFor="acct-notes">
            <input
              id="acct-notes"
              type="text"
              value={notes}
              onChange={(e) => setNotes(e.target.value)}
              className="ui-input"
            />
          </Field>
        </div>
      </InsetWell>

      {/* Reserve floor & guardrails (Colab-specific) */}
      {isColab && (
      <InsetWell label={zh ? '使用限制与自留额度' : 'Limits & owner reserve'}>
        <div className="space-y-4">
          <Field
            label={`${reservedLabel} (CU)`}
            htmlFor="acct-reserve"
            hint={
              <span className="ch-num">
                {zh ? '可自由支配' : 'Ready to use'}{' '}
                {formatCU(Math.max(0, account.paid_cu_balance - minReserve), 0)} CU
              </span>
            }
          >
            <div className="space-y-2.5">
              <div className="flex items-center gap-3">
                <input
                  type="range"
                  min={0}
                  max={500}
                  step={5}
                  value={Math.min(500, minReserve)}
                  onChange={(e) => setMinReserve(Number(e.target.value))}
                  aria-label={reservedLabel}
                  className="flex-1 min-w-0 accent-[var(--accent)] cursor-pointer"
                />
                <input
                  id="acct-reserve"
                  type="number"
                  min={0}
                  max={500}
                  step={5}
                  value={minReserve}
                  onChange={(e) => setMinReserve(Math.max(0, Number(e.target.value)))}
                  className="ui-input ch-num w-24 shrink-0"
                />
              </div>
              <SegmentedQuotaBar
                value={Math.min(
                  100,
                  Math.round(
                    (Math.max(0, account.paid_cu_balance - minReserve) /
                      Math.max(account.paid_cu_balance, minReserve, 1)) *
                      100,
                  ),
                )}
                segments={18}
                tone="sky"
              />
            </div>
          </Field>

          <SwitchRow
            label={zh ? '允许使用付费额度' : 'Allow paid quota'}
            description={
              zh
                ? '关闭后只用免费显卡，绝不动用付费余额'
                : 'When off, only free GPUs are used and the paid balance stays untouched'
            }
            checked={allowPaidBurn}
            onChange={setAllowPaidBurn}
          />

          <Field
            label={zh ? '允许使用哪些显卡' : 'Allowed GPUs'}
            hint={allowedGpus.length === 0 ? (zh ? '未选 = 不限制' : 'None selected = unrestricted') : undefined}
          >
            <div className="flex flex-wrap gap-1.5">
              {ALL_ACCELERATORS.map((g) => (
                <GpuPillToggle
                  key={g}
                  accelerator={g}
                  active={allowedGpus.includes(g)}
                  onToggle={() => toggleGpu(g)}
                />
              ))}
            </div>
          </Field>
        </div>
      </InsetWell>
      )}

      {/* Danger zone */}
      <InsetWell label={zh ? '危险操作' : 'Danger Zone'}>
        <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
          <p className="text-[12px] leading-relaxed text-fg-secondary">
            {zh
              ? '把这个账号移出算力池，并彻底删除本机保存的登录凭证。此操作无法撤销。'
              : 'Remove this account from the pool and permanently delete its locally stored sign-in. This cannot be undone.'}
          </p>
          <ActionButton
            variant="danger"
            icon={<Trash2 />}
            disabled={busy}
            onClick={onDelete}
            className="shrink-0"
          >
            {zh ? '移除账号' : 'Remove Account'}
          </ActionButton>
        </div>
      </InsetWell>
    </SlideOver>
  );
}

// ============================================================================
// Modal A — 4-step headless-safe OAuth2 auth-code wizard
// ============================================================================

function OAuthWizardModal({
  proxies,
  onClose,
  onSuccess,
  onOpenDiagnostic,
}: {
  proxies: ProxyConfig[];
  onClose: () => void;
  onSuccess: (account: Account) => void;
  onOpenDiagnostic: (account: Account) => void;
}) {
  const { locale, t, displayEmail, displayIP } = useI18n();
  const zh = locale === 'zh-CN';

  const [step, setStep] = useState<1 | 2 | 3 | 4>(1);
  const [proxyChoice, setProxyChoice] = useState<string>('direct');
  const [customProxyUrl, setCustomProxyUrl] = useState<string>('');
  const [probeResult, setProbeResult] = useState<ProxyProbeResult | null>(null);
  const [probing, setProbing] = useState(false);

  const [alias, setAlias] = useState('');
  const [groupsCsv, setGroupsCsv] = useState('research-core, high-vram');
  const [notes, setNotes] = useState('');

  const [pendingSession, setPendingSession] = useState<OAuthPendingSession | null>(null);
  const [rawPasteInput, setRawPasteInput] = useState('');
  const [hydratedAccount, setHydratedAccount] = useState<Account | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const parsedCode = useMemo(() => extractAuthCodePreview(rawPasteInput), [rawPasteInput]);

  const effectiveProxyUrl = useMemo(() => {
    if (proxyChoice === 'custom') return customProxyUrl.trim();
    if (proxyChoice === 'direct') return '';
    return proxies.find((p) => p.id === proxyChoice)?.url || '';
  }, [customProxyUrl, proxies, proxyChoice]);

  const handleProbeProxy = async () => {
    setProbing(true);
    setError(null);
    try {
      const target = effectiveProxyUrl || 'direct';
      const res = await api.testProxy(target);
      setProbeResult(res);
    } catch (err) {
      if (isDemoSiteMode()) {
        setProbeResult({
          healthy: true,
          exit_ip: '38.142.90.14',
          region: 'US-California',
          latency_ms: 54,
          status_code: 200,
          checked_at: new Date().toISOString(),
        });
      } else {
        setProbeResult({
          healthy: false,
          latency_ms: 0,
          error:
            err instanceof Error && err.message
              ? err.message
              : zh
                ? '代理连通测试失败，请检查代理配置'
                : 'Proxy connectivity probe failed',
          checked_at: new Date().toISOString(),
        });
      }
    } finally {
      setProbing(false);
    }
  };

  const handleGenerateAuthUrl = async () => {
    setSubmitting(true);
    setError(null);
    const groups = splitCsv(groupsCsv);
    try {
      const sess = await api.startOAuth({
        alias: alias.trim() || undefined,
        notes: notes.trim() || undefined,
        groups,
        proxy_id: proxyChoice !== 'direct' && proxyChoice !== 'custom' ? proxyChoice : undefined,
        proxy_url: proxyChoice === 'custom' ? customProxyUrl.trim() : undefined,
        mode: 'remote_copy_paste',
      });
      setPendingSession(sess);
      setStep(2);
    } catch (err) {
      if (isDemoSiteMode()) {
        const stateId = `ch_pkce_${Math.random().toString(36).slice(2, 10)}`;
        setPendingSession({
          state: stateId,
          code_challenge: 'S256_pkce_challenge',
          auth_url: `https://accounts.google.com/o/oauth2/auth?client_id=764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com&redirect_uri=${encodeURIComponent(
            'https://sdk.cloud.google.com/applicationdefaultauthcode.html',
          )}&response_type=code&scope=${encodeURIComponent(
            'openid https://www.googleapis.com/auth/userinfo.profile https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory',
          )}&access_type=offline&prompt=consent&token_usage=remote&state=${stateId}`,
          redirect_uri: 'https://sdk.cloud.google.com/applicationdefaultauthcode.html',
          mode: 'remote_copy_paste',
          scopes: [
            'openid',
            'https://www.googleapis.com/auth/userinfo.email',
            'https://www.googleapis.com/auth/colaboratory',
          ],
          alias: alias.trim() || undefined,
          groups,
          is_contributor: false,
          expires_at: new Date(Date.now() + 600_000).toISOString(),
          created_at: new Date().toISOString(),
        });
        setStep(2);
      } else {
        setError(
          err instanceof Error && err.message
            ? err.message
            : zh
              ? '创建 Google OAuth 授权会话失败，请检查代理或服务端状态后重试'
              : 'Failed to create Google OAuth session — check proxy or daemon status and retry',
        );
      }
    } finally {
      setSubmitting(false);
    }
  };

  const handleExchangeCode = async () => {
    if (!pendingSession || !parsedCode.valid) return;
    setSubmitting(true);
    setError(null);
    try {
      const acct = await api.completeOAuth(pendingSession.state, rawPasteInput.trim());
      setHydratedAccount(acct);
      setStep(4);
      onSuccess(acct);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'OAuth code exchange failed');
    } finally {
      setSubmitting(false);
    }
  };

  const resetForAnother = () => {
    setStep(1);
    setAlias('');
    setRawPasteInput('');
    setPendingSession(null);
    setHydratedAccount(null);
    setError(null);
  };

  const steps: { n: 1 | 2 | 3 | 4; num: string; short: string; full: string }[] = [
    { n: 1, num: '01', short: zh ? '选择网络' : 'Network', full: t('pool.wizard_step1') },
    { n: 2, num: '02', short: zh ? 'Google 登录' : 'Sign in', full: t('pool.wizard_step2') },
    { n: 3, num: '03', short: zh ? '粘贴回调' : 'Paste URL', full: t('pool.wizard_step3') },
    { n: 4, num: '04', short: zh ? '确认入池' : 'Confirm', full: t('pool.wizard_step4') },
  ];

  // Shown beside the paste box: the localhost dead-end is the #1 moment of doubt.
  const localhostHelper = (
    <Notice tone="accent" icon={<Info />}>
      <span className="font-medium">
        {zh
          ? '如果网页跳转到无法访问的 localhost，属于正常现象——直接把浏览器地址栏整串网址粘贴到下方即可！'
          : 'If your browser lands on a "This site can’t be reached" localhost page, that’s completely normal — simply copy the entire URL from your browser’s address bar and paste it below!'}
      </span>
    </Notice>
  );

  const footer =
    step === 1 ? (
      <div className="flex justify-end gap-2">
        <ActionButton variant="ghost" onClick={onClose}>
          {t('common.cancel')}
        </ActionButton>
        <ActionButton variant="primary" loading={submitting} onClick={handleGenerateAuthUrl}>
          {zh ? '下一步：生成 Google 登录链接 →' : 'Next: Create Google sign-in link →'}
        </ActionButton>
      </div>
    ) : step === 4 ? (
      <div className="flex justify-end gap-2">
        <ActionButton variant="secondary" icon={<Plus />} onClick={resetForAnother}>
          {zh ? '继续添加下一个账号' : 'Save & Add Another'}
        </ActionButton>
        <ActionButton variant="primary" onClick={onClose}>
          {zh ? '完成' : 'Done'}
        </ActionButton>
      </div>
    ) : (
      <div className="flex items-center justify-between gap-2">
        <ActionButton variant="ghost" onClick={() => setStep(1)}>
          ← {zh ? '返回上一步' : 'Back'}
        </ActionButton>
        <ActionButton
          variant="primary"
          loading={submitting}
          disabled={!parsedCode.valid}
          onClick={handleExchangeCode}
        >
          {submitting
            ? zh
              ? '正在验证并读取余额…'
              : 'Verifying & reading balance…'
            : t('pool.exchange_and_add')}
        </ActionButton>
      </div>
    );

  return (
    <DialogModal
      open
      onClose={onClose}
      size="xl"
      icon={<ShieldCheck />}
      title={t('pool.oauth_wizard')}
      subtitle={
        zh
          ? '通过 Google 官方页面安全登录，全程不填密码，本机与远程 SSH / Docker 服务器通用'
          : 'Sign in safely on Google’s official page — no password needed, works locally and on remote SSH/Docker servers'
      }
      footer={footer}
      className="space-y-4"
    >
      {/* 4-step progress strip: numbered pills, glowing active step, animated bar */}
      <InsetWell padding="sm" className="space-y-2.5">
        <ol className="grid grid-cols-2 sm:grid-cols-4 gap-1.5">
          {steps.map((s) => {
            const active = step === s.n;
            const done = step > s.n;
            return (
              <li
                key={s.n}
                title={s.full}
                aria-current={active ? 'step' : undefined}
                className={cn(
                  'flex items-center gap-2 min-w-0 rounded-full border py-1 pl-1 pr-2.5 text-[11.5px] font-medium transition-colors duration-200',
                  active
                    ? 'bg-surface-2/80 border-[var(--accent-border)] text-fg shadow-[var(--shadow-control)]'
                    : 'border-transparent',
                  !active && (done ? 'text-fg-secondary' : 'text-fg-muted'),
                )}
              >
                <span
                  className={cn(
                    'flex items-center justify-center w-6 h-6 rounded-full shrink-0 text-[10px] font-semibold ch-num',
                    active && 'ui-glow-badge',
                    done && 'bg-[var(--emerald-soft)] text-[var(--emerald-text)]',
                    !active && !done && 'border border-line-strong',
                  )}
                >
                  {done ? <Check className="w-3 h-3" /> : s.num}
                </span>
                <span className="truncate">{s.short}</span>
              </li>
            );
          })}
        </ol>
        <SegmentedQuotaBar
          value={(step / 4) * 100}
          segments={16}
          tone={step === 4 ? 'emerald' : 'sky'}
        />
      </InsetWell>

      {error && (
        <Notice tone="rose" icon={<AlertCircle />}>
          {error}
        </Notice>
      )}

      {/* STEP 1: egress proxy & group pre-flight */}
      {step === 1 && (
        <>
          <InsetWell label={zh ? '这个账号走哪个网络（不确定就保持直连）' : 'Network for this account (keep Direct if unsure)'}>
            <div className="space-y-2.5">
              <div className="flex flex-col sm:flex-row gap-2">
                <select
                  value={proxyChoice}
                  aria-label={zh ? '出口代理' : 'Egress proxy'}
                  onChange={(e) => {
                    setProxyChoice(e.target.value);
                    setProbeResult(null);
                  }}
                  className="ui-input ch-num flex-1 min-w-0"
                >
                  <option value="direct">
                    {zh ? '本机直连（推荐，无需代理）' : 'Direct Connection (recommended)'}
                  </option>
                  {proxies.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.name}
                      {p.region ? ` · ${p.region}` : ''} ({p.latency_ms}ms)
                    </option>
                  ))}
                  <option value="custom">
                    {zh ? '+ 手动填写 HTTP / SOCKS5 代理地址…' : '+ Custom HTTP / SOCKS5 URL…'}
                  </option>
                </select>
                <ActionButton
                  variant="secondary"
                  icon={<Wifi />}
                  loading={probing}
                  onClick={handleProbeProxy}
                  className="h-8 shrink-0"
                >
                  {t('pool.test_proxy')}
                </ActionButton>
              </div>

              {proxyChoice === 'custom' && (
                <input
                  type="text"
                  value={customProxyUrl}
                  aria-label={zh ? '自定义代理地址' : 'Custom proxy URL'}
                  onChange={(e) => setCustomProxyUrl(e.target.value)}
                  placeholder="socks5://user:pass@host:1080 or http://host:8080"
                  className="ui-input ch-num"
                />
              )}

              {probeResult && <ProbeReadout probe={probeResult} displayIP={displayIP} zh={zh} />}
            </div>
          </InsetWell>

          <InsetWell label={zh ? '备注与分组（可选，方便以后区分账号）' : 'Alias & groups (optional)'}>
            <div className="space-y-3">
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <Field label={zh ? '给账号起个备注名' : 'Alias'} htmlFor="wizard-alias">
                  <input
                    id="wizard-alias"
                    type="text"
                    value={alias}
                    onChange={(e) => setAlias(e.target.value)}
                    placeholder={zh ? '如：主力研究号 #3' : 'e.g. Lab-ProPlus-03'}
                    className="ui-input"
                  />
                </Field>
                <Field
                  label={zh ? '分组（逗号分隔）' : 'Groups (comma-separated)'}
                  htmlFor="wizard-groups"
                >
                  <input
                    id="wizard-groups"
                    type="text"
                    value={groupsCsv}
                    onChange={(e) => setGroupsCsv(e.target.value)}
                    className="ui-input ch-num"
                  />
                </Field>
              </div>
              <Field label={zh ? '备注说明 (可选)' : 'Notes (Optional)'} htmlFor="wizard-notes">
                <input
                  id="wizard-notes"
                  type="text"
                  value={notes}
                  onChange={(e) => setNotes(e.target.value)}
                  placeholder={zh ? '如：每月 15 日重置 500 CU…' : 'e.g. Monthly 500 CU renewal on 15th…'}
                  className="ui-input"
                />
              </Field>
            </div>
          </InsetWell>
        </>
      )}

      {/* STEP 2 & 3: open the auth URL, then paste the code */}
      {(step === 2 || step === 3) && pendingSession && (
        <>
          <InsetWell padding="sm">
            <div className="flex items-center justify-between gap-3">
              <span className="inline-flex items-start gap-2 text-[12.5px] text-fg">
                <ShieldCheck className="w-4 h-4 shrink-0 mt-px text-[var(--emerald-text)]" />
                {zh
                  ? '只申请运行 Colab 与识别邮箱的必要权限，绝不触碰你的 Google 云盘'
                  : 'Only asks for what Colab needs plus your email — zero Google Drive access'}
              </span>
              <StatusPill
                tone="emerald"
                size="xs"
                className="shrink-0"
                title="OAuth 2.0 · PKCE S256"
              >
                {zh ? 'Google 官方登录' : 'Official Google sign-in'}
              </StatusPill>
            </div>
          </InsetWell>

          <div className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label htmlFor="wizard-auth-url" className="text-[12.5px] font-medium text-fg">
                {zh ? 'A · 复制或打开 Google 官方登录链接' : 'A · Copy or open the official Google sign-in link'}
              </label>
              <div className="flex items-center gap-1.5">
                <CopyButton text={pendingSession.auth_url} label={t('pool.copy_auth_url')} />
                <a
                  href={pendingSession.auth_url}
                  target="_blank"
                  rel="noreferrer"
                  onClick={() => setStep(3)}
                  className="ui-btn ui-btn-secondary ui-btn-xs"
                >
                  <ExternalLink className="w-3 h-3 shrink-0" />
                  {t('pool.open_auth_window')}
                </a>
              </div>
            </div>
            <input
              id="wizard-auth-url"
              type="text"
              readOnly
              value={pendingSession.auth_url}
              onFocus={(e) => e.currentTarget.select()}
              className="ui-input ch-num text-[11.5px] text-fg-secondary"
            />
            <p className="text-[11.5px] leading-relaxed text-fg-muted">
              {zh
                ? '小提示：要连续添加多个 Google 账号时，把链接粘贴到浏览器的无痕窗口里打开更省事。'
                : 'Tip: use an Incognito window or a separate browser profile when adding several Google accounts.'}
            </p>
          </div>

          <div className="space-y-2">
            {localhostHelper}
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label htmlFor="wizard-auth-code" className="text-[12.5px] font-medium text-fg">
                {zh
                  ? 'B · 登录后，把地址栏整串网址（或授权码）粘贴到这里'
                  : 'B · After signing in, paste the full address-bar URL (or the code) here'}
              </label>
              {parsedCode.valid && (
                <StatusPill tone="emerald" size="xs" dot mono>
                  {parsedCode.sourceKind === 'url'
                    ? zh
                      ? '已从网址中识别'
                      : 'Found in URL'
                    : zh
                      ? '已识别授权码'
                      : 'Code detected'}
                  : {parsedCode.code.slice(0, 12)}…
                </StatusPill>
              )}
            </div>
            <textarea
              id="wizard-auth-code"
              rows={3}
              value={rawPasteInput}
              onChange={(e) => {
                setRawPasteInput(e.target.value);
                if (step === 2) setStep(3);
              }}
              placeholder={t('pool.paste_placeholder')}
              className="ui-input h-auto py-2.5 ch-num resize-y"
            />
          </div>
        </>
      )}

      {/* STEP 4: hydrated account */}
      {step === 4 && hydratedAccount && (
        <div className="space-y-3">
          <Notice tone="emerald" icon={<CheckCircle2 />}>
            <span className="inline-flex flex-wrap items-center justify-between gap-2 w-full">
              <span className="font-medium">
                {zh
                  ? '导入成功！点击「立即连通自检」验证登录态与实时额度'
                  : 'Account added! Click "Test Now" to verify sign-in & live quota'}
              </span>
              <ActionButton
                variant="secondary"
                size="xs"
                icon={<Activity />}
                onClick={() => onOpenDiagnostic(hydratedAccount)}
              >
                {zh ? '立即连通自检' : 'Test Now'}
              </ActionButton>
            </span>
          </Notice>

          <InsetWell padding="md">
            <div className="space-y-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2 min-w-0">
                  <CheckCircle2 className="w-4 h-4 shrink-0 text-[var(--emerald-text)]" />
                  <span className="ch-num text-[13.5px] font-semibold text-fg truncate">
                    {displayEmail(hydratedAccount.email)}
                  </span>
                  <SubscriptionTierBadge tier={hydratedAccount.subscription_tier} />
                </div>
                <AccountHealthBadge health={hydratedAccount.health} />
              </div>

              <div className="grid grid-cols-3 gap-3 pt-3 border-t border-line-faint">
                <div className="min-w-0">
                  <div className="text-[11.5px] text-fg-muted">{zh ? '账号余额' : 'Balance'}</div>
                  <div className="mt-0.5 ch-num text-[17px] leading-6 font-semibold text-fg">
                    <AnimatedNumber value={hydratedAccount.paid_cu_balance} format={fmtCU} />
                    <span className="ml-1 text-[11px] font-normal text-fg-muted">CU</span>
                  </div>
                </div>
                <div className="min-w-0">
                  <div className="text-[11.5px] text-fg-muted">
                    {zh ? '约可跑 G4 (96GB)' : 'G4 (96GB) runtime'}
                  </div>
                  <div className="mt-0.5 ch-num text-[17px] leading-6 font-semibold text-fg">
                    ≈{' '}
                    <AnimatedNumber
                      value={hydratedAccount.paid_cu_balance / 9.66}
                      format={fmtHours}
                    />
                  </div>
                </div>
                <div className="min-w-0">
                  <div className="text-[11.5px] text-fg-muted">{zh ? '运行通道' : 'Runtime channel'}</div>
                  <div className="mt-1.5">
                    <StatusPill
                      tone="emerald"
                      size="xs"
                      dot
                      title={backendSummary(hydratedAccount)}
                    >
                      {backendShortLabel(hydratedAccount, zh)}
                    </StatusPill>
                  </div>
                </div>
              </div>
            </div>
          </InsetWell>
        </div>
      )}
    </DialogModal>
  );
}

// ============================================================================
// Modal B — credential transfer hub (`keyringrc.cfg`, ADC, `.chvault`)
// ============================================================================

type TransferTab = 'scan' | 'json' | 'vault';

function CredentialTransferModal({
  accounts,
  proxies,
  isCloudMode = false,
  initialTab = 'scan',
  initialVaultMode = 'export',
  onClose,
  onImported,
}: {
  accounts: Account[];
  proxies: ProxyConfig[];
  isCloudMode?: boolean;
  initialTab?: TransferTab;
  initialVaultMode?: 'export' | 'import';
  onClose: () => void;
  onImported: (imported: Account[]) => void;
}) {
  const { locale, t, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const resolvedInitialTab: TransferTab =
    isCloudMode && initialTab === 'scan' ? 'vault' : initialTab;

  const [tab, setTab] = useState<TransferTab>(resolvedInitialTab);
  const [defaultProxyId, setDefaultProxyId] = useState<string>('');
  const [defaultGroups, setDefaultGroups] = useState<string>('imported');
  const [conflictStrategy, setConflictStrategy] = useState<ImportConflictStrategy>('update');

  // Tab 1: Local / WSL2 Scan
  const [scanning, setScanning] = useState(false);
  const [discovered, setDiscovered] = useState<DiscoveredLocalCredential[] | null>(null);
  const [selectedDiscoveredIds, setSelectedDiscoveredIds] = useState<string[]>([]);
  const [rawIniFallback, setRawIniFallback] = useState('');
  const [showManualIni, setShowManualIni] = useState(false);
  const [showAdvancedOptions, setShowAdvancedOptions] = useState(false);

  // Tab 2: ADC / JSON Dropzone
  const [jsonPayload, setJsonPayload] = useState('');

  // Tab 3: `.chvault` Export & Import
  const [vaultMode, setVaultMode] = useState<'export' | 'import'>(
    isCloudMode && accounts.length === 0 ? 'import' : initialVaultMode,
  );
  const [passphrase, setPassphrase] = useState('');
  const [includeProxies, setIncludeProxies] = useState(true);
  const [encryptVault, setEncryptVault] = useState(true);
  const [vaultImportText, setVaultImportText] = useState('');

  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<{ kind: 'ok' | 'err'; text: string } | null>(null);

  const handleScanLocal = useCallback(async () => {
    setScanning(true);
    setMsg(null);
    try {
      const list = await api.scanLocalCredentials();
      setDiscovered(list);
      // Auto-select only actionable new credentials (skip already-in-pool duplicates and expired tokens).
      setSelectedDiscoveredIds(
        list
          .filter((d) => !d.already_in_pool && d.status !== 'in_pool' && d.status !== 'expired')
          .map((d) => d.id),
      );
    } catch (err) {
      setMsg({
        kind: 'err',
        text: err instanceof Error ? err.message : 'Scan failed',
      });
      setDiscovered(null);
    } finally {
      setScanning(false);
    }
  }, []);

  // Automatically perform a zero-side-effect read-only local/WSL2 scan when opened on the scan tab in local mode.
  useEffect(() => {
    if (!isCloudMode && resolvedInitialTab === 'scan') {
      void handleScanLocal();
    }
  }, [isCloudMode, resolvedInitialTab, handleScanLocal]);

  const handleImportDiscovered = async () => {
    setBusy(true);
    setMsg(null);
    const groups = splitCsv(defaultGroups);
    try {
      let imported: Account[];
      if (rawIniFallback.trim()) {
        imported = await api.importCredentials({
          format: 'keyring_ini',
          raw_payload: rawIniFallback.trim(),
          default_groups: groups,
          default_proxy_id: defaultProxyId || undefined,
          conflict_strategy: conflictStrategy,
        });
      } else {
        imported = await api.importCredentials({
          format: 'discovered',
          discovered_ids: selectedDiscoveredIds,
          default_groups: groups,
          default_proxy_id: defaultProxyId || undefined,
          conflict_strategy: conflictStrategy,
        });
      }
      onImported(imported);
      onClose();
    } catch (err) {
      setMsg({ kind: 'err', text: err instanceof Error ? err.message : 'Import failed' });
    } finally {
      setBusy(false);
    }
  };

  const handleImportJson = async () => {
    if (!jsonPayload.trim()) return;
    setBusy(true);
    setMsg(null);
    const groups = splitCsv(defaultGroups);
    const isAdc = jsonPayload.includes('"authorized_user"');
    try {
      const imported = await api.importCredentials({
        format: isAdc ? 'adc_json' : 'raw_json',
        raw_payload: jsonPayload.trim(),
        default_groups: groups,
        default_proxy_id: defaultProxyId || undefined,
        conflict_strategy: conflictStrategy,
      });
      onImported(imported);
      onClose();
    } catch (err) {
      setMsg({ kind: 'err', text: err instanceof Error ? err.message : 'JSON import failed' });
    } finally {
      setBusy(false);
    }
  };

  const handleExportVault = async () => {
    if (encryptVault && passphrase.length < 6) {
      setMsg({
        kind: 'err',
        text: zh ? '请设置至少 6 位加密口令 (AES-256-GCM)' : 'Passphrase must be >= 6 characters',
      });
      return;
    }
    setBusy(true);
    setMsg(null);
    try {
      const bundle = await api.exportVaultBundle({
        include_proxies: includeProxies,
        encrypt: encryptVault,
        passphrase: encryptVault ? passphrase : undefined,
      });
      const blob = new Blob([JSON.stringify(bundle, null, 2)], {
        type: 'application/json',
      });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `colabhive-pool-${new Date().toISOString().slice(0, 10)}.chvault`;
      document.body.appendChild(a);
      a.click();
      document.body.removeChild(a);
      URL.revokeObjectURL(url);
      setMsg({
        kind: 'ok',
        text: zh ? '已导出 .chvault 跨服加密凭证包' : 'Exported encrypted .chvault bundle',
      });
    } catch (err) {
      setMsg({ kind: 'err', text: err instanceof Error ? err.message : 'Export failed' });
    } finally {
      setBusy(false);
    }
  };

  const handleImportVault = async () => {
    if (!vaultImportText.trim()) return;
    setBusy(true);
    setMsg(null);
    try {
      const imported = await api.importCredentials({
        format: 'chvault',
        raw_payload: vaultImportText.trim(),
        passphrase: passphrase || undefined,
        conflict_strategy: conflictStrategy,
      });
      onImported(imported);
      onClose();
    } catch (err) {
      setMsg({ kind: 'err', text: err instanceof Error ? err.message : 'Vault unlock/import failed' });
    } finally {
      setBusy(false);
    }
  };

  const handleFileDrop = (
    e: React.ChangeEvent<HTMLInputElement>,
    setter: (v: string) => void,
  ) => {
    const file = e.target.files?.[0];
    if (!file) return;
    const reader = new FileReader();
    reader.onload = () => setter(String(reader.result || ''));
    reader.readAsText(file);
  };

  const toggleDiscovered = (id: string) => {
    setSelectedDiscoveredIds((prev) =>
      prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id],
    );
  };

  const selectedProxyName =
    proxies.find((p) => p.id === defaultProxyId)?.name || (zh ? '本机直连' : 'Direct');
  const conflictLabel =
    conflictStrategy === 'update'
      ? zh
        ? '重复时更新令牌'
        : 'Update existing'
      : conflictStrategy === 'merge_groups'
        ? zh
          ? '重复时合并分组'
          : 'Merge groups'
        : zh
          ? '跳过已有账号'
          : 'Skip existing';

  const importOptions = (
    <div className="rounded-[12px] border border-line bg-surface-1/60 overflow-hidden">
      <button
        type="button"
        onClick={() => setShowAdvancedOptions((v) => !v)}
        className="w-full flex items-center justify-between gap-3 px-3.5 py-2.5 text-left hover:bg-surface-2/60 transition-colors cursor-pointer"
      >
        <div className="flex items-center gap-2 min-w-0">
          <Settings2 className="w-3.5 h-3.5 text-fg-muted shrink-0" />
          <span className="text-[12px] font-medium text-fg-secondary shrink-0">
            {zh ? '高级导入选项' : 'Advanced Options'}
          </span>
          <span className="text-[11.5px] text-fg-muted truncate">
            {selectedProxyName} · {zh ? '分组' : 'Group'} {defaultGroups.trim() || 'imported'} ·{' '}
            {conflictLabel}
          </span>
        </div>
        <ChevronRight
          className={cn(
            'w-3.5 h-3.5 text-fg-muted shrink-0 transition-transform duration-150',
            showAdvancedOptions && 'rotate-90',
          )}
        />
      </button>
      {showAdvancedOptions && (
        <div className="px-3.5 pb-3.5 pt-2 border-t border-line">
          <CommonImportOptions
            proxies={proxies}
            defaultProxyId={defaultProxyId}
            setDefaultProxyId={setDefaultProxyId}
            defaultGroups={defaultGroups}
            setDefaultGroups={setDefaultGroups}
            conflictStrategy={conflictStrategy}
            setConflictStrategy={setConflictStrategy}
          />
        </div>
      )}
    </div>
  );

  const selectedItems = (discovered ?? []).filter((d) => selectedDiscoveredIds.includes(d.id));
  const selectedAllInPool =
    selectedItems.length > 0 &&
    selectedItems.every((d) => d.already_in_pool || d.status === 'in_pool');

  const scanPrimaryLabel = (() => {
    if (rawIniFallback.trim()) {
      return zh ? '导入粘贴的登录配置' : 'Import Pasted Config';
    }
    if (selectedDiscoveredIds.length === 0) {
      return zh ? '一键导入并校准额度' : 'Import & Verify Quotas';
    }
    if (selectedAllInPool) {
      return zh
        ? `更新选中的 ${selectedDiscoveredIds.length} 个账号令牌`
        : `Refresh ${selectedDiscoveredIds.length} Selected Account(s)`;
    }
    return zh
      ? `一键导入选中的 ${selectedDiscoveredIds.length} 个账号`
      : `Import ${selectedDiscoveredIds.length} Selected Account(s)`;
  })();

  const formatSourceTool = (sourceType: DiscoveredLocalCredential['source_type']) => {
    if (sourceType === 'keyring_plaintext') return zh ? 'Colab CLI 钥匙串' : 'Colab CLI Keyring';
    if (sourceType === 'colab_token_json') return zh ? 'Colab CLI 登录凭证' : 'Colab CLI Token';
    return zh ? 'Google Cloud CLI' : 'Google Cloud CLI';
  };

  // One primary action per tab state
  const primaryAction =
    tab === 'scan' ? (
      <ActionButton
        variant="primary"
        loading={busy}
        disabled={selectedDiscoveredIds.length === 0 && !rawIniFallback.trim()}
        onClick={handleImportDiscovered}
      >
        {scanPrimaryLabel}
      </ActionButton>
    ) : tab === 'json' ? (
      <ActionButton
        variant="primary"
        loading={busy}
        disabled={!jsonPayload.trim()}
        onClick={handleImportJson}
      >
        {zh ? '导入 JSON 凭证' : 'Import JSON'}
      </ActionButton>
    ) : vaultMode === 'export' ? (
      <ActionButton variant="primary" icon={<Download />} loading={busy} onClick={handleExportVault}>
        {zh ? '导出备份文件 (.chvault)' : 'Download .chvault'}
      </ActionButton>
    ) : (
      <ActionButton
        variant="primary"
        loading={busy}
        disabled={!vaultImportText.trim()}
        onClick={handleImportVault}
      >
        {zh ? '解密并恢复账号池' : 'Decrypt & Restore Vault'}
      </ActionButton>
    );

  return (
    <DialogModal
      open
      onClose={onClose}
      size="xl"
      icon={<Upload />}
      title={t('pool.import_migrate')}
      subtitle={
        isCloudMode
          ? zh
            ? '上传加密备份包 (.chvault) 或 JSON 凭证文件，快速恢复算力池账号'
            : 'Upload an encrypted .chvault backup or JSON credential file to restore your pool'
          : zh
            ? '自动发现本机已登录的 Google Colab 账号，或通过备份文件快速迁入'
            : 'Automatically detect signed-in Google Colab accounts on this device, or import from backup'
      }
      footer={
        <div className="flex justify-end gap-2">
          <ActionButton variant="ghost" onClick={onClose}>
            {t('common.cancel')}
          </ActionButton>
          {primaryAction}
        </div>
      }
      className="space-y-4"
    >
      <SegmentedTabs<TransferTab>
        fullWidth
        aria-label={t('pool.import_migrate')}
        value={tab}
        onChange={(next) => {
          setTab(next);
          setMsg(null);
        }}
        options={
          isCloudMode
            ? [
                {
                  value: 'vault',
                  icon: <Lock />,
                  label: (
                    <span title={t('pool.vault_tab')}>
                      {zh ? '备份与迁移 (.chvault)' : 'Backup (.chvault)'}
                    </span>
                  ),
                },
                {
                  value: 'json',
                  icon: <FileJson />,
                  label: (
                    <span title={t('pool.adc_json_tab')}>
                      {zh ? '导入凭证文件 (JSON)' : 'JSON Credentials'}
                    </span>
                  ),
                },
              ]
            : [
                {
                  value: 'scan',
                  icon: <FolderSearch />,
                  label: (
                    <span title={t('pool.auto_detect_cli')}>
                      {zh ? '自动扫描本机' : 'Auto-Scan Device'}
                    </span>
                  ),
                },
                {
                  value: 'json',
                  icon: <FileJson />,
                  label: (
                    <span title={t('pool.adc_json_tab')}>
                      {zh ? '导入凭证文件' : 'JSON File'}
                    </span>
                  ),
                },
                {
                  value: 'vault',
                  icon: <Lock />,
                  label: (
                    <span title={t('pool.vault_tab')}>
                      {zh ? '备份与迁移' : 'Backup & Restore'}
                    </span>
                  ),
                },
              ]
        }
      />

      {msg && (
        <Notice
          tone={msg.kind === 'ok' ? 'emerald' : 'rose'}
          icon={msg.kind === 'ok' ? <CheckCircle2 /> : <AlertCircle />}
        >
          {msg.text}
        </Notice>
      )}

      {/* TAB 1: Automatic local / WSL2 Google account scanner */}
      {tab === 'scan' && (
        <>
          <InsetWell padding="sm">
            <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
              <div className="min-w-0 space-y-0.5">
                <div className="text-[13px] font-medium text-fg">{t('pool.auto_detect_cli')}</div>
                <div className="text-[12px] leading-relaxed text-fg-muted">
                  {zh
                    ? '仅只读检测本机与 WSL2 的 Colab CLI / Google Cloud 登录记录，绝不修改原文件'
                    : 'Read-only check of local & WSL2 Colab CLI / Google Cloud logins. Original files are never modified.'}
                </div>
              </div>
              <ActionButton
                variant="secondary"
                icon={<RefreshCw />}
                loading={scanning}
                onClick={handleScanLocal}
                className="shrink-0"
              >
                {zh ? '重新扫描' : 'Rescan'}
              </ActionButton>
            </div>
          </InsetWell>

          {scanning && discovered === null ? (
            <InsetWell padding="sm" className="flex items-center gap-2.5 text-[12.5px] text-fg-secondary">
              <Loader2 className="w-4 h-4 animate-spin text-fg-muted shrink-0" />
              <span>
                {zh
                  ? '正在扫描本机与 WSL2 登录记录并识别 Google 账号…'
                  : 'Scanning local & WSL2 logins and identifying Google accounts…'}
              </span>
            </InsetWell>
          ) : discovered !== null && discovered.length === 0 ? (
            <InsetWell padding="sm" className="space-y-1">
              <div className="text-[12.5px] font-medium text-fg">
                {zh ? '未在本机或 WSL2 发现已登录的 CLI 账号' : 'No local CLI logins found'}
              </div>
              <p className="text-[12px] leading-relaxed text-fg-muted">
                {zh
                  ? '你可以直接关闭此窗口，点击「添加我的 Colab 账号」用浏览器一键登录 Google；或者在下方展开手动粘贴远程服务器的登录配置。'
                  : 'Close this window and click "Add Colab Account" to sign in with your browser, or expand the manual config box below.'}
              </p>
            </InsetWell>
          ) : (
            discovered !== null && (
              <div className="space-y-2.5">
                {discovered.every((d) => d.already_in_pool || d.status === 'in_pool') && (
                  <Notice tone="emerald" icon={<CheckCircle2 />}>
                    {zh
                      ? `扫描到的 ${discovered.length} 个账号均已在你的算力池中，无需重复导入。如需用本地最新令牌刷新它，可手动勾选后点击更新。`
                      : `All ${discovered.length} discovered account(s) are already in your pool. Select manually only if you want to refresh their saved tokens.`}
                  </Notice>
                )}
                {discovered.map((item) => {
                  const isInPool = Boolean(item.already_in_pool || item.status === 'in_pool');
                  const isExpired = item.status === 'expired';
                  const isUnverified = item.status === 'unverified';
                  const resolvedEmail = item.email || item.email_preview || '';
                  const checked = selectedDiscoveredIds.includes(item.id);
                  const envLabel =
                    item.source_label ||
                    (item.environment === 'wsl2' ? 'WSL2' : zh ? '本机' : 'This device');
                  const toolLabel = formatSourceTool(item.source_type);

                  return (
                    <InsetWell
                      key={item.id}
                      padding="sm"
                      role="checkbox"
                      aria-checked={checked}
                      aria-disabled={isExpired}
                      tabIndex={isExpired ? -1 : 0}
                      onClick={() => {
                        if (!isExpired) toggleDiscovered(item.id);
                      }}
                      onKeyDown={(e) => {
                        if (!isExpired && (e.key === 'Enter' || e.key === ' ')) {
                          e.preventDefault();
                          toggleDiscovered(item.id);
                        }
                      }}
                      className={cn(
                        'flex items-start gap-3 transition-colors',
                        isExpired
                          ? 'opacity-75 cursor-not-allowed border-[var(--rose-border)] bg-rose-soft/15'
                          : 'cursor-pointer hover:border-line-strong',
                        checked && !isExpired && 'border-[var(--accent-border)] bg-accent-soft/20',
                      )}
                    >
                      <span
                        aria-hidden="true"
                        className={cn(
                          'mt-0.5 flex items-center justify-center w-4 h-4 rounded-[5px] border shrink-0 transition-colors',
                          isExpired
                            ? 'border-line bg-surface-1 text-fg-muted'
                            : checked
                              ? 'bg-accent border-[var(--accent)] text-[var(--accent-fg)]'
                              : 'border-line-strong bg-surface-2',
                        )}
                      >
                        {checked && !isExpired && <Check className="w-3 h-3" />}
                      </span>
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-[13px] font-semibold text-fg break-all">
                            {resolvedEmail
                              ? displayEmail(resolvedEmail)
                              : isExpired
                                ? zh
                                  ? '已失效的本地登录记录'
                                  : 'Expired local login'
                                : zh
                                  ? '待识别的 Google 账号'
                                  : 'Unverified Google account'}
                          </span>
                          {item.display_name && (
                            <span className="text-[12px] text-fg-muted">({item.display_name})</span>
                          )}
                          {isInPool ? (
                            <StatusPill tone="emerald" size="xs">
                              {zh ? '已在算力池中' : 'Already in pool'}
                            </StatusPill>
                          ) : isExpired ? (
                            <StatusPill tone="rose" size="xs">
                              {zh ? '凭证已失效' : 'Expired'}
                            </StatusPill>
                          ) : isUnverified ? (
                            <StatusPill tone="amber" size="xs">
                              {zh ? '待联网识别' : 'Unverified'}
                            </StatusPill>
                          ) : (
                            <StatusPill tone="sky" size="xs">
                              {zh ? '可一键导入' : 'Ready to import'}
                            </StatusPill>
                          )}
                        </div>
                        <div
                          className="text-[11.5px] text-fg-muted truncate"
                          title={item.source_path}
                        >
                          {zh ? '来源：' : 'Source: '}
                          {envLabel} · {toolLabel}
                        </div>
                        {isExpired && (
                          <div className="text-[11.5px] text-[var(--rose-text)]">
                            {zh
                              ? '该登录令牌已过期或被撤销，请关闭此窗口并通过「添加我的 Colab 账号」重新用浏览器登录。'
                              : 'This saved token has expired or been revoked. Please sign in again via "Add Colab Account".'}
                          </div>
                        )}
                        {isUnverified && !resolvedEmail && (
                          <div className="text-[11.5px] text-fg-secondary">
                            {zh
                              ? '当前暂未连上 Google 无法预览邮箱，可在下方「高级导入选项」配置代理，或直接点击导入由后端自动识别。'
                              : 'Could not reach Google to preview the email. Configure a proxy under Advanced Options or import directly.'}
                          </div>
                        )}
                      </div>
                    </InsetWell>
                  );
                })}
              </div>
            )
          )}

          {/* Collapsible manual keyringrc.cfg paste for remote-server power users */}
          <div className="rounded-[12px] border border-line bg-surface-1/60 overflow-hidden">
            <button
              type="button"
              onClick={() => setShowManualIni((v) => !v)}
              className="w-full flex items-center justify-between gap-3 px-3.5 py-2.5 text-left hover:bg-surface-2/60 transition-colors cursor-pointer"
            >
              <div className="flex items-center gap-2 min-w-0">
                <Terminal className="w-3.5 h-3.5 text-fg-muted shrink-0" />
                <span className="text-[12px] font-medium text-fg-secondary">
                  {zh ? '手动粘贴远程服务器的 CLI 登录配置（可选）' : 'Paste remote server CLI config manually (optional)'}
                </span>
              </div>
              <ChevronRight
                className={cn(
                  'w-3.5 h-3.5 text-fg-muted shrink-0 transition-transform duration-150',
                  showManualIni && 'rotate-90',
                )}
              />
            </button>
            {showManualIni && (
              <div className="px-3.5 pb-3.5 pt-2 border-t border-line space-y-2">
                <p className="text-[11.5px] text-fg-muted">
                  {zh
                    ? '仅用于从其他 Linux 服务器迁移 Python keyring_pass.cfg 文件内容，一般桌面用户无需填写。'
                    : 'Only needed when migrating a Python keyring_pass.cfg file from another Linux server.'}
                </p>
                <textarea
                  id="transfer-ini"
                  rows={3}
                  value={rawIniFallback}
                  onChange={(e) => setRawIniFallback(e.target.value)}
                  placeholder={'[google_2Dcolab_2Dcli]\noauth_5ftoken = eyJ...'}
                  className="ui-input h-auto py-2.5 ch-num resize-y"
                />
              </div>
            )}
          </div>

          {importOptions}
        </>
      )}

      {/* TAB 2: `gcloud` ADC / raw JSON */}
      {tab === 'json' && (
        <>
          <FilePickerWell
            icon={<Upload />}
            accept=".json,application/json"
            onChange={(e) => handleFileDrop(e, setJsonPayload)}
          >
            {zh
              ? '点击选择 Google Cloud 凭证文件 (JSON) 或拖入批量凭证'
              : 'Click to load a Google Cloud ADC JSON or batch credential file'}
          </FilePickerWell>

          <textarea
            rows={5}
            value={jsonPayload}
            aria-label={zh ? '凭证 JSON' : 'Credential JSON'}
            onChange={(e) => setJsonPayload(e.target.value)}
            placeholder={`{\n  "type": "authorized_user",\n  "client_id": "764086051850-...",\n  "client_secret": "...",\n  "refresh_token": "1//0g..."\n}`}
            className="ui-input h-auto py-2.5 ch-num resize-y"
          />

          {importOptions}
        </>
      )}

      {/* TAB 3: `.chvault` AES-256-GCM bundle */}
      {tab === 'vault' && (
        <>
          <SegmentedTabs<'export' | 'import'>
            size="sm"
            aria-label=".chvault"
            value={vaultMode}
            onChange={setVaultMode}
            options={[
              {
                value: 'export',
                label: zh ? '导出账号池' : 'Export',
                count: accounts.length,
              },
              { value: 'import', label: zh ? '跨服恢复导入' : 'Import' },
            ]}
          />

          {vaultMode === 'export' ? (
            <>
              <InsetWell>
                <div className="space-y-3.5">
                  <SwitchRow
                    label={
                      zh ? 'AES-256-GCM + PBKDF2 口令加密' : 'AES-256-GCM + PBKDF2 Encryption'
                    }
                    description={zh ? '强烈推荐开启' : 'Strongly recommended'}
                    checked={encryptVault}
                    onChange={setEncryptVault}
                  />
                  <SwitchRow
                    label={zh ? '同时打包绑定的代理配置' : 'Include Bound Proxies'}
                    description={
                      zh ? 'HTTP / SOCKS5 代理池定义随凭证一并迁移' : 'Ships HTTP / SOCKS5 proxy definitions with the bundle'
                    }
                    checked={includeProxies}
                    onChange={setIncludeProxies}
                  />
                </div>
              </InsetWell>

              {encryptVault && (
                <Field
                  label={zh ? '设置跨服保险箱解密口令' : 'Vault Encryption Passphrase'}
                  htmlFor="vault-passphrase-export"
                >
                  <input
                    id="vault-passphrase-export"
                    type="password"
                    value={passphrase}
                    onChange={(e) => setPassphrase(e.target.value)}
                    placeholder={zh ? '输入至少 6 位高强度口令…' : 'Enter passphrase (>= 6 chars)…'}
                    className="ui-input ch-num"
                  />
                </Field>
              )}
            </>
          ) : (
            <>
              <FilePickerWell
                icon={<Lock />}
                accept=".chvault,.json"
                onChange={(e) => handleFileDrop(e, setVaultImportText)}
              >
                {zh ? '点击选择 .chvault 加密包文件' : 'Click to select a .chvault bundle file'}
              </FilePickerWell>

              <textarea
                rows={4}
                value={vaultImportText}
                aria-label={zh ? '.chvault 内容' : '.chvault payload'}
                onChange={(e) => setVaultImportText(e.target.value)}
                placeholder={zh ? '或在此粘贴 .chvault JSON 内容…' : 'Or paste .chvault JSON payload…'}
                className="ui-input h-auto py-2.5 ch-num resize-y"
              />

              <Field label={zh ? '.chvault 解密口令' : 'Decryption Passphrase'} htmlFor="vault-passphrase-import">
                <input
                  id="vault-passphrase-import"
                  type="password"
                  value={passphrase}
                  onChange={(e) => setPassphrase(e.target.value)}
                  placeholder={zh ? '输入 .chvault 解密口令…' : 'Decryption passphrase…'}
                  className="ui-input ch-num"
                />
              </Field>
            </>
          )}
        </>
      )}
    </DialogModal>
  );
}

/** Dashed file-picker well; the native input stays focusable for keyboard users. */
function FilePickerWell({
  icon,
  accept,
  onChange,
  children,
}: {
  icon: React.ReactNode;
  accept: string;
  onChange: (e: React.ChangeEvent<HTMLInputElement>) => void;
  children: React.ReactNode;
}) {
  return (
    <label className="ui-well relative flex flex-col items-center gap-2 px-4 py-5 text-center cursor-pointer border-dashed border-line-strong transition-colors hover:border-[var(--accent-border)] focus-within:border-[var(--accent)]">
      <span className="text-fg-muted [&>svg]:w-[18px] [&>svg]:h-[18px]">{icon}</span>
      <span className="text-[12.5px] font-medium text-fg-secondary">{children}</span>
      <input type="file" accept={accept} onChange={onChange} className="sr-only" />
    </label>
  );
}

function CommonImportOptions({
  proxies,
  defaultProxyId,
  setDefaultProxyId,
  defaultGroups,
  setDefaultGroups,
  conflictStrategy,
  setConflictStrategy,
}: {
  proxies: ProxyConfig[];
  defaultProxyId: string;
  setDefaultProxyId: (v: string) => void;
  defaultGroups: string;
  setDefaultGroups: (v: string) => void;
  conflictStrategy: ImportConflictStrategy;
  setConflictStrategy: (v: ImportConflictStrategy) => void;
}) {
  const { locale } = useI18n();
  const zh = locale === 'zh-CN';
  return (
    <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
      <Field label={zh ? '默认出口代理' : 'Default Proxy'} htmlFor="import-proxy">
        <select
          id="import-proxy"
          value={defaultProxyId}
          onChange={(e) => setDefaultProxyId(e.target.value)}
          className="ui-input ch-num"
        >
          <option value="">{zh ? '本机直连 (Direct)' : 'Direct'}</option>
          {proxies.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </select>
      </Field>

      <Field label={zh ? '归属分组' : 'Target Groups'} htmlFor="import-groups">
        <input
          id="import-groups"
          type="text"
          value={defaultGroups}
          onChange={(e) => setDefaultGroups(e.target.value)}
          className="ui-input ch-num"
        />
      </Field>

      <Field label={zh ? '重复邮箱冲突策略' : 'Conflict Strategy'} htmlFor="import-conflict">
        <select
          id="import-conflict"
          value={conflictStrategy}
          onChange={(e) => setConflictStrategy(e.target.value as ImportConflictStrategy)}
          className="ui-input ch-num"
        >
          <option value="update">{zh ? '更新刷新令牌' : 'Update Token'}</option>
          <option value="merge_groups">{zh ? '合并分组标签' : 'Merge Groups'}</option>
          <option value="skip">{zh ? '跳过已有邮箱' : 'Skip Existing'}</option>
        </select>
      </Field>
    </div>
  );
}

// ============================================================================
// Modal D — System & Environment Self-Test (`POST /api/v1/system/selftest`)
// ============================================================================

const SYSTEM_STEP_ORDER: {
  id: string;
  titleZh: string;
  titleEn: string;
  icon: React.ReactNode;
}[] = [
  {
    id: 'sqlite_vault',
    titleZh: '本地数据库与 AES-256-GCM 保险箱',
    titleEn: 'SQLite Store & AES-256-GCM Vault',
    icon: <Lock />,
  },
  {
    id: 'google_network',
    titleZh: 'Google 官方 API 网络连通性',
    titleEn: 'Google Official API Network Reachability',
    icon: <Wifi />,
  },
  {
    id: 'mcp_router',
    titleZh: 'MCP 协议服务与智能路由引擎',
    titleEn: 'MCP Server & Smart Router Engine',
    icon: <Cpu />,
  },
  {
    id: 'local_cli_scanner',
    titleZh: '本机 / WSL2 现有凭证只读扫描',
    titleEn: 'Local & WSL2 CLI Credential Read-Only Scan',
    icon: <FolderSearch />,
  },
];

function SystemSelfTestModal({
  onClose,
  onSwitchToScanImport,
}: {
  onClose: () => void;
  onSwitchToScanImport: () => void;
}) {
  const { locale } = useI18n();
  const zh = locale === 'zh-CN';

  const [running, setRunning] = useState(true);
  const [result, setResult] = useState<SystemSelfTestResult | null>(null);
  const [error, setError] = useState<string | null>(null);

  const executeSelfTest = useCallback(async () => {
    setRunning(true);
    setError(null);
    try {
      const res = await api.runSystemSelfTest();
      setResult(res);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'System self-test failed');
    } finally {
      setRunning(false);
    }
  }, []);

  useEffect(() => {
    void executeSelfTest();
  }, [executeSelfTest]);

  const stepMap = useMemo(() => {
    const m = new Map<string, VerifyStepResult>();
    for (const st of result?.steps ?? []) {
      m.set(st.id, st);
    }
    return m;
  }, [result]);

  const isProd = result?.mode !== 'demo';

  return (
    <DialogModal
      open
      onClose={onClose}
      size="xl"
      icon={<Activity />}
      title={zh ? '系统功能自检' : 'System Self-Test'}
      subtitle={
        zh
          ? '零副作用只读巡检：核验本地保险箱加密、Google 官方网络直连、MCP 路由引擎与本机凭证'
          : 'Zero-side-effect read-only diagnostics for local vault, Google official APIs, MCP router & local CLI credentials'
      }
      headerActions={
        <ActionButton
          variant="secondary"
          size="xs"
          icon={<RefreshCw />}
          loading={running}
          onClick={() => void executeSelfTest()}
          className="mr-1"
        >
          {zh ? '重新自检' : 'Re-run'}
        </ActionButton>
      }
      footer={
        <div className="flex items-center justify-between gap-2">
          <span className="text-[11.5px] text-fg-muted ch-num">
            {zh ? '零算力消耗 · 0.00 CU · 只读无副作用' : 'Zero compute cost · 0.00 CU · Read-only'}
          </span>
          <ActionButton variant="primary" onClick={onClose}>
            {zh ? '完成' : 'Done'}
          </ActionButton>
        </div>
      }
      className="space-y-4"
    >
      {/* Top runtime mode banner */}
      <InsetWell padding="sm">
        <div className="flex flex-wrap items-center justify-between gap-2.5">
          {result ? (
            <StatusPill
              tone={isProd ? 'emerald' : 'amber'}
              size="md"
              dot
              pulse={isProd && result.overall_ok}
              className="font-semibold"
            >
              {isProd
                ? zh
                  ? '真实生产模式（直连 Google 官方接口）'
                  : 'Real Production Mode (Direct Google Official APIs)'
                : zh
                  ? '演示沙盒模式'
                  : 'Demo Sandbox Mode'}
            </StatusPill>
          ) : (
            <StatusPill tone="neutral" size="md" dot>
              {zh ? '正在识别运行模式与上游连通性…' : 'Checking runtime mode & upstream connectivity…'}
            </StatusPill>
          )}

          {result && (
            <StatusPill tone={result.overall_ok ? 'emerald' : 'coral'} size="xs" mono>
              {result.overall_ok
                ? zh
                  ? '✓ 全部核心模块正常'
                  : '✓ All Checks Passed'
                : zh
                  ? '✕ 存在待排查异常'
                  : '✕ Issues Detected'}
            </StatusPill>
          )}
        </div>
      </InsetWell>

      {error && (
        <Notice tone="rose" icon={<AlertCircle />}>
          {error}
        </Notice>
      )}

      {/* 4 Ordered Diagnostic Step Rows */}
      <div className="space-y-2.5">
        {SYSTEM_STEP_ORDER.map((meta) => {
          const step = stepMap.get(meta.id);
          const title = step ? (zh ? step.title_zh : step.title_en) : zh ? meta.titleZh : meta.titleEn;

          return (
            <InsetWell key={meta.id} padding="sm" className="space-y-1.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2.5 min-w-0">
                  <span className="flex items-center justify-center w-7 h-7 rounded-lg bg-surface-2 border border-line-faint text-fg-secondary shrink-0 [&>svg]:w-3.5 [&>svg]:h-3.5">
                    {meta.icon}
                  </span>
                  <span className="text-[13px] font-semibold text-fg truncate">{title}</span>
                </div>

                <div className="flex items-center gap-1.5 shrink-0">
                  {step && (
                    <StatusPill tone="neutral" size="xs" mono>
                      {step.duration_ms} ms
                    </StatusPill>
                  )}

                  {!step && running ? (
                    <StatusPill tone="neutral" size="xs" icon={<Loader2 className="animate-spin" />}>
                      {zh ? '检测中…' : 'Checking…'}
                    </StatusPill>
                  ) : step?.status === 'ok' ? (
                    <StatusPill tone="emerald" size="xs">
                      {zh ? '✓ 正常' : '✓ OK'}
                    </StatusPill>
                  ) : step?.status === 'error' ? (
                    <StatusPill tone="coral" size="xs">
                      {zh ? '✕ 异常' : '✕ Error'}
                    </StatusPill>
                  ) : (
                    <StatusPill tone="neutral" size="xs">
                      {zh ? '已跳过' : 'Skipped'}
                    </StatusPill>
                  )}
                </div>
              </div>

              <div className="pl-[38px] space-y-1">
                <p className="text-[12.5px] leading-relaxed text-fg-secondary">
                  {step
                    ? step.summary
                    : zh
                      ? '正在执行本地与上游探针校验…'
                      : 'Running diagnostic probe…'}
                </p>
                {step?.detail && (
                  <div className="ch-num text-[11px] text-fg-muted break-all">{step.detail}</div>
                )}
              </div>
            </InsetWell>
          );
        })}
      </div>

      {/* Prominent 1-Click Local/WSL2 CLI Credential Discovery CTA */}
      {result && result.discovered_local_count > 0 && (
        <InsetWell
          padding="sm"
          className="space-y-2.5"
          style={{
            backgroundColor: 'var(--emerald-soft)',
            borderColor: 'var(--emerald-border)',
          }}
        >
          <div className="flex items-start gap-2.5">
            <ShieldCheck className="w-4 h-4 shrink-0 mt-0.5 text-[var(--emerald-text)]" />
            <div className="min-w-0 text-[12px] leading-relaxed text-fg-secondary">
              {zh
                ? '只读扫描发现本机 / WSL2 已有现成 Google Colab 登录钥匙串（未自动写入数据库），可前往预览并自主决定是否一键入池。'
                : 'Read-only scan detected authorized local/WSL2 Google Colab CLI credentials (zero auto-writes). Open the import preview to inspect.'}
            </div>
          </div>
          <ActionButton
            variant="primary"
            size="md"
            fullWidth
            icon={<FolderSearch />}
            onClick={onSwitchToScanImport}
          >
            {zh
              ? `发现 ${result.discovered_local_count} 个本机/WSL2 已授权 Colab CLI 凭证 · 去一键导入 ->`
              : `Found ${result.discovered_local_count} authorized local/WSL2 Colab CLI credential(s) · Import ->`}
          </ActionButton>
        </InsetWell>
      )}
    </DialogModal>
  );
}

// ============================================================================
// Modal E — Per-Account 4-Step Diagnostic & Optional Live Kernel Smoke Test
// ============================================================================

const ACCOUNT_DIAG_STEPS: {
  id: string;
  titleZh: string;
  titleEn: string;
  icon: React.ReactNode;
}[] = [
  {
    id: 'egress',
    titleZh: '网络与出口连通性',
    titleEn: 'Network & Egress Connectivity',
    icon: <Wifi />,
  },
  {
    id: 'oauth',
    titleZh: 'OAuth2 登录凭证与自动续期',
    titleEn: 'OAuth2 Credentials & Auto-Refresh',
    icon: <ShieldCheck />,
  },
  {
    id: 'quota',
    titleZh: 'Colab 官方实时额度与显卡权限',
    titleEn: 'Colab Live Quota & GPU Entitlements',
    icon: <Flame />,
  },
  {
    id: 'kernel_smoke',
    titleZh: '云端内核真机代码试跑',
    titleEn: 'Cloud Kernel Live Smoke Execution',
    icon: <Terminal />,
  },
];

const SMOKE_ACCELERATORS: { value: AcceleratorType; labelZh: string; labelEn: string }[] = [
  { value: 'CPU', labelZh: 'CPU（免费极速推荐）', labelEn: 'CPU (Free & Fast · Recommended)' },
  { value: 'T4', labelZh: 'T4', labelEn: 'T4' },
  { value: 'L4', labelZh: 'L4', labelEn: 'L4' },
  { value: 'G4', labelZh: 'G4', labelEn: 'G4' },
  { value: 'A100', labelZh: 'A100', labelEn: 'A100' },
];

function AccountDiagnosticModal({
  account,
  onClose,
  onRefresh,
}: {
  account: Account;
  onClose: () => void;
  onRefresh: () => void;
}) {
  const { locale, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const [checking, setChecking] = useState(true);
  const [smokeRunning, setSmokeRunning] = useState(false);
  const [smokeAccel, setSmokeAccel] = useState<AcceleratorType>('CPU');
  const [result, setResult] = useState<AccountVerifyResult | null>(null);
  const [error, setError] = useState<string | null>(null);

  const onRefreshRef = useRef(onRefresh);
  onRefreshRef.current = onRefresh;

  const runDiagnostic = useCallback(
    async (withKernelSmoke: boolean, accelerator?: AcceleratorType) => {
      if (withKernelSmoke) {
        setSmokeRunning(true);
      } else {
        setChecking(true);
      }
      setError(null);
      try {
        const res = await api.verifyAccount(account.id, {
          run_kernel_smoke: withKernelSmoke,
          accelerator: withKernelSmoke ? accelerator : undefined,
        });
        setResult(res);
        const quotaStep = res.steps.find((s) => s.id === 'quota');
        if (quotaStep?.status === 'ok' || res.account) {
          onRefreshRef.current();
        }
      } catch (err) {
        setError(err instanceof Error ? err.message : 'Account diagnostic failed');
      } finally {
        setChecking(false);
        setSmokeRunning(false);
      }
    },
    [account.id],
  );

  // Run fast 0.00 CU diagnostic immediately when opened.
  useEffect(() => {
    void runDiagnostic(false);
  }, [runDiagnostic]);

  const liveAccount = result?.account ?? account;

  const stepMap = useMemo(() => {
    const m = new Map<string, VerifyStepResult>();
    for (const st of result?.steps ?? []) {
      m.set(st.id, st);
    }
    return m;
  }, [result]);

  return (
    <DialogModal
      open
      onClose={onClose}
      size="xl"
      icon={<Activity />}
      title={zh ? '节点连通性与硬件自检' : 'Node Connectivity & Hardware Diagnostic'}
      subtitle={
        <span className="inline-flex flex-wrap items-center gap-1.5 align-middle">
          <span className="ch-num font-medium text-fg">
            {getAccountProvider(liveAccount) === 'colab'
              ? displayEmail(liveAccount.email)
              : getAccountPrimaryTitle(liveAccount, displayEmail)}
          </span>
          <PlatformProviderBadge account={liveAccount} />
          {getAccountProvider(liveAccount) === 'colab' && (
            <SubscriptionTierBadge tier={liveAccount.subscription_tier} />
          )}
          <AccountHealthBadge health={liveAccount.health} />
        </span>
      }
      headerActions={
        <ActionButton
          variant="secondary"
          size="xs"
          icon={<RefreshCw />}
          loading={checking && !smokeRunning}
          disabled={smokeRunning}
          onClick={() => void runDiagnostic(false)}
          className="mr-1"
        >
          {zh ? '重新自检' : 'Re-test'}
        </ActionButton>
      }
      footer={
        <div className="flex items-center justify-between gap-2">
          <span className="text-[11.5px] text-fg-muted ch-num">
            {result
              ? zh
                ? `总耗时 ${result.total_duration_ms} ms · 实时余额 ${formatCU(liveAccount.paid_cu_balance)} CU`
                : `Total ${result.total_duration_ms} ms · Live balance ${formatCU(liveAccount.paid_cu_balance)} CU`
              : zh
                ? '正在执行零算力连通自检 (0.00 CU)…'
                : 'Running zero-CU connectivity check (0.00 CU)…'}
          </span>
          <ActionButton variant="primary" onClick={onClose}>
            {zh ? '完成' : 'Done'}
          </ActionButton>
        </div>
      }
      className="space-y-4"
    >
      {error && (
        <Notice tone="rose" icon={<AlertCircle />}>
          {error}
        </Notice>
      )}

      {/* 4 Ordered Account Diagnostic Cards */}
      <div className="space-y-2.5">
        {ACCOUNT_DIAG_STEPS.map((meta, idx) => {
          const step = stepMap.get(meta.id);
          const isKernelStep = meta.id === 'kernel_smoke';
          const stepBusy = isKernelStep ? smokeRunning : checking && !result;

          return (
            <InsetWell key={meta.id} padding="sm" className="space-y-1.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2.5 min-w-0">
                  <span className="flex items-center justify-center w-7 h-7 rounded-lg bg-surface-2 border border-line-faint text-fg-secondary shrink-0 [&>svg]:w-3.5 [&>svg]:h-3.5">
                    {meta.icon}
                  </span>
                  <span className="text-[13px] font-semibold text-fg truncate">
                    {idx + 1}. {zh ? meta.titleZh : meta.titleEn}
                  </span>
                </div>

                <div className="flex items-center gap-1.5 shrink-0">
                  {step && step.duration_ms > 0 && !stepBusy && (
                    <StatusPill tone="neutral" size="xs" mono>
                      {step.duration_ms} ms
                    </StatusPill>
                  )}

                  {stepBusy ? (
                    <StatusPill tone="sky" size="xs" icon={<Loader2 className="animate-spin" />}>
                      {isKernelStep
                        ? zh
                          ? `正在分配 ${smokeAccel} 试跑…`
                          : `Running ${smokeAccel} smoke…`
                        : zh
                          ? '检测中…'
                          : 'Checking…'}
                    </StatusPill>
                  ) : step?.status === 'ok' ? (
                    <StatusPill tone="emerald" size="xs">
                      {zh ? '✓ 正常' : '✓ OK'}
                    </StatusPill>
                  ) : step?.status === 'error' ? (
                    <StatusPill tone="coral" size="xs">
                      {zh ? '✕ 异常' : '✕ Error'}
                    </StatusPill>
                  ) : isKernelStep ? (
                    <StatusPill tone="sky" size="xs">
                      {zh ? '默认跳过（零算力消耗）' : 'Skipped by default (0.00 CU)'}
                    </StatusPill>
                  ) : (
                    <StatusPill tone="neutral" size="xs">
                      {zh ? '已跳过' : 'Skipped'}
                    </StatusPill>
                  )}
                </div>
              </div>

              <div className="pl-[38px] space-y-1">
                <p className="text-[12.5px] leading-relaxed text-fg-secondary">
                  {stepBusy && isKernelStep
                    ? zh
                      ? `正在为该账号分配临时 ${smokeAccel} 实例并执行 Python 探针，执行完毕后立即自动释放…`
                      : `Allocating temporary ${smokeAccel} runtime, executing Python probe & auto-releasing…`
                    : step
                      ? step.summary
                      : zh
                        ? '正在校验网络出口、OAuth2 令牌与 Colab 官方实时额度…'
                        : 'Verifying network egress, OAuth2 token & Colab official quota…'}
                </p>
                {step?.detail && !stepBusy && (
                  <div className="ch-num text-[11px] text-fg-muted break-all">{step.detail}</div>
                )}
              </div>
            </InsetWell>
          );
        })}
      </div>

      {/* Optional Live Cloud Kernel Smoke Execution Box */}
      <InsetWell
        label={zh ? '需要实测分配云端环境跑代码吗？' : 'Want to allocate a live cloud runtime & run Python code?'}
        headerRight={
          <StatusPill tone="neutral" size="xs">
            {zh ? '测试完自动销毁 · 零残留' : 'Auto-teardown · Zero leak'}
          </StatusPill>
        }
        className="space-y-3.5"
      >
        <p className="text-[12px] leading-relaxed text-fg-secondary">
          {zh
            ? '定向在该账号上分配一台临时云端实例（ch-selftest-*），真机执行一行 Python 校验后立即销毁回收，杜绝后台残留扣费。'
            : 'Pins a temporary runtime (ch-selftest-*) to this account, runs a 1-line Python check, and immediately unassigns the VM with zero leftover billing.'}
        </p>

        <div className="flex flex-wrap gap-1.5" role="radiogroup" aria-label={zh ? '试跑加速卡类型' : 'Smoke test accelerator'}>
          {SMOKE_ACCELERATORS.map((opt) => {
            const active = smokeAccel === opt.value;
            return (
              <button
                key={opt.value}
                type="button"
                role="radio"
                aria-checked={active}
                disabled={smokeRunning || checking}
                onClick={() => setSmokeAccel(opt.value)}
                className={cn(
                  'rounded-full px-3 py-1 text-xs ch-num font-semibold border transition-colors cursor-pointer disabled:opacity-50',
                  active
                    ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                    : 'bg-surface-2 text-fg-secondary border-line hover:text-fg hover:border-line-strong',
                )}
              >
                {zh ? opt.labelZh : opt.labelEn}
              </button>
            );
          })}
        </div>

        <ActionButton
          variant="primary"
          size="md"
          fullWidth
          icon={<Zap />}
          loading={smokeRunning}
          disabled={checking}
          onClick={() => void runDiagnostic(true, smokeAccel)}
        >
          {zh
            ? '实测分配云端内核跑 Python 并自动释放'
            : 'Allocate Cloud Kernel, Run Python & Auto-Release'}
        </ActionButton>

        {result?.kernel_stdout && (
          <div className="rounded-xl border border-line-strong bg-[#18181B] text-[#F4F4F5] p-3.5 space-y-2">
            <div className="flex items-center justify-between gap-2 text-[11px] text-[#A1A1AA] ch-num">
              <span className="inline-flex items-center gap-1.5">
                <Terminal className="w-3.5 h-3.5 text-[var(--emerald)]" />
                <span>python3 · kernel stdout</span>
              </span>
              <StatusPill tone="emerald" size="xs" mono>
                {zh ? '已自动释放 · 0 残留' : 'Auto-released · 0 leak'}
              </StatusPill>
            </div>
            <pre className="ch-num text-[12px] leading-relaxed text-[#E4E4E7] whitespace-pre-wrap break-all m-0">
              {result.kernel_stdout}
            </pre>
          </div>
        )}
      </InsetWell>
    </DialogModal>
  );
}

export default AccountPoolPage;
