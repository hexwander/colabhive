import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  Check,
  Clock,
  Cloud,
  Copy,
  Cpu,
  Flame,
  HardDrive,
  Link2,
  Loader2,
  Lock,
  Play,
  Server,
  ShieldAlert,
  Sparkles,
  Square,
  Terminal,
  Users,
  X,
  Zap,
} from 'lucide-react';
import type {
  AcceleratorType,
  Account,
  AppInstance,
  AppLaunchRequest,
  AppModelOption,
  AppTemplate,
  RuntimeSession,
} from '../../types';
import { api, formatCU, formatHours, useColabHiveEvents } from '../../lib/api';
import { isDemoSiteMode } from '../../lib/demoSiteAdapter';
import { usePolling } from '../../lib/usePolling';
import {
  describeSessionReuseBlockReason,
  generateLaunchOpId,
  getReusableSessionTag,
  partitionLiveSessionsForReuse,
} from '../../lib/reusableSessions';
import {
  filterSupportedPoolAccounts,
  formatSSHGpuSummaryPill,
  getAccountPrimaryTitle,
  getAccountProvider,
  getSSHSlotCounts,
  isAccountHealthCritical,
  isExternalProviderAccount,
  isSSHAccount,
  shortenGPUModelName,
} from '../../lib/providers';
import { formatFriendlyAppError } from '../../lib/friendlyErrors';
import { useI18n } from '../../i18n';
import { PlatformProviderBadge } from '../layout/telemetryUi';
import { SSHSlotPicker } from '../providers/SSHSlotPicker';
import {
  ActionButton,
  InsetWell,
  SlideOver,
  StatusPill,
  Switch,
  cn,
  type SemanticTone,
} from './primitives';

export interface LaunchGpuOption {
  accelerator: AcceleratorType;
  label: string;
  vramLabel: string;
  vramGb: number;
  freeTier: boolean;
  defaultBurnCuHr: number;
}

export const LAUNCH_GPU_OPTIONS: LaunchGpuOption[] = [
  {
    accelerator: 'T4',
    label: 'T4',
    vramLabel: '16GB',
    vramGb: 16,
    freeTier: true,
    defaultBurnCuHr: 1.96,
  },
  {
    accelerator: 'L4',
    label: 'L4',
    vramLabel: '24GB',
    vramGb: 24,
    freeTier: false,
    defaultBurnCuHr: 4.52,
  },
  {
    accelerator: 'A100',
    label: 'A100',
    vramLabel: '40/80GB',
    vramGb: 40,
    freeTier: false,
    defaultBurnCuHr: 8.88,
  },
  {
    accelerator: 'G4',
    label: 'G4 Blackwell',
    vramLabel: '96GB',
    vramGb: 96,
    freeTier: false,
    defaultBurnCuHr: 9.66,
  },
  {
    accelerator: 'H100',
    label: 'H100',
    vramLabel: '80GB',
    vramGb: 80,
    freeTier: false,
    defaultBurnCuHr: 12.5,
  },
  {
    accelerator: 'CPU',
    label: 'CPU',
    vramLabel: '0GB',
    vramGb: 0,
    freeTier: true,
    defaultBurnCuHr: 0.74,
  },
];

export const IDLE_SHUTDOWN_PRESETS = [30, 45, 60] as const;

export function getGpuOptionMeta(acc: AcceleratorType | undefined): LaunchGpuOption {
  return (
    LAUNCH_GPU_OPTIONS.find((g) => g.accelerator === acc) ?? {
      accelerator: acc ?? 'T4',
      label: acc ?? 'GPU',
      vramLabel: '16GB',
      vramGb: 16,
      freeTier: acc === 'T4' || acc === 'CPU',
      defaultBurnCuHr: 1.96,
    }
  );
}

export interface SessionVramInfo {
  perGpuGb: number;
  totalGb: number;
  gpuCount: number;
  fromTelemetry: boolean;
  label: string;
}

/**
 * Derives actual VRAM capacity from `sess.resources.gpus` telemetry (e.g. A100-80GB or
 * multi-GPU SSH nodes), keeping per-GPU capacity distinct from aggregate VRAM so model
 * fit checks do not falsely warn on 80GB A100s or mislead on multi-GPU hosts.
 */
export function getSessionVramInfo(sess: RuntimeSession, zh: boolean): SessionVramInfo {
  const validGpus = (sess.resources?.gpus ?? []).filter(
    (g) => typeof g.memory_total_bytes === 'number' && g.memory_total_bytes > 0,
  );
  if (validGpus.length > 0) {
    const perGpuBytes = Math.min(...validGpus.map((g) => g.memory_total_bytes));
    const totalBytes = validGpus.reduce((sum, g) => sum + g.memory_total_bytes, 0);
    const perGpuGb = Math.max(1, Math.round(perGpuBytes / (1024 ** 3)));
    const totalGb = Math.max(perGpuGb, Math.round(totalBytes / (1024 ** 3)));
    const gpuCount = validGpus.length;
    const label =
      gpuCount > 1
        ? zh
          ? `${gpuCount}× ${perGpuGb}GB（总 ${totalGb}GB）`
          : `${gpuCount}× ${perGpuGb}GB (${totalGb}GB total)`
        : `${perGpuGb}GB`;
    return { perGpuGb, totalGb, gpuCount, fromTelemetry: true, label };
  }
  const fallback = getGpuOptionMeta(sess.accelerator);
  return {
    perGpuGb: fallback.vramGb,
    totalGb: fallback.vramGb,
    gpuCount: 1,
    fromTelemetry: false,
    label: fallback.vramLabel,
  };
}

export interface VramMatchInfo {
  status: 'ok' | 'tight' | 'insufficient';
  tone: SemanticTone;
  label: string;
}

/** Calculates live VRAM fit status from selected GPU capacity vs model required VRAM. */
export function getVramMatchInfo(
  gpuVramGb: number,
  requiredVramGb: number,
  zh: boolean,
): VramMatchInfo {
  if (requiredVramGb <= 0) {
    return {
      status: 'ok',
      tone: 'emerald',
      label: zh ? '✅ 显存充足' : '✅ Ready',
    };
  }
  if (gpuVramGb < requiredVramGb) {
    return {
      status: 'insufficient',
      tone: 'coral',
      label: zh ? '❌ 显存不足' : '❌ Too Small',
    };
  }
  if (gpuVramGb - requiredVramGb < 4) {
    return {
      status: 'tight',
      tone: 'amber',
      label: zh ? '⚠️ 显存偏紧' : '⚠️ Tight VRAM',
    };
  }
  return {
    status: 'ok',
    tone: 'emerald',
    label: zh ? '✅ 显存充足' : '✅ Plenty VRAM',
  };
}

/** Filters all v1.2 first-class executable GPU accounts (`colab`, `ssh`). */
export function filterExecutableAccounts(accounts: Account[]): Account[] {
  return filterSupportedPoolAccounts(accounts);
}

/** Backwards-compatible export alias returning all v1.2 executable providers. */
export function filterExecutableColabAccounts(accounts: Account[]): Account[] {
  return filterExecutableAccounts(accounts);
}

/** Formats remaining quota or multi-GPU free slots for any executable provider. */
export function formatColabAccountQuotaHint(
  acc: Account,
  gpu: AcceleratorType,
  zh: boolean,
): string {
  const prov = getAccountProvider(acc);
  if (prov === 'ssh') {
    return formatSSHGpuSummaryPill(acc, zh);
  }

  const meta = getGpuOptionMeta(gpu);
  if (acc.subscription_tier === 'FREE' && acc.paid_cu_balance <= 0) {
    const freeCu = Math.max(0, acc.free_quota?.remaining_free_cu ?? 0);
    if (gpu === 'T4' || gpu === 'CPU') {
      return freeCu > 0
        ? zh
          ? `免费卡窗口 · 剩 ~${formatCU(freeCu, 1)} CU`
          : `Free window · ~${formatCU(freeCu, 1)} CU`
        : zh
          ? '免费档 · 动态 T4 窗口'
          : 'Free tier · Dynamic T4';
    }
    return zh ? '免费档（仅限 T4 / CPU）' : 'Free tier (T4 / CPU only)';
  }

  const usableCu = acc.is_contributor ? acc.schedulable_cu : acc.paid_cu_balance;
  const burnRate =
    acc.gpu_entitlements?.[gpu]?.calibrated_burn_rate ||
    acc.gpu_equivalence?.[gpu]?.burn_rate_cu_hr ||
    meta.defaultBurnCuHr;
  const estHours = burnRate > 0 ? Math.max(0, usableCu / burnRate) : 0;
  return `${formatCU(usableCu, 1)} CU · ≈ ${formatHours(estHours)} ${gpu}`;
}

export function validateCustomModelDownloadUrl(
  raw: string,
  zh: boolean,
): { ok: true; url: string } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return {
      ok: false,
      error: zh
        ? '请粘贴 Hugging Face 或 CivitAI 模型直链（https://huggingface.co/... 或 https://civitai.com/...）'
        : 'Paste a direct Hugging Face or CivitAI model URL',
    };
  }
  if (/[\s;&|$`()<>'"\\!]/.test(trimmed)) {
    return {
      ok: false,
      error: zh
        ? '链接包含不允许的空格或特殊字符，请检查后重试'
        : 'URL contains disallowed whitespace or shell characters',
    };
  }
  try {
    const u = new URL(trimmed);
    const host = u.hostname.toLowerCase();
    const validHost =
      host === 'huggingface.co' ||
      host.endsWith('.huggingface.co') ||
      host === 'civitai.com' ||
      host.endsWith('.civitai.com');
    if (u.protocol !== 'https:' || !validHost || u.username || u.password) {
      return {
        ok: false,
        error: zh
          ? '仅支持 https://huggingface.co/... 或 https://civitai.com/... 官方下载链接'
          : 'Only https://huggingface.co/... or https://civitai.com/... URLs are supported',
      };
    }
    if (!u.pathname || u.pathname === '/') {
      return {
        ok: false,
        error: zh
          ? '请输入指向具体模型权重文件的完整下载路径'
          : 'Enter a full path to a model weight file',
      };
    }
    return { ok: true, url: trimmed };
  } catch {
    return {
      ok: false,
      error: zh ? '链接格式无效，请以 https:// 开头' : 'Invalid URL format (must start with https://)',
    };
  }
}

function formatModelVramBadge(opt: AppModelOption, zh: boolean): string {
  const idLower = opt.id.toLowerCase();
  if (idLower === 'blank') {
    return zh ? `0 GB 空白 · 需 ${opt.min_vram_gb}GB 显存` : `0 GB blank · ${opt.min_vram_gb}GB VRAM`;
  }
  if (opt.min_vram_gb <= 0) {
    return zh ? '0 GB 预载' : '0 GB preload';
  }
  const dlPart =
    opt.est_download_gb && opt.est_download_gb > 0
      ? zh
        ? `约 ${opt.est_download_gb.toFixed(0)} GB`
        : `~${opt.est_download_gb.toFixed(0)} GB`
      : '';
  const wfPart = opt.has_verified_workflow ? (zh ? ' · 自带工作流' : ' · Workflow ready') : '';
  if (dlPart) {
    return zh
      ? `${dlPart} · 需 ${opt.min_vram_gb}GB 显存${wfPart}`
      : `${dlPart} · ${opt.min_vram_gb}GB VRAM${wfPart}`;
  }
  if (idLower === 'minimax-h3' || idLower === 'ltx-2.5' || idLower === 'wan-2.2' || idLower === 'image-pack') {
    return zh ? `界面按需拉取 · 需 ${opt.min_vram_gb}GB 显存` : `On-demand in UI · ${opt.min_vram_gb}GB VRAM`;
  }
  return zh ? `需 ${opt.min_vram_gb} GB 显存` : `${opt.min_vram_gb} GB VRAM`;
}

export interface AppLaunchDrawerProps {
  open: boolean;
  template: AppTemplate | null;
  accounts: Account[];
  /** Optional pre-selected GPU session ID (e.g. from Workbench Grab Queue 1-click deploy). */
  initialSessionId?: string | null;
  /** Session IDs currently bound to active App Store instances (excluded from reuse). */
  busyAppSessionIds?: string[];
  defaultAutoResume?: boolean;
  launching?: boolean;
  launchingInstance?: AppInstance | null;
  launchError?: string | null;
  cancelingLaunch?: boolean;
  isCloudMode?: boolean;
  onClose: () => void;
  onConfirm: (req: AppLaunchRequest) => Promise<void> | void;
  onCancelLaunch?: (instanceId: string, launchOpId?: string) => Promise<void> | void;
}

const CUSTOM_MODEL_SENTINEL = '__custom_model_url__';
const QUEUE_WAIT_PRESETS_MIN = [5, 10, 20] as const;

type ReuseCapabilityState = 'loading' | 'supported' | 'unsupported' | 'error';

export function AppLaunchDrawer({
  open,
  template,
  accounts,
  initialSessionId = null,
  busyAppSessionIds = [],
  defaultAutoResume = true,
  launching = false,
  launchingInstance = null,
  launchError = null,
  cancelingLaunch = false,
  isCloudMode = false,
  onClose,
  onConfirm,
  onCancelLaunch,
}: AppLaunchDrawerProps) {
  const { locale, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const modelOptions = useMemo(() => template?.model_options ?? [], [template]);
  const colabAccounts = useMemo(() => filterExecutableAccounts(accounts), [accounts]);
  const externalReadyCount = useMemo(
    () =>
      colabAccounts.filter(
        (a) =>
          isExternalProviderAccount(a) &&
          a.enabled &&
          !isAccountHealthCritical(a.health),
      ).length,
    [colabAccounts],
  );

  const [selectedModelKey, setSelectedModelKey] = useState<string>('');
  const [customModelUrl, setCustomModelUrl] = useState<string>('');
  const [selectedGpu, setSelectedGpu] = useState<AcceleratorType>('T4');
  const [selectedAccountId, setSelectedAccountId] = useState<string>('');
  const [allocationMode, setAllocationMode] = useState<'reuse' | 'new'>('new');
  const [requestedReuseSessionId, setRequestedReuseSessionId] = useState<string | null>(null);
  const [liveSessions, setLiveSessions] = useState<RuntimeSession[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState<boolean>(false);
  const [sessionsLoadError, setSessionsLoadError] = useState<string | null>(null);
  const [reuseCapabilityState, setReuseCapabilityState] = useState<ReuseCapabilityState>('loading');
  const [sshSlotMode, setSshSlotMode] = useState<'auto' | 'manual'>('auto');
  const [selectedGpuIndices, setSelectedGpuIndices] = useState<number[]>([]);
  const [allowExternalFallback, setAllowExternalFallback] = useState<boolean>(false);
  const [maxPriceUsdHr, setMaxPriceUsdHr] = useState<string>('1.50');
  const [idleMinutes, setIdleMinutes] = useState<number>(45);
  const [launchMode, setLaunchMode] = useState<'headless' | 'native_webui'>('headless');
  const [queueRetryEnabled, setQueueRetryEnabled] = useState<boolean>(false);
  const [queueMaxWaitMin, setQueueMaxWaitMin] = useState<number>(10);
  const [autoFallback, setAutoFallback] = useState<boolean>(false);
  const [onSessionLost, setOnSessionLost] = useState<'ask' | 'stop' | 'auto_resume'>('ask');
  const [ignoreVramWarning, setIgnoreVramWarning] = useState<boolean>(false);
  const [showDrawerLogs, setShowDrawerLogs] = useState<boolean>(false);
  const [launchElapsedSec, setLaunchElapsedSec] = useState<number>(0);
  const [copiedLogs, setCopiedLogs] = useState<boolean>(false);
  const logBoxRef = useRef<HTMLDivElement | null>(null);
  const draftKeyRef = useRef<string>('');
  const userTouchedGpuRef = useRef<boolean>(false);
  const sessionFetchSeqRef = useRef<number>(0);
  const mountedRef = useRef<boolean>(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const launchLogs = launchingInstance?.deploy_logs ?? [];

  useEffect(() => {
    if (!launching) {
      setLaunchElapsedSec(0);
      return;
    }
    const baseMs = launchingInstance?.started_at ? Date.parse(launchingInstance.started_at) : Date.now();
    const startMs = Number.isFinite(baseMs) ? baseMs : Date.now();
    setLaunchElapsedSec(Math.max(0, Math.floor((Date.now() - startMs) / 1000)));
    const id = window.setInterval(() => {
      setLaunchElapsedSec(Math.max(0, Math.floor((Date.now() - startMs) / 1000)));
    }, 1000);
    return () => window.clearInterval(id);
  }, [launching, launchingInstance?.started_at]);

  useEffect(() => {
    if (!logBoxRef.current) return;
    logBoxRef.current.scrollTop = logBoxRef.current.scrollHeight;
  }, [launchLogs.length]);

  const busySessionIdSet = useMemo(() => new Set(busyAppSessionIds), [busyAppSessionIds]);

  const refreshLiveSessionsAndHealth = useCallback(
    async (markLoading: boolean, initialPin?: string | null) => {
      const seq = ++sessionFetchSeqRef.current;
      if (markLoading) {
        setSessionsLoading(true);
        setSessionsLoadError(null);
        setReuseCapabilityState(isDemoSiteMode() ? 'supported' : 'loading');
      }

      const [sessRes, healthRes] = await Promise.allSettled([
        api.listSessions(),
        api.getHealth(),
      ]);

      if (!mountedRef.current || seq !== sessionFetchSeqRef.current) return;

      if (sessRes.status === 'fulfilled') {
        const safe = Array.isArray(sessRes.value) ? sessRes.value : [];
        setLiveSessions(safe);
        setSessionsLoadError(null);
        if (initialPin && !userTouchedGpuRef.current) {
          const { reusable } = partitionLiveSessionsForReuse(safe, busySessionIdSet);
          const matched = reusable.find((s) => s.id === initialPin);
          if (matched?.accelerator) {
            setSelectedGpu(matched.accelerator);
          }
        }
      } else {
        const errMsg =
          sessRes.reason instanceof Error ? sessRes.reason.message : String(sessRes.reason || 'Failed to load sessions');
        setSessionsLoadError(errMsg);
      }

      if (isDemoSiteMode()) {
        setReuseCapabilityState('supported');
      } else if (healthRes.status === 'fulfilled' && healthRes.value) {
        setReuseCapabilityState(
          healthRes.value.supports_app_session_reuse === true ? 'supported' : 'unsupported',
        );
      } else {
        setReuseCapabilityState('error');
      }

      if (markLoading) {
        setSessionsLoading(false);
      }
    },
    [busySessionIdSet],
  );

  // Reset defaults ONLY when drawer opens or switches template.id (never on background template object updates)
  const templateId = template?.id ?? '';
  useEffect(() => {
    if (!open || !template) {
      draftKeyRef.current = '';
      return;
    }
    const nextDraftKey = `${template.id}`;
    if (draftKeyRef.current === nextDraftKey) {
      return;
    }
    draftKeyRef.current = nextDraftKey;
    userTouchedGpuRef.current = false;

    const firstOpt = template.model_options?.[0];
    const cleanPin = initialSessionId?.trim() || null;
    setSelectedModelKey(firstOpt ? firstOpt.id : '');
    setCustomModelUrl('');
    setSelectedGpu(firstOpt?.recommended_gpu ?? template.recommended_gpu ?? 'T4');
    setSelectedAccountId('');
    setAllocationMode(cleanPin ? 'reuse' : 'new');
    setRequestedReuseSessionId(cleanPin);
    setLiveSessions([]);
    setSshSlotMode('auto');
    setSelectedGpuIndices([]);
    setAllowExternalFallback(false);
    setMaxPriceUsdHr('1.50');
    setIdleMinutes(45);
    setLaunchMode(template.media_api_base ? 'headless' : 'native_webui');
    setQueueRetryEnabled(false);
    setQueueMaxWaitMin(10);
    setAutoFallback(false);
    const initGpu = firstOpt?.recommended_gpu ?? template.recommended_gpu ?? 'T4';
    const isFlagship = initGpu === 'H100' || initGpu === 'G4' || initGpu === 'A100';
    setOnSessionLost(cleanPin || isFlagship ? 'ask' : defaultAutoResume ? 'auto_resume' : 'stop');
    setIgnoreVramWarning(false);
    setShowDrawerLogs(false);

    void refreshLiveSessionsAndHealth(true, cleanPin);
  }, [open, templateId, template, initialSessionId, refreshLiveSessionsAndHealth]);

  // Keep liveSessions fresh on WS session_updated and light 5s poll while drawer is open & idle
  useColabHiveEvents(
    (evt) => {
      if (evt.type === 'session_updated') {
        void refreshLiveSessionsAndHealth(false);
      }
    },
    open && !launching,
  );

  usePolling(
    () => refreshLiveSessionsAndHealth(false),
    {
      intervalMs: 5000,
      enabled: open && !launching,
      visibleOnly: true,
      immediate: false,
    },
  );

  const { reusable: reusableSessions, agentLockedCount } = useMemo(
    () => partitionLiveSessionsForReuse(liveSessions, busySessionIdSet),
    [liveSessions, busySessionIdSet],
  );

  const isReuseMode = allocationMode === 'reuse';
  const matchedLiveReuseSession = useMemo(
    () =>
      isReuseMode && requestedReuseSessionId
        ? liveSessions.find((s) => s.id === requestedReuseSessionId) ?? null
        : null,
    [isReuseMode, liveSessions, requestedReuseSessionId],
  );
  const selectedReusableSession = useMemo(
    () =>
      isReuseMode && requestedReuseSessionId
        ? reusableSessions.find((s) => s.id === requestedReuseSessionId) ?? null
        : null,
    [isReuseMode, reusableSessions, requestedReuseSessionId],
  );

  // Fail-closed capability gate (AGY-01): require strict confirmed capability in reuse mode
  const supportsSessionReuse = isDemoSiteMode()
    ? true
    : reuseCapabilityState === 'supported'
      ? true
      : reuseCapabilityState === 'unsupported'
        ? false
        : null;
  const reuseBlockedByCapability = isReuseMode && supportsSessionReuse !== true;
  const reuseBlockedByUnresolvedSession = isReuseMode && !selectedReusableSession;

  const isCustomModel =
    Boolean(template?.supports_custom_model_url) && selectedModelKey === CUSTOM_MODEL_SENTINEL;

  const activeModelOption = useMemo(
    () => (isCustomModel ? null : modelOptions.find((m) => m.id === selectedModelKey) ?? modelOptions[0] ?? null),
    [isCustomModel, modelOptions, selectedModelKey],
  );

  const requiredVramGb = isCustomModel
    ? Math.max(12, template?.min_vram_gb ?? 12)
    : activeModelOption?.min_vram_gb ?? template?.min_vram_gb ?? 0;

  const recommendedGpu: AcceleratorType = isCustomModel
    ? 'L4'
    : activeModelOption?.recommended_gpu ?? template?.recommended_gpu ?? 'T4';

  const customUrlValidation = useMemo(() => {
    if (!isCustomModel) return null;
    return validateCustomModelDownloadUrl(customModelUrl, zh);
  }, [isCustomModel, customModelUrl, zh]);

  const selectedGpuMeta = getGpuOptionMeta(selectedGpu);
  const selectedSessionVram = useMemo(
    () => (selectedReusableSession ? getSessionVramInfo(selectedReusableSession, zh) : null),
    [selectedReusableSession, zh],
  );
  const effectiveVramGb = selectedSessionVram ? selectedSessionVram.perGpuGb : selectedGpuMeta.vramGb;
  const effectiveGpuLabel = selectedReusableSession
    ? `${selectedReusableSession.accelerator} (${selectedSessionVram?.label ?? selectedGpuMeta.vramLabel})`
    : `${selectedGpuMeta.label} (${selectedGpuMeta.vramLabel})`;
  const selectedVramMatch = getVramMatchInfo(effectiveVramGb, requiredVramGb, zh);

  // Count how many enabled Colab accounts appear eligible for each GPU
  const eligibleCountByGpu = useMemo(() => {
    const counts: Partial<Record<AcceleratorType, number>> = {};
    for (const opt of LAUNCH_GPU_OPTIONS) {
      let n = 0;
      for (const acc of colabAccounts) {
        if (!acc.enabled || isAccountHealthCritical(acc.health)) {
          continue;
        }
        const ent = acc.gpu_entitlements?.[opt.accelerator];
        const restricted = ent?.status === 'TIER_RESTRICTED' || ent?.status === 'INELIGIBLE';
        if (!restricted) n += 1;
      }
      counts[opt.accelerator] = n;
    }
    return counts;
  }, [colabAccounts]);

  const handleSelectModelOption = (nextKey: string) => {
    setSelectedModelKey(nextKey);
    setIgnoreVramWarning(false);
    // In reuse mode, never overwrite selectedGpu when switching model presets (AGY-12).
    if (isReuseMode) {
      return;
    }
    userTouchedGpuRef.current = true;
    if (nextKey === CUSTOM_MODEL_SENTINEL) {
      setSelectedGpu('L4');
      return;
    }
    const found = modelOptions.find((m) => m.id === nextKey);
    if (found?.recommended_gpu) {
      setSelectedGpu(found.recommended_gpu);
    }
  };

  const friendlyLaunchErr = useMemo(
    () => (launchError && !launching ? formatFriendlyAppError(launchError, zh) : null),
    [launchError, launching, zh],
  );

  if (!template) return null;

  const appDisplayName = zh ? template.name_zh || template.name : template.name || template.name_zh;
  const selectedAccount = colabAccounts.find((a) => a.id === selectedAccountId) ?? null;
  const selectedAccountProvider = selectedAccount ? getAccountProvider(selectedAccount) : null;
  const selectedSshSlots =
    selectedAccount && isSSHAccount(selectedAccount) ? getSSHSlotCounts(selectedAccount) : null;
  const parsedCapUsd = Number(maxPriceUsdHr);
  const effectiveCapUsd =
    Number.isFinite(parsedCapUsd) && parsedCapUsd > 0 ? parsedCapUsd : undefined;
  const manualGpuSuffix =
    selectedAccountProvider === 'ssh' && sshSlotMode === 'manual' && selectedGpuIndices.length > 0
      ? ` · GPU #${selectedGpuIndices.join(',#')}`
      : '';
  const accountSummaryText = selectedAccount
    ? `${getAccountPrimaryTitle(selectedAccount, displayEmail)}${manualGpuSuffix}`
    : zh
      ? '自动智能分配'
      : 'Auto-Route';

  const modelSummaryText = isCustomModel
    ? customUrlValidation?.ok
      ? `${zh ? '自定义权重' : 'Custom'} (${customUrlValidation.url.split('/').pop() || 'file'})`
      : zh
        ? '自定义模型链接'
        : 'Custom Model URL'
    : activeModelOption
      ? zh
        ? activeModelOption.name_zh || activeModelOption.name
        : activeModelOption.name || activeModelOption.name_zh
      : zh
        ? '默认运行环境'
        : 'Default Runtime';

  const sshManualEmptyBlocked =
    !isReuseMode &&
    selectedAccountProvider === 'ssh' &&
    sshSlotMode === 'manual' &&
    selectedGpuIndices.length === 0;
  const vramHardBlocked =
    selectedVramMatch.status === 'insufficient' && !ignoreVramWarning;

  const canSubmit =
    !launching &&
    !isCloudMode &&
    !reuseBlockedByCapability &&
    !reuseBlockedByUnresolvedSession &&
    !sshManualEmptyBlocked &&
    !vramHardBlocked &&
    (!isCustomModel || Boolean(customUrlValidation?.ok));

  const switchToNewAllocation = () => {
    userTouchedGpuRef.current = true;
    setAllocationMode('new');
    setRequestedReuseSessionId(null);
  };

  const handleSelectReusableSession = (sess: RuntimeSession | null) => {
    userTouchedGpuRef.current = true;
    if (!sess) {
      setAllocationMode('new');
      setRequestedReuseSessionId(null);
      return;
    }
    setAllocationMode('reuse');
    setRequestedReuseSessionId(sess.id);
    setSelectedGpu(sess.accelerator);
    setSelectedAccountId('');
    setQueueRetryEnabled(false);
    setAutoFallback(false);
    setOnSessionLost('ask');
    setIgnoreVramWarning(false);
  };

  const handleSelectAccount = (accId: string) => {
    userTouchedGpuRef.current = true;
    setAllocationMode('new');
    setRequestedReuseSessionId(null);
    setSelectedAccountId(accId);
    setSshSlotMode('auto');
    setSelectedGpuIndices([]);
    const found = colabAccounts.find((a) => a.id === accId);
    if (found && isSSHAccount(found)) {
      const slotTier = found.provider_meta?.gpu_slots?.[0]?.tier;
      if (slotTier) {
        setSelectedGpu(slotTier);
      } else {
        // 0-GPU CPU-only SSH host: automatically switch to CPU (P2-13).
        setSelectedGpu('CPU');
      }
    }
  };

  const toggleSshGpuIndex = (idx: number) => {
    setSelectedGpuIndices((prev) =>
      prev.includes(idx) ? prev.filter((x) => x !== idx) : [...prev, idx].sort((a, b) => a - b),
    );
  };

  const buildLaunchRequest = (overrides?: Partial<AppLaunchRequest>): AppLaunchRequest | null => {
    // Fail-closed invariant (XCODEX-01 & AGY-01): reuse mode NEVER emits a fresh allocation without session_id!
    if (isReuseMode) {
      if (!selectedReusableSession || supportsSessionReuse !== true) {
        return null;
      }
      const isFreeGpu =
        selectedReusableSession.accelerator === 'T4' || selectedReusableSession.accelerator === 'CPU';
      return {
        template_id: template.id,
        session_id: selectedReusableSession.id,
        launch_op_id: overrides?.launch_op_id ?? generateLaunchOpId(),
        preferred_gpu: selectedReusableSession.accelerator,
        strategy: isFreeGpu ? 'free-first' : 'waste-zero',
        selected_model_id: isCustomModel ? undefined : activeModelOption?.id || undefined,
        model_download_url: isCustomModel && customUrlValidation?.ok ? customUrlValidation.url : undefined,
        preferred_local_port: template.default_local_port,
        idle_auto_stop_min: idleMinutes,
        auto_resume_enabled: onSessionLost === 'auto_resume',
        on_session_lost: onSessionLost,
        ignore_vram_warning: ignoreVramWarning || undefined,
        launch_mode: template.media_api_base ? launchMode : undefined,
        auto_fallback: false,
        queue_retry_enabled: false,
      };
    }

    const isFreeGpu = selectedGpu === 'T4' || selectedGpu === 'CPU';
    const nextQueue = overrides?.queue_retry_enabled ?? queueRetryEnabled;
    const nextFallback = overrides?.auto_fallback ?? autoFallback;
    const useManualIndices =
      selectedAccountProvider === 'ssh' &&
      sshSlotMode === 'manual' &&
      selectedGpuIndices.length > 0;
    const sendCap = allowExternalFallback ? effectiveCapUsd : undefined;
    return {
      template_id: template.id,
      launch_op_id: overrides?.launch_op_id ?? generateLaunchOpId(),
      preferred_gpu: selectedGpu,
      account_id: selectedAccountId || undefined,
      provider: selectedAccountProvider ?? undefined,
      gpu_count: useManualIndices ? selectedGpuIndices.length : undefined,
      gpu_indices: useManualIndices ? selectedGpuIndices : undefined,
      max_price_usd_hr: sendCap,
      allow_external_fallback: allowExternalFallback ? true : undefined,
      strategy: isFreeGpu ? 'free-first' : 'waste-zero',
      selected_model_id: isCustomModel ? undefined : activeModelOption?.id || undefined,
      model_download_url: isCustomModel && customUrlValidation?.ok ? customUrlValidation.url : undefined,
      preferred_local_port: template.default_local_port,
      idle_auto_stop_min: idleMinutes,
      auto_resume_enabled: onSessionLost === 'auto_resume',
      on_session_lost: onSessionLost,
      ignore_vram_warning: ignoreVramWarning || undefined,
      launch_mode: template.media_api_base ? launchMode : undefined,
      auto_fallback: nextFallback,
      queue_retry_enabled: nextQueue,
      queue_max_wait_sec: nextQueue ? queueMaxWaitMin * 60 : undefined,
      ...overrides,
    };
  };

  const handleConfirmClick = () => {
    if (!canSubmit) return;
    const req = buildLaunchRequest();
    if (!req) return;
    void onConfirm(req);
  };

  const handleEnableQueueAndRetry = () => {
    // AGY-16: Never emit queue_retry_enabled while in reuse mode or silently strip session_id!
    if (!canSubmit || isReuseMode) return;
    setQueueRetryEnabled(true);
    const req = buildLaunchRequest({
      queue_retry_enabled: true,
      queue_max_wait_sec: queueMaxWaitMin * 60,
    });
    if (!req) return;
    void onConfirm(req);
  };

  const isActiveReuseDeployment = Boolean(
    isReuseMode &&
      (launching ||
        (launchingInstance &&
          launchingInstance.session_id &&
          launchingInstance.session_id === requestedReuseSessionId &&
          launchingInstance.state !== 'stopped' &&
          launchingInstance.state !== 'error')),
  );

  const unresolvedReuseMessage =
    isReuseMode && !selectedReusableSession && !isActiveReuseDeployment
      ? sessionsLoading
        ? zh
          ? `正在核验锁定显卡会话（${requestedReuseSessionId ?? ''}）状态，核验完成前已锁定提交以防误开新卡…`
          : `Verifying pinned GPU session (${requestedReuseSessionId ?? ''}); submit locked until confirmed...`
        : sessionsLoadError
          ? zh
            ? `暂时无法拉取在线显卡状态（${sessionsLoadError}）。为防止误开新卡，已锁定提交；可重试刷新或手动切换为新申请显卡。`
            : `Unable to verify live GPU sessions (${sessionsLoadError}). Blocked to prevent allocating a new GPU; retry or switch to new GPU explicitly.`
          : describeSessionReuseBlockReason(matchedLiveReuseSession, busySessionIdSet, zh)
      : null;

  const canCancelActiveLaunch = Boolean(
    launching &&
      launchingInstance?.id &&
      launchingInstance.state !== 'running' &&
      launchingInstance.state !== 'stopped' &&
      onCancelLaunch,
  );

  return (
    <SlideOver
      open={open}
      onClose={onClose}
      width="2xl"
      icon={<span className="text-[16px] leading-none">{template.icon || '🚀'}</span>}
      title={
        zh ? `启动 · ${appDisplayName}` : `Launch · ${appDisplayName}`
      }
      subtitle={
        zh
          ? '确认要加载的模型、目标显卡与掉线策略，所选即所得，不偷偷替换显卡。'
          : 'Confirm model preset, target GPU, and disconnect policy — no silent substitutions.'
      }
      className="space-y-5"
      footer={
        <div className="space-y-3">
          {/* Step 3 Crisp 1-Line Transparent Confirmation Summary */}
          <div
            className="rounded-xl border px-3.5 py-2.5 flex items-start gap-2.5 text-[12.5px] leading-relaxed"
            style={{
              backgroundColor:
                selectedVramMatch.status === 'insufficient'
                  ? 'var(--amber-soft)'
                  : 'var(--surface-1)',
              borderColor:
                selectedVramMatch.status === 'insufficient'
                  ? 'var(--amber-border)'
                  : 'var(--border-subtle)',
            }}
          >
            <Sparkles
              className="w-4 h-4 shrink-0 mt-0.5"
              style={{
                color:
                  selectedVramMatch.status === 'insufficient'
                    ? 'var(--amber-text)'
                    : 'var(--emerald-text)',
              }}
            />
            <div className="min-w-0 flex-1">
              <div className="font-semibold text-fg">
                {selectedReusableSession ? (
                  zh ? (
                    <>
                      即将 <span className="text-[var(--emerald-text)]">⚡ 0 秒复用已有实例</span>{' '}
                      <span className="ch-num text-[var(--emerald-text)]">
                        [{selectedReusableSession.accelerator}{' '}
                        {selectedSessionVram?.label ? `${selectedSessionVram.label} ` : ''}·{' '}
                        {selectedReusableSession.name} ·{' '}
                        {displayEmail(selectedReusableSession.account_email)}]
                      </span>{' '}
                      启动 <span>[{appDisplayName}]</span>，加载 <span>[{modelSummaryText}]</span>
                    </>
                  ) : (
                    <>
                      Reusing live session{' '}
                      <span className="ch-num text-[var(--emerald-text)]">
                        [{selectedReusableSession.accelerator}{' '}
                        {selectedSessionVram?.label ? `${selectedSessionVram.label} ` : ''}·{' '}
                        {selectedReusableSession.name}]
                      </span>{' '}
                      in 0s for <span>[{appDisplayName}]</span> ({modelSummaryText})
                    </>
                  )
                ) : isActiveReuseDeployment ? (
                  zh ? (
                    <>
                      正在 <span className="text-[var(--emerald-text)]">⚡ 复用目标实例</span>{' '}
                      <span className="ch-num text-[var(--emerald-text)]">
                        [{matchedLiveReuseSession?.accelerator || launchingInstance?.assigned_gpu || selectedGpuMeta.label} ·{' '}
                        {matchedLiveReuseSession?.name || requestedReuseSessionId || '—'}]
                      </span>{' '}
                      部署 <span>[{appDisplayName}]</span>，加载 <span>[{modelSummaryText}]</span>
                    </>
                  ) : (
                    <>
                      Deploying <span>[{appDisplayName}]</span> onto reused session{' '}
                      <span className="ch-num text-[var(--emerald-text)]">
                        [{matchedLiveReuseSession?.accelerator || launchingInstance?.assigned_gpu || selectedGpuMeta.label} ·{' '}
                        {matchedLiveReuseSession?.name || requestedReuseSessionId || '—'}]
                      </span>{' '}
                      ({modelSummaryText})
                    </>
                  )
                ) : isReuseMode ? (
                  zh ? (
                    <>
                      复用模式已锁定目标实例{' '}
                      <span className="ch-num text-[var(--amber-text)]">
                        [{requestedReuseSessionId ?? '—'}]
                      </span>
                      （未验证前不会自动新申请显卡）
                    </>
                  ) : (
                    <>
                      Reuse mode locked to session{' '}
                      <span className="ch-num text-[var(--amber-text)]">
                        [{requestedReuseSessionId ?? '—'}]
                      </span>{' '}
                      (will not allocate a new GPU)
                    </>
                  )
                ) : zh ? (
                  <>
                    即将使用{' '}
                    <span className="ch-num text-[var(--emerald-text)]">
                      [{selectedGpuMeta.label} {selectedGpuMeta.vramLabel} · {accountSummaryText}]
                    </span>{' '}
                    启动 <span>[{appDisplayName}]</span>，加载 <span>[{modelSummaryText}]</span>
                  </>
                ) : (
                  <>
                    Launching <span>[{appDisplayName}]</span> on{' '}
                    <span className="ch-num text-[var(--emerald-text)]">
                      [{selectedGpuMeta.label} {selectedGpuMeta.vramLabel} · {accountSummaryText}]
                    </span>{' '}
                    with <span>[{modelSummaryText}]</span>
                  </>
                )}
              </div>
              {reuseBlockedByCapability && (
                <div className="mt-1.5 rounded-lg border px-2.5 py-2 text-[11.5px] leading-relaxed space-y-1.5" style={{ backgroundColor: 'var(--amber-soft)', borderColor: 'var(--amber-border)', color: 'var(--amber-text)' }}>
                  <div>
                    {reuseCapabilityState === 'loading'
                      ? zh
                        ? '正在核验桌面端是否支持「复用已有实例」接口，核验通过前已锁定提交以防误开新卡…'
                        : 'Verifying daemon support for session reuse; submit is locked until confirmed...'
                      : reuseCapabilityState === 'error'
                        ? zh
                          ? '无法连接 /api/v1/health 核验复用能力。为防止旧版后端忽略 session_id 导致误开新卡，已锁定提交。'
                          : 'Could not verify session-reuse capability via /api/v1/health. Submit is blocked to prevent accidental fresh GPU allocation.'
                        : zh
                          ? '当前运行中的 ColabHive 桌面端尚未重启升级，暂未加载后端「复用已有实例」接口。为防止误开新卡，已锁定提交；请等现有任务空闲后重启一次新版桌面端，或手动切换为新申请显卡。'
                          : 'Running desktop daemon has not restarted onto the updated backend yet, so session reuse is unavailable. Restart ColabHive when idle, or explicitly switch to allocating a new GPU.'}
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    {reuseCapabilityState === 'error' && (
                      <button
                        type="button"
                        disabled={launching}
                        onClick={() => void refreshLiveSessionsAndHealth(true, requestedReuseSessionId)}
                        className="inline-flex items-center gap-1 px-2.5 py-0.5 rounded-full text-[11px] font-semibold bg-surface-2 border border-line text-fg cursor-pointer"
                      >
                        {zh ? '重试核验' : 'Retry check'}
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={launching}
                      onClick={switchToNewAllocation}
                      className="inline-flex items-center gap-1 px-2.5 py-0.5 rounded-full text-[11px] font-semibold bg-surface-2 border border-line text-fg cursor-pointer"
                    >
                      {zh ? '改用新卡重新分配' : 'Switch to new GPU'}
                    </button>
                  </div>
                </div>
              )}
              {unresolvedReuseMessage && (
                <div className="mt-1.5 rounded-lg border px-2.5 py-2 text-[11.5px] leading-relaxed space-y-1.5" style={{ backgroundColor: 'var(--amber-soft)', borderColor: 'var(--amber-border)', color: 'var(--amber-text)' }}>
                  <div>{unresolvedReuseMessage}</div>
                  <div className="flex flex-wrap items-center gap-2">
                    {!sessionsLoading && (
                      <button
                        type="button"
                        disabled={launching}
                        onClick={() => void refreshLiveSessionsAndHealth(true, requestedReuseSessionId)}
                        className="inline-flex items-center gap-1 px-2.5 py-0.5 rounded-full text-[11px] font-semibold bg-surface-2 border border-line text-fg cursor-pointer"
                      >
                        {zh ? '重新刷新显卡状态' : 'Refresh sessions'}
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={launching}
                      onClick={switchToNewAllocation}
                      className="inline-flex items-center gap-1 px-2.5 py-0.5 rounded-full text-[11px] font-semibold bg-surface-2 border border-line text-fg cursor-pointer"
                    >
                      {zh ? '改用新卡重新分配' : 'Switch to new GPU'}
                    </button>
                  </div>
                </div>
              )}
              {sshManualEmptyBlocked && (
                <div className="mt-1.5 text-[11.5px] font-medium text-[var(--amber-text)]">
                  {zh
                    ? '当前选择了「SSH 手动指定槽位」，但尚未勾选任何 GPU 编号。请至少勾选 1 张卡，或切回自动分配。'
                    : 'Manual SSH slot mode requires selecting at least 1 GPU index, or switch back to Auto.'}
                </div>
              )}
              {selectedVramMatch.status === 'insufficient' && !reuseBlockedByUnresolvedSession && (
                <div className="mt-1.5 space-y-1.5 text-[11.5px] text-[var(--amber-text)]">
                  <div>
                    {zh
                      ? `显存不兼容：${effectiveGpuLabel} 低于模型最低要求 (${requiredVramGb}GB)，建议换选 ${recommendedGpu} 或更大显存显卡。`
                      : `VRAM below minimum: ${effectiveGpuLabel} is under ${requiredVramGb}GB required. Pick ${recommendedGpu} or larger.`}
                  </div>
                  <label className="inline-flex items-center gap-2 cursor-pointer select-none text-fg">
                    <input
                      type="checkbox"
                      checked={ignoreVramWarning}
                      disabled={launching}
                      onChange={(e) => setIgnoreVramWarning(e.target.checked)}
                      className="rounded border-line"
                    />
                    <span>
                      {zh
                        ? '我已知晓可能显存不足（OOM），仍然强行启动'
                        : 'I understand this may OOM; launch anyway'}
                    </span>
                  </label>
                </div>
              )}
              {launching && (() => {
                const prog = launchingInstance?.progress;
                const stageIdx = prog?.stage_index ?? (
                  (launchingInstance?.progress_pct ?? 10) >= 90 ? 4
                  : (launchingInstance?.progress_pct ?? 10) >= 62 ? 3
                  : (launchingInstance?.progress_pct ?? 10) >= 45 ? 2
                  : 1
                );
                const stages = zh
                  ? ['① 拿卡', '② 装环境', '③ 下模型', '④ 校验']
                  : ['1 GPU', '2 Env', '3 Models', '4 Verify'];
                const assetSuffix =
                  prog?.asset_total && prog.asset_total > 0
                    ? ` (${prog.asset_index ?? 1}/${prog.asset_total})`
                    : '';
                const pctVal = Math.max(5, Math.min(99, Math.round(prog?.percent ?? launchingInstance?.progress_pct ?? 10)));
                return (
                <div className="mt-2 space-y-2">
                  <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
                    {stages.map((label, idx) => {
                      const num = idx + 1;
                      const done = num < stageIdx;
                      const active = num === stageIdx;
                      return (
                        <span
                          key={label}
                          className={cn(
                            'px-2 py-0.5 rounded-full border font-medium',
                            active
                              ? 'border-[var(--emerald-border)] bg-[var(--emerald-soft)] text-[var(--emerald-text)]'
                              : done
                                ? 'border-line-subtle bg-surface-2 text-fg-secondary'
                                : 'border-line-faint text-fg-muted opacity-70',
                          )}
                        >
                          {label}{active && num === 3 ? assetSuffix : ''}
                        </span>
                      );
                    })}
                  </div>
                  <div className="flex items-center justify-between gap-2 text-[11.5px] text-fg-secondary">
                    <div className="flex items-center gap-2 min-w-0">
                      <Loader2 className="w-3.5 h-3.5 animate-spin shrink-0 text-[var(--emerald)]" />
                      <span className="truncate font-medium text-fg">
                        {zh
                          ? prog?.message_zh || launchingInstance?.status_step_zh || '正在云端准备显卡与应用环境…'
                          : prog?.message || launchingInstance?.status_step || 'Preparing cloud GPU & app environment…'}
                      </span>
                    </div>
                    <span className="ch-num shrink-0 font-semibold text-fg-muted">
                      {pctVal}% ·{' '}
                      {String(Math.floor(launchElapsedSec / 60)).padStart(2, '0')}:
                      {String(launchElapsedSec % 60).padStart(2, '0')}
                    </span>
                  </div>
                  <div
                    className="h-1.5 w-full rounded-full overflow-hidden"
                    style={{ backgroundColor: 'var(--surface-3, rgba(120,113,108,0.16))' }}
                  >
                    <div
                      className="h-full rounded-full transition-[width] duration-500 ease-out"
                      style={{
                        width: `${Math.max(8, pctVal)}%`,
                        backgroundColor: 'var(--emerald)',
                      }}
                    />
                  </div>
                  <div
                    className="rounded-lg border overflow-hidden"
                    style={{ borderColor: 'var(--border-subtle)', backgroundColor: showDrawerLogs ? '#18181B' : 'var(--surface-2)' }}
                  >
                    <div
                      className="px-2.5 py-1.5 flex items-center justify-between gap-2 text-[11px]"
                      style={{
                        borderBottom: showDrawerLogs ? '1px solid rgba(255,255,255,0.08)' : undefined,
                        color: showDrawerLogs ? '#D4D4D8' : 'var(--text-secondary)',
                      }}
                    >
                      <button
                        type="button"
                        onClick={() => setShowDrawerLogs((v) => !v)}
                        className="inline-flex items-center gap-1.5 font-medium cursor-pointer bg-transparent border-0 text-inherit"
                      >
                        <Terminal className="w-3 h-3 text-emerald-500" />
                        <span>{showDrawerLogs ? (zh ? '收起详细日志' : 'Hide deploy logs') : zh ? '查看详细日志' : 'Show deploy logs'}</span>
                        <span className="opacity-70 ch-num">
                          ({zh ? `${launchLogs.length} 条` : `${launchLogs.length} lines`})
                        </span>
                      </button>
                      {launchLogs.length > 0 && (
                        <button
                          type="button"
                          onClick={() => {
                            void navigator.clipboard.writeText(launchLogs.join('\n')).then(() => {
                              setCopiedLogs(true);
                              window.setTimeout(() => setCopiedLogs(false), 1600);
                            }).catch(() => undefined);
                          }}
                          className="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-surface-1/20 hover:bg-surface-1/40 text-inherit cursor-pointer border-0"
                        >
                          {copiedLogs ? <Check className="w-3 h-3 text-emerald-400" /> : <Copy className="w-3 h-3" />}
                          <span>{copiedLogs ? (zh ? '已复制' : 'Copied') : zh ? '复制' : 'Copy'}</span>
                        </button>
                      )}
                    </div>
                    {showDrawerLogs && (
                    <div
                      ref={logBoxRef}
                      className="max-h-36 overflow-y-auto px-2.5 py-2 font-mono text-[11px] leading-relaxed space-y-0.5 text-zinc-100"
                    >
                      {launchLogs.length === 0 ? (
                        <div className="text-zinc-400 animate-pulse">
                          {zh ? '正在连接云端显卡并拉取实时部署日志…' : 'Connecting to cloud GPU for live deploy logs…'}
                        </div>
                      ) : (
                        launchLogs.map((ln, i) => (
                          <div
                            key={`${i}-${ln.slice(0, 20)}`}
                            className="break-all whitespace-pre-wrap"
                            style={{
                              color:
                                ln.includes('失败') || ln.toLowerCase().includes('error')
                                  ? '#FCA5A5'
                                  : ln.includes('已分配') || ln.includes('就绪') || ln.includes('已释放')
                                    ? '#6EE7B7'
                                    : '#E4E4E7',
                            }}
                          >
                            {ln}
                          </div>
                        ))
                      )}
                    </div>
                    )}
                  </div>
                </div>
                );
              })()}
            </div>
          </div>

          {friendlyLaunchErr && (
            <div
              role="alert"
              className="rounded-xl border px-3.5 py-2.5 text-[12px] space-y-1.5"
              style={{
                backgroundColor: 'var(--coral-soft)',
                borderColor: 'var(--coral-border)',
                color: 'var(--coral-text)',
              }}
            >
              <div className="flex items-start gap-2">
                <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                <div className="min-w-0 flex-1 space-y-1">
                  <div className="font-semibold leading-snug">{friendlyLaunchErr.title}</div>
                  <div className="opacity-90 leading-relaxed">{friendlyLaunchErr.summary}</div>
                  {friendlyLaunchErr.suggestion && (
                    <div className="opacity-90 leading-relaxed">{friendlyLaunchErr.suggestion}</div>
                  )}
                </div>
              </div>
              {friendlyLaunchErr.canQueueRetry && !isReuseMode && (
                <div className="flex flex-wrap items-center gap-2 pt-1 pl-6">
                  <button
                    type="button"
                    disabled={!canSubmit}
                    onClick={handleEnableQueueAndRetry}
                    className="inline-flex items-center gap-1.5 px-3 py-1 rounded-full text-[11.5px] font-semibold cursor-pointer border transition-colors"
                    style={{
                      backgroundColor: 'var(--accent)',
                      color: 'var(--accent-fg)',
                      borderColor: 'var(--accent)',
                    }}
                  >
                    <Sparkles className="w-3 h-3" />
                    {zh ? '立即开启安全候补抢卡重试' : 'Retry with Safe GPU Waitlist'}
                  </button>
                </div>
              )}
            </div>
          )}

          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-[11.5px] text-fg-muted ch-num">
              {zh
                ? `本机私有直连：127.0.0.1:${template.default_local_port} · ${idleMinutes} 分钟防忘关机`
                : `Loopback: 127.0.0.1:${template.default_local_port} · ${idleMinutes}m auto-stop`}
            </span>
            <div className="flex items-center gap-2">
              <ActionButton variant="ghost" size="sm" onClick={onClose}>
                {launching
                  ? zh
                    ? '后台继续（收起窗口）'
                    : 'Minimize (Keep Deploying)'
                  : zh
                    ? '取消'
                    : 'Cancel'}
              </ActionButton>
              {canCancelActiveLaunch && launchingInstance?.id && launchingInstance.launch_op_id && onCancelLaunch ? (
                <ActionButton
                  variant="danger"
                  size="sm"
                  loading={cancelingLaunch}
                  icon={<Square />}
                  onClick={() => void onCancelLaunch(launchingInstance.id)}
                >
                  {launchingInstance.reused_session || isReuseMode
                    ? zh
                      ? '取消部署（保留显卡）'
                      : 'Cancel Deploy (Keep GPU)'
                    : zh
                      ? '取消部署并释放显卡'
                      : 'Cancel & Release GPU'}
                </ActionButton>
              ) : (
                <ActionButton
                  variant="primary"
                  size="md"
                  loading={launching}
                  disabled={!canSubmit}
                  icon={<Play />}
                  onClick={handleConfirmClick}
                >
                  {launching
                    ? queueRetryEnabled
                      ? zh
                        ? '正在安全候补抢卡 / 启动…'
                        : 'Waitlisting / Launching…'
                      : zh
                        ? '正在启动并加载…'
                        : 'Launching…'
                    : selectedReusableSession
                      ? zh
                        ? `⚡ 0 秒复用 ${selectedReusableSession.accelerator} 并启动`
                        : `⚡ Reuse ${selectedReusableSession.accelerator} & Launch`
                      : queueRetryEnabled
                        ? zh
                          ? `候补抢卡并启动 (${selectedGpu})`
                          : `Queue & Launch (${selectedGpu})`
                        : zh
                          ? '确认并立即启动'
                          : 'Confirm & Launch'}
                </ActionButton>
              )}
            </div>
          </div>
        </div>
      }
    >
      {isCloudMode && (
        <div
          role="alert"
          className="rounded-xl border px-3.5 py-3 flex items-start gap-2.5 text-[12.5px]"
          style={{
            backgroundColor: 'var(--amber-soft)',
            borderColor: 'var(--amber-border)',
            color: 'var(--amber-text)',
          }}
        >
          <ShieldAlert className="w-4 h-4 shrink-0 mt-0.5" />
          <span>
            {zh
              ? '云端模式暂不支持本地端口桥接，请使用桌面/本机模式或配置独立隔离代理域名后再启动应用。'
              : 'Cloud mode does not support local port bridging yet. Use desktop/local mode or configure an isolated app proxy domain.'}
          </span>
        </div>
      )}

      {/* ==================================================================== */}
      {/* Step 1 — 选择要加载的模型 / 权重                                        */}
      {/* ==================================================================== */}
      <section aria-labelledby="launch-step-1" className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <span
              className="ch-num inline-flex items-center justify-center w-5 h-5 rounded-full text-[11px] font-bold"
              style={{
                backgroundColor: 'var(--accent)',
                color: 'var(--accent-fg)',
              }}
            >
              1
            </span>
            <h3 id="launch-step-1" className="text-[14px] font-semibold text-fg">
              {zh ? '选择要加载的模型 / 权重' : 'Step 1 · Choose Model / Weights'}
            </h3>
          </div>
          <span className="text-[11.5px] text-fg-muted">
            {zh ? '将真实预下载到云端显卡目录' : 'Provisioned directly inside VM'}
          </span>
        </div>

        {modelOptions.length > 0 || template.supports_custom_model_url ? (
          <div role="radiogroup" aria-label={zh ? '模型权重选项' : 'Model options'} className="space-y-2.5">
            {modelOptions.map((opt) => {
              const selected = !isCustomModel && activeModelOption?.id === opt.id;
              return (
                <button
                  key={opt.id}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  disabled={launching}
                  onClick={() => handleSelectModelOption(opt.id)}
                  className={cn(
                    'w-full rounded-2xl border p-3.5 text-left transition-all cursor-pointer flex items-start justify-between gap-3',
                    selected
                      ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                      : 'bg-surface-1/70 border-line-subtle hover:border-line-strong hover:bg-surface-2/60',
                  )}
                >
                  <div className="flex items-start gap-2.5 min-w-0 flex-1">
                    <span
                      className={cn(
                        'mt-0.5 w-4 h-4 rounded-full border flex items-center justify-center shrink-0 transition-colors',
                        selected
                          ? 'border-[var(--accent)] bg-[var(--accent)] text-[var(--accent-fg)]'
                          : 'border-line-strong bg-surface-2',
                      )}
                    >
                      {selected && <Check className="w-2.5 h-2.5" />}
                    </span>
                    <div className="min-w-0 space-y-1">
                      <div className="text-[13.5px] font-semibold text-fg leading-snug">
                        {zh ? opt.name_zh || opt.name : opt.name || opt.name_zh}
                      </div>
                      {(opt.summary_zh || opt.summary) && (
                        <p className="text-[12px] leading-relaxed text-fg-secondary m-0">
                          {zh ? opt.summary_zh || opt.summary : opt.summary || opt.summary_zh}
                        </p>
                      )}
                    </div>
                  </div>

                  <div className="flex flex-col items-end gap-1.5 shrink-0">
                    <StatusPill size="xs" tone="neutral" mono icon={<HardDrive />}>
                      {formatModelVramBadge(opt, zh)}
                    </StatusPill>
                    <StatusPill
                      size="xs"
                      tone={opt.recommended_gpu === 'T4' || opt.recommended_gpu === 'CPU' ? 'emerald' : 'amber'}
                      mono
                    >
                      {zh ? `推荐 ${opt.recommended_gpu}` : `Rec. ${opt.recommended_gpu}`}
                    </StatusPill>
                  </div>
                </button>
              );
            })}

            {template.supports_custom_model_url && (
              <div
                className={cn(
                  'rounded-2xl border p-3.5 transition-all space-y-3',
                  isCustomModel
                    ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                    : 'bg-surface-1/70 border-line-subtle hover:border-line-strong',
                )}
              >
                <button
                  type="button"
                  role="radio"
                  aria-checked={isCustomModel}
                  disabled={launching}
                  onClick={() => handleSelectModelOption(CUSTOM_MODEL_SENTINEL)}
                  className="w-full flex items-start justify-between gap-3 text-left cursor-pointer bg-transparent border-0 p-0"
                >
                  <div className="flex items-start gap-2.5 min-w-0">
                    <span
                      className={cn(
                        'mt-0.5 w-4 h-4 rounded-full border flex items-center justify-center shrink-0 transition-colors',
                        isCustomModel
                          ? 'border-[var(--accent)] bg-[var(--accent)] text-[var(--accent-fg)]'
                          : 'border-line-strong bg-surface-2',
                      )}
                    >
                      {isCustomModel && <Check className="w-2.5 h-2.5" />}
                    </span>
                    <div className="min-w-0 space-y-0.5">
                      <div className="text-[13.5px] font-semibold text-fg flex items-center gap-1.5">
                        <Link2 className="w-3.5 h-3.5 shrink-0 text-[var(--amber-text)]" />
                        <span>
                          {zh
                            ? '粘贴自定义模型下载链接 (Hugging Face / CivitAI)'
                            : 'Paste Custom Model Download URL (Hugging Face / CivitAI)'}
                        </span>
                      </div>
                      <p className="text-[12px] text-fg-secondary m-0">
                        {zh
                          ? '自动下载 .safetensors / .ckpt 权重到 ComfyUI models/checkpoints 目录'
                          : 'Downloads .safetensors / .ckpt weights directly into ComfyUI models/checkpoints'}
                      </p>
                    </div>
                  </div>
                  <StatusPill size="xs" tone="sky" mono>
                    HF / CivitAI
                  </StatusPill>
                </button>

                {isCustomModel && (
                  <div className="pl-6 space-y-1.5">
                    <input
                      type="url"
                      value={customModelUrl}
                      disabled={launching}
                      onChange={(e) => setCustomModelUrl(e.target.value)}
                      placeholder="https://huggingface.co/.../resolve/main/model.safetensors"
                      className="ui-input ch-num w-full text-[12px]"
                    />
                    {customUrlValidation && !customUrlValidation.ok && (
                      <div className="flex items-center gap-1.5 text-[11.5px] text-[var(--coral-text)]">
                        <AlertCircle className="w-3.5 h-3.5 shrink-0" />
                        <span>{customUrlValidation.error}</span>
                      </div>
                    )}
                    {customUrlValidation?.ok && (
                      <div className="flex items-center gap-1.5 text-[11.5px] text-[var(--emerald-text)]">
                        <Check className="w-3.5 h-3.5 shrink-0" />
                        <span>
                          {zh
                            ? '下载链接格式校验通过，启动时将自动拉取并校验文件大小'
                            : 'URL validated — weight file will be fetched and verified on boot'}
                        </span>
                      </div>
                    )}
                  </div>
                )}
              </div>
            )}
          </div>
        ) : (
          <InsetWell padding="sm">
            <div className="flex flex-wrap items-center justify-between gap-2 text-[12.5px]">
              <span className="font-medium text-fg">
                {zh ? '插件默认运行环境（由清单脚本自动准备）' : 'Plugin default runtime environment'}
              </span>
              <StatusPill size="xs" tone="neutral" mono>
                {template.min_vram_gb > 0
                  ? zh
                    ? `建议 ≥ ${template.min_vram_gb}GB 显存 · 推荐 ${template.recommended_gpu}`
                    : `≥ ${template.min_vram_gb}GB VRAM · Rec. ${template.recommended_gpu}`
                  : zh
                    ? '0 GB 显存要求'
                    : '0 GB VRAM required'}
              </StatusPill>
            </div>
          </InsetWell>
        )}
      </section>

      {/* ==================================================================== */}
      {/* Step 2 — 选择调用哪张显卡 & 账号（100% 透明）                             */}
      {/* ==================================================================== */}
      <section aria-labelledby="launch-step-2" className="space-y-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <span
              className="ch-num inline-flex items-center justify-center w-5 h-5 rounded-full text-[11px] font-bold"
              style={{
                backgroundColor: 'var(--accent)',
                color: 'var(--accent-fg)',
              }}
            >
              2
            </span>
            <h3 id="launch-step-2" className="text-[14px] font-semibold text-fg">
              {zh ? '选择调用哪张显卡 & 账号' : 'Step 2 · Choose GPU & Account'}
            </h3>
          </div>
          <span className="text-[11.5px] text-fg-muted">
            {zh ? '100% 透明指定，绝不暗中降级' : 'Explicit selection · Never silently overridden'}
          </span>
        </div>

        {/* Reusable Live / Manually-Grabbed GPU Sessions (0s Direct Attach!) */}
        {(reusableSessions.length > 0 || agentLockedCount > 0 || isReuseMode) && (
          <div
            className="rounded-2xl border p-3.5 space-y-2.5"
            style={{
              backgroundColor: selectedReusableSession
                ? 'var(--emerald-soft)'
                : isReuseMode
                  ? 'var(--amber-soft)'
                  : 'var(--surface-1)',
              borderColor: selectedReusableSession
                ? 'var(--emerald-border)'
                : isReuseMode
                  ? 'var(--amber-border)'
                  : 'var(--border-subtle)',
            }}
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-1.5 text-[12.5px] font-semibold text-fg">
                <Zap className="w-3.5 h-3.5 text-[var(--emerald-text)] shrink-0" />
                <span>
                  {zh
                    ? '复用已就绪 / 刚抢到的 GPU 实例（0 秒直连，不重新抢卡）'
                    : 'Reuse Ready / Manually-Grabbed GPU Session (0s Attach)'}
                </span>
              </div>
              {isReuseMode ? (
                <button
                  type="button"
                  disabled={launching}
                  onClick={switchToNewAllocation}
                  className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-surface-2 border border-line hover:border-line-strong text-fg-secondary hover:text-fg cursor-pointer"
                >
                  <X className="w-3 h-3" />
                  <span>{zh ? '改用新卡重新分配' : 'Switch to new GPU'}</span>
                </button>
              ) : (
                <StatusPill size="xs" tone={reusableSessions.length > 0 ? 'emerald' : 'neutral'} mono>
                  {zh ? `${reusableSessions.length} 台可复用` : `${reusableSessions.length} ready`}
                </StatusPill>
              )}
            </div>

            {reusableSessions.length > 0 ? (
              <div className="grid grid-cols-1 gap-2" role="radiogroup">
                {reusableSessions.map((sess) => {
                  const isPicked = selectedReusableSession?.id === sess.id;
                  const tag = getReusableSessionTag(sess, zh);
                  const sessVram = getSessionVramInfo(sess, zh);
                  const vramFit = getVramMatchInfo(sessVram.perGpuGb, requiredVramGb, zh);
                  return (
                    <button
                      key={sess.id}
                      type="button"
                      role="radio"
                      aria-checked={isPicked}
                      disabled={launching}
                      onClick={() => handleSelectReusableSession(isPicked ? null : sess)}
                      className={cn(
                        'w-full rounded-xl border px-3 py-2.5 text-left transition-all cursor-pointer flex items-center justify-between gap-3',
                        isPicked
                          ? 'bg-surface-2 border-[var(--emerald)] shadow-[var(--shadow-control)]'
                          : 'bg-surface-2/85 border-line-faint hover:border-line-strong hover:bg-surface-2',
                      )}
                    >
                      <div className="flex items-start gap-2.5 min-w-0">
                        <span
                          className={cn(
                            'mt-0.5 w-4 h-4 rounded-full border flex items-center justify-center shrink-0 transition-colors',
                            isPicked
                              ? 'border-[var(--emerald)] bg-[var(--emerald)] text-white'
                              : 'border-line-strong bg-surface-1',
                          )}
                        >
                          {isPicked && <Check className="w-2.5 h-2.5" />}
                        </span>
                        <div className="min-w-0 space-y-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="text-[12.5px] font-semibold text-fg truncate">
                              {sess.name}
                            </span>
                            <StatusPill size="xs" tone="accent" mono>
                              {sess.accelerator} · {sessVram.label}
                            </StatusPill>
                            <StatusPill size="xs" tone={tag.tone} icon={sess.warm_pool_held ? <Flame /> : undefined}>
                              {tag.label}
                            </StatusPill>
                          </div>
                          <div className="ch-num text-[11px] text-fg-muted truncate">
                            {displayEmail(sess.account_email)} · {sess.id}
                          </div>
                        </div>
                      </div>

                      <div className="shrink-0 flex flex-col items-end gap-1">
                        <StatusPill size="xs" tone={vramFit.tone}>
                          {vramFit.label}
                        </StatusPill>
                        <span className="text-[10.5px] font-medium text-fg-muted">
                          {isPicked
                            ? zh
                              ? '已绑定复用'
                              : 'Selected'
                            : zh
                              ? '点击复用'
                              : 'Click to reuse'}
                        </span>
                      </div>
                    </button>
                  );
                })}
              </div>
            ) : (
              <div className="flex items-center gap-2 text-[11.5px] text-fg-muted">
                <Lock className="w-3.5 h-3.5 shrink-0" />
                <span>
                  {sessionsLoading
                    ? zh
                      ? '正在加载在线显卡会话列表…'
                      : 'Loading live GPU sessions...'
                    : zh
                      ? `当前暂无可直接复用的空闲/工作台显卡${agentLockedCount > 0 ? `（另有 ${agentLockedCount} 台正由 AI Agent 独占运行中，已自动保护防冲突）` : ''}。`
                      : `No idle/workbench GPU ready to reuse right now${agentLockedCount > 0 ? ` (${agentLockedCount} active AI agent session(s) protected from collision)` : ''}.`}
                </span>
              </div>
            )}

            {reusableSessions.length > 0 && agentLockedCount > 0 && (
              <div className="flex items-center gap-1.5 text-[11px] text-fg-muted">
                <Lock className="w-3 h-3 shrink-0" />
                <span>
                  {zh
                    ? `另有 ${agentLockedCount} 台显卡正由 AI Agent 独占运行中，已自动隐藏以防冲突`
                    : `${agentLockedCount} other session(s) are locked by AI agents and automatically protected`}
                </span>
              </div>
            )}
          </div>
        )}

        {/* GPU Picker Cards Grid */}
        <div className={cn('space-y-2 transition-opacity', isReuseMode && 'opacity-50')}>
          <div className="flex items-center justify-between text-[12px] font-medium text-fg-secondary">
            <span className="inline-flex items-center gap-1.5">
              <Cpu className="w-3.5 h-3.5 text-fg-muted" />
              {selectedReusableSession
                ? zh
                  ? `已锁定复用实例显卡（${selectedReusableSession.accelerator}）— 点击下方任一规格可改为新申请`
                  : `Bound to reused ${selectedReusableSession.accelerator} — click any tier below to allocate fresh`
                : isReuseMode
                  ? zh
                    ? '当前处于复用锁定模式 — 点击下方任一规格将切换为新申请显卡'
                    : 'Currently in reuse mode — click any tier below to switch to fresh allocation'
                  : zh
                    ? '目标显卡规格与显存匹配'
                    : 'Target GPU & Live VRAM Fit'}
            </span>
            <span className="ch-num text-[11px] text-fg-muted">
              {requiredVramGb > 0
                ? zh
                  ? `所选模型需要 ≥ ${requiredVramGb} GB 显存`
                  : `Model needs ≥ ${requiredVramGb} GB VRAM`
                : zh
                  ? '无强制显存要求'
                  : 'No strict VRAM minimum'}
            </span>
          </div>

          <div
            role="radiogroup"
            aria-label={zh ? '选择显卡规格' : 'Select GPU tier'}
            className="grid grid-cols-2 sm:grid-cols-3 gap-2.5"
          >
            {LAUNCH_GPU_OPTIONS.map((gpu) => {
              const selected = !isReuseMode && selectedGpu === gpu.accelerator;
              const match = getVramMatchInfo(gpu.vramGb, requiredVramGb, zh);
              const isRec = gpu.accelerator === recommendedGpu;
              const availAccounts = eligibleCountByGpu[gpu.accelerator] ?? 0;

              return (
                <button
                  key={gpu.accelerator}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  disabled={launching}
                  onClick={() => {
                    userTouchedGpuRef.current = true;
                    setAllocationMode('new');
                    setRequestedReuseSessionId(null);
                    setSelectedGpu(gpu.accelerator);
                    setIgnoreVramWarning(false);
                    if (gpu.accelerator === 'H100' || gpu.accelerator === 'G4' || gpu.accelerator === 'A100') {
                      setOnSessionLost('ask');
                    }
                  }}
                  className={cn(
                    'rounded-2xl border p-3 text-left transition-all cursor-pointer flex flex-col justify-between gap-2',
                    selected
                      ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                      : match.status === 'insufficient'
                        ? 'bg-surface-1/40 border-line-faint opacity-60 hover:opacity-85'
                        : 'bg-surface-1/70 border-line-subtle hover:border-line-strong hover:bg-surface-2/60',
                  )}
                >
                  <div className="flex items-start justify-between gap-1.5">
                    <div>
                      <div className="text-[13px] font-bold text-fg leading-tight">
                        {gpu.label}
                      </div>
                      <div className="ch-num text-[11.5px] font-medium text-fg-secondary">
                        {gpu.vramLabel}
                      </div>
                    </div>
                    {isRec ? (
                      <StatusPill size="xs" tone="accent">
                        {zh ? '推荐' : 'Rec'}
                      </StatusPill>
                    ) : gpu.freeTier ? (
                      <StatusPill size="xs" tone="emerald">
                        {zh ? '免费档' : 'Free'}
                      </StatusPill>
                    ) : null}
                  </div>

                  <div className="space-y-1">
                    <StatusPill size="xs" tone={match.tone} className="w-full justify-center">
                      {match.label}
                    </StatusPill>
                    {colabAccounts.length > 0 && (
                      <div className="ch-num text-[10.5px] text-fg-muted text-center">
                        {availAccounts > 0
                          ? zh
                            ? `${availAccounts} 个节点支持`
                            : `${availAccounts} node${availAccounts > 1 ? 's' : ''}`
                          : zh
                            ? '池内暂不可用'
                            : 'No eligible node'}
                      </div>
                    )}
                  </div>
                </button>
              );
            })}
          </div>
        </div>

        {/* Unified Multi-Provider Account Assignment (Colab + SSH Multi-GPU) */}
        <InsetWell
          padding="sm"
          label={
            <span className="inline-flex items-center gap-1.5">
              <Users className="w-3.5 h-3.5" />
              {zh
                ? '执行节点分配（Colab / SSH 显卡机器）'
                : 'Compute Target (Colab / SSH GPU Machine)'}
            </span>
          }
          headerRight={
            <span className="ch-num text-[11px] text-fg-muted">
              {zh ? `${colabAccounts.length} 个可执行节点` : `${colabAccounts.length} executable nodes`}
            </span>
          }
          className="space-y-2.5"
        >
          <div role="radiogroup" aria-label={zh ? '节点分配方式' : 'Compute node selection'} className="space-y-2">
            {/* Option A: Auto Smart Routing */}
            <button
              type="button"
              role="radio"
              aria-checked={selectedAccountId === ''}
              disabled={launching}
              onClick={() => handleSelectAccount('')}
              className={cn(
                'w-full rounded-xl border px-3 py-2.5 text-left transition-all cursor-pointer flex items-center justify-between gap-2',
                selectedAccountId === ''
                  ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                  : 'bg-surface-2/50 border-line-faint hover:border-line-strong',
              )}
            >
              <div className="flex items-center gap-2.5 min-w-0">
                <span
                  className={cn(
                    'w-4 h-4 rounded-full border flex items-center justify-center shrink-0',
                    selectedAccountId === ''
                      ? 'border-[var(--accent)] bg-[var(--accent)] text-[var(--accent-fg)]'
                      : 'border-line-strong bg-surface-2',
                  )}
                >
                  {selectedAccountId === '' && <Check className="w-2.5 h-2.5" />}
                </span>
                <div className="min-w-0">
                  <div className="text-[12.5px] font-semibold text-fg">
                    {zh ? '🤖 自动智能分配（免费卡优先 / 省额度）' : '🤖 Auto Smart Routing (Free-First / Save CU)'}
                  </div>
                  <div className="text-[11px] text-fg-muted">
                    {zh
                      ? '自动选择最健康且满足所选显卡的节点，避免额度过期浪费'
                      : 'Automatically picks the healthiest eligible compute node across your pool'}
                  </div>
                </div>
              </div>
              <StatusPill size="xs" tone="emerald">
                {zh ? '推荐' : 'Auto'}
              </StatusPill>
            </button>

            {/* Option B: Explicit Node Pick (Colab / SSH GPU Machines) */}
            {colabAccounts.length > 0 && (
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-2 pt-0.5">
                {colabAccounts.map((acc) => {
                  const prov = getAccountProvider(acc);
                  const selected = selectedAccountId === acc.id;
                  const ent = acc.gpu_entitlements?.[selectedGpu];
                  const hasCriticalHealth = isAccountHealthCritical(acc.health);
                  const isRestricted =
                    !acc.enabled ||
                    hasCriticalHealth ||
                    (prov === 'colab' &&
                      (ent?.status === 'TIER_RESTRICTED' || ent?.status === 'INELIGIBLE'));
                  const title = getAccountPrimaryTitle(acc, displayEmail);

                  return (
                    <button
                      key={acc.id}
                      type="button"
                      role="radio"
                      aria-checked={selected}
                      disabled={launching || !acc.enabled || hasCriticalHealth}
                      onClick={() => handleSelectAccount(acc.id)}
                      className={cn(
                        'rounded-xl border px-3 py-2 text-left transition-all cursor-pointer flex items-start justify-between gap-2',
                        selected
                          ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                          : 'bg-surface-2/40 border-line-faint hover:border-line-strong',
                        (!acc.enabled || hasCriticalHealth) && 'opacity-50 cursor-not-allowed',
                      )}
                    >
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex items-center gap-1.5 min-w-0">
                          <span
                            className="w-1.5 h-1.5 rounded-full shrink-0"
                            style={{
                              backgroundColor: hasCriticalHealth
                                ? 'var(--coral)'
                                : isRestricted
                                  ? 'var(--amber)'
                                  : 'var(--emerald)',
                            }}
                          />
                          <span className="text-[12px] font-semibold text-fg truncate">{title}</span>
                        </div>
                        <div className="ch-num text-[11px] text-fg-muted truncate">
                          {formatColabAccountQuotaHint(acc, selectedGpu, zh)}
                        </div>
                      </div>
                      <div className="shrink-0">
                        {prov === 'colab' ? (
                          <StatusPill
                            size="xs"
                            tone={isRestricted ? 'amber' : 'neutral'}
                          >
                            {acc.subscription_tier === 'AI_ULTRA'
                              ? 'Ultra'
                              : acc.subscription_tier === 'PRO_PLUS'
                                ? 'Pro+'
                                : acc.subscription_tier === 'PRO'
                                  ? 'Pro'
                                  : acc.subscription_tier === 'FREE'
                                    ? 'Free'
                                    : 'PAYG'}
                          </StatusPill>
                        ) : (
                          <PlatformProviderBadge account={acc} />
                        )}
                      </div>
                    </button>
                  );
                })}
              </div>
            )}
          </div>

          {/* Shared SSH Multi-GPU Slot Picker (P2-13) */}
          {selectedAccount && selectedAccountProvider === 'ssh' && selectedSshSlots && (
            <div className="pt-2.5 border-t border-line-faint">
              <SSHSlotPicker
                slots={selectedSshSlots.slots}
                mode={sshSlotMode}
                selectedIndices={selectedGpuIndices}
                onModeChange={(nextMode) => {
                  setSshSlotMode(nextMode);
                  if (nextMode === 'auto') setSelectedGpuIndices([]);
                }}
                onToggleIndex={toggleSshGpuIndex}
                zh={zh}
                disabled={launching}
                title={
                  zh
                    ? 'SSH 多卡槽位选择 (CUDA_VISIBLE_DEVICES)'
                    : 'SSH GPU Slot Selection (CUDA_VISIBLE_DEVICES)'
                }
              />
            </div>
          )}
        </InsetWell>

        {/* Plugin Platform v2 Launch Mode Selector for media.v1 engines (WanGP, etc.) */}
        {Boolean(template.media_api_base) && (
          <div className="rounded-2xl border border-line-subtle bg-surface-1/60 px-3.5 py-3 space-y-2">
            <div className="flex items-center justify-between gap-2">
              <span className="text-[12.5px] font-semibold text-fg">
                {zh ? '界面运行模式（Plugin Platform v2）' : 'Studio UI Mode (Plugin Platform v2)'}
              </span>
              <StatusPill size="xs" tone="accent">
                {zh ? '支持社区 UI 替换' : 'Swappable UI'}
              </StatusPill>
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2" role="radiogroup">
              <button
                type="button"
                role="radio"
                aria-checked={launchMode === 'headless'}
                disabled={launching}
                onClick={() => setLaunchMode('headless')}
                className={cn(
                  'rounded-xl border px-3 py-2 text-left transition-all cursor-pointer',
                  launchMode === 'headless'
                    ? 'border-[var(--accent)] bg-surface-2 shadow-[var(--shadow-control)]'
                    : 'border-line-faint bg-surface-1 hover:border-line-strong',
                )}
              >
                <div className="text-[12px] font-semibold text-fg flex items-center justify-between gap-1">
                  <span>{zh ? '⚡ 原生创作台（无头引擎）' : '⚡ Native Media Studio (Headless)'}</span>
                  <StatusPill size="xs" tone="emerald">{zh ? '推荐' : 'Rec'}</StatusPill>
                </div>
                <div className="text-[11px] text-fg-muted mt-0.5">
                  {zh
                    ? '0ms 本地秒开 + 实时去噪预览 + 本地永久画廊 + 可切换社区插件 UI'
                    : '0ms local UI + live preview + permanent local gallery + swappable UI plugins'}
                </div>
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={launchMode === 'native_webui'}
                disabled={launching}
                onClick={() => setLaunchMode('native_webui')}
                className={cn(
                  'rounded-xl border px-3 py-2 text-left transition-all cursor-pointer',
                  launchMode === 'native_webui'
                    ? 'border-[var(--accent)] bg-surface-2 shadow-[var(--shadow-control)]'
                    : 'border-line-faint bg-surface-1 hover:border-line-strong',
                )}
              >
                <div className="text-[12px] font-semibold text-fg">
                  {zh ? '🌐 原版 Gradio 网页（专家模式）' : '🌐 Classic Gradio WebUI (Expert)'}
                </div>
                <div className="text-[11px] text-fg-muted mt-0.5">
                  {zh
                    ? '保留上游完整原生表单（Showrunner / Mask / 高级参数全开）'
                    : 'Full upstream Gradio web interface via Comm Tunnel v3'}
                </div>
              </button>
            </div>
          </div>
        )}

        {/* Safe GPU Waitlist & Auto-Fallback Protection — hidden completely in Reuse mode */}
        {!isReuseMode && (
        <div className="rounded-2xl border border-line-subtle bg-surface-1/60 px-3.5 py-3 space-y-3">
          <div className="flex items-start justify-between gap-3">
            <div className="min-w-0 space-y-0.5">
              <div className="flex flex-wrap items-center gap-1.5 text-[12.5px] font-semibold text-fg">
                <span>{zh ? '缺卡时：开启候补排队' : 'On Shortage: Safe GPU Waitlist'}</span>
                <StatusPill size="xs" tone="emerald">
                  {zh ? '礼貌退避防风控' : 'Polite Backoff'}
                </StatusPill>
              </div>
              <div className="text-[11.5px] text-fg-muted leading-relaxed">
                {zh
                  ? '遇到机房缺卡或并发满时，按 15–45 秒间隔自动候补重试（若同时开启替代档位或 SSH 兜底，每轮先试替代再等待）。'
                  : 'Retries politely every 15–45s on capacity shortage (if fallback/SSH is enabled, alternatives are tried first before waiting).'}
              </div>
            </div>
            <Switch
              checked={queueRetryEnabled}
              disabled={launching}
              onChange={(next) => setQueueRetryEnabled(next)}
              aria-label={zh ? '开启安全候补抢卡模式' : 'Enable safe GPU waitlist'}
            />
          </div>

          {queueRetryEnabled && (
            <div className="flex flex-wrap items-center justify-between gap-2 pt-2 border-t border-line-faint">
              <span className="text-[11.5px] text-fg-secondary">
                {zh ? '最长候补等待时长' : 'Max waitlist duration'}
              </span>
              <div className="flex items-center gap-1.5" role="radiogroup">
                {QUEUE_WAIT_PRESETS_MIN.map((mins) => {
                  const active = queueMaxWaitMin === mins;
                  return (
                    <button
                      key={mins}
                      type="button"
                      role="radio"
                      aria-checked={active}
                      disabled={launching}
                      onClick={() => setQueueMaxWaitMin(mins)}
                      className={cn(
                        'px-2.5 py-0.5 rounded-full text-[11.5px] ch-num font-semibold border transition-all cursor-pointer',
                        active
                          ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                          : 'bg-surface-2 text-fg-secondary border-line-subtle hover:border-line-strong',
                      )}
                    >
                      {zh ? `${mins} 分钟` : `${mins} min`}
                    </button>
                  );
                })}
              </div>
            </div>
          )}

          {/* Hybrid Cloud Fallback Toggle (directly below Safe GPU Waitlist!) */}
          <div className="space-y-2.5 pt-2.5 border-t border-line-faint">
            <div className="flex items-start justify-between gap-3">
              <div className="min-w-0 space-y-0.5">
                <div className="flex flex-wrap items-center gap-1.5 text-[12.5px] font-semibold text-fg">
                  <span>{zh ? 'SSH 显卡缺卡兜底' : 'SSH GPU Fallback'}</span>
                  <StatusPill size="xs" tone={externalReadyCount > 0 ? 'sky' : 'neutral'}>
                    {zh
                      ? externalReadyCount > 0
                        ? `${externalReadyCount} 台 SSH 机器就绪`
                        : '需先接入 SSH 显卡'
                      : externalReadyCount > 0
                        ? `${externalReadyCount} SSH ready`
                        : 'Add SSH GPU'}
                  </StatusPill>
                </div>
                <div className="text-[11.5px] text-fg-muted leading-relaxed">
                  {zh
                    ? '当 Google Colab 缺卡或并发满时，自动溢流到已接入的 SSH 显卡机器（受每小时参考单价上限保护）。'
                    : 'When Colab is out of stock, burst to connected SSH GPU machines within your Max $/hr cap.'}
                </div>
              </div>
              <Switch
                checked={allowExternalFallback}
                disabled={launching}
                onChange={setAllowExternalFallback}
                label={zh ? '开启 SSH 显卡缺卡兜底' : 'Enable SSH GPU fallback'}
              />
            </div>

            {allowExternalFallback && (
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl bg-surface-2/80 border border-line-faint px-3 py-2">
                <span className="text-[11.5px] font-medium text-fg-secondary">
                  {zh ? 'SSH 兜底最高参考单价上限 (Max $/hr)' : 'SSH Fallback Max Price Cap ($/hr)'}
                </span>
                <div className="flex flex-wrap items-center gap-1.5">
                  {[1.0, 1.5, 2.5].map((cap) => {
                    const active = Math.abs((effectiveCapUsd ?? 0) - cap) < 0.005;
                    return (
                      <button
                        key={cap}
                        type="button"
                        disabled={launching}
                        onClick={() => setMaxPriceUsdHr(cap.toFixed(2))}
                        className={cn(
                          'px-2 py-0.5 rounded-full text-[11px] ch-num font-semibold border transition-colors cursor-pointer',
                          active
                            ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                            : 'bg-surface-1 text-fg-secondary border-line hover:text-fg',
                        )}
                      >
                        ${cap.toFixed(2)}
                      </button>
                    );
                  })}
                  <input
                    type="number"
                    min={0.05}
                    max={50}
                    step="0.05"
                    value={maxPriceUsdHr}
                    disabled={launching}
                    onChange={(e) => setMaxPriceUsdHr(e.target.value)}
                    aria-label={zh ? '兜底最高单价' : 'Fallback max $/hr'}
                    className="ui-input ch-num w-20 h-7 text-[11.5px]"
                  />
                </div>
              </div>
            )}
          </div>

          <div className="flex items-start justify-between gap-3 pt-2 border-t border-line-faint">
            <div className="min-w-0 space-y-0.5">
              <div className="text-[12.5px] font-semibold text-fg">
                {zh ? '缺卡自动顺延其他档位显卡' : 'Auto-Fallback to Next Available GPU'}
              </div>
              <div className="text-[11.5px] text-fg-muted leading-relaxed">
                {zh
                  ? '若所选显卡全池无货，允许顺延尝试满足显存要求的下一档可用卡（A100→G4→H100→L4→T4）。'
                  : 'If your chosen GPU is out of stock pool-wide, try the next compatible tier.'}
              </div>
            </div>
            <Switch
              checked={autoFallback}
              disabled={launching}
              onChange={(next) => setAutoFallback(next)}
              aria-label={zh ? '允许缺卡自动顺延显卡' : 'Allow GPU auto-fallback'}
            />
          </div>
        </div>
        )}

        {/* Explicit Disconnect Policy (`掉线时：先问我 / 直接停止 / 自动同档续跑`) */}
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-2xl border border-line-subtle bg-surface-1/60 px-3.5 py-2.5">
          <div className="min-w-0">
            <div className="text-[12.5px] font-medium text-fg">
              {zh ? '运行掉线时' : 'If GPU Disconnects'}
            </div>
            <div className="text-[11px] text-fg-muted">
              {zh
                ? '复用卡和旗舰卡默认「先问我」，绝不未经确认偷偷另开新卡计费。'
                : 'Reused & flagship GPUs default to "Ask me" — never silently allocate a new paid card.'}
            </div>
          </div>
          <div className="flex items-center gap-1.5" role="radiogroup" aria-label={zh ? '运行掉线策略' : 'Disconnect policy'}>
            {(
              [
                { id: 'ask', zhLabel: '先问我（推荐）', enLabel: 'Ask me' },
                { id: 'stop', zhLabel: '直接停止', enLabel: 'Stop' },
                { id: 'auto_resume', zhLabel: '自动换同档卡', enLabel: 'Auto-resume' },
              ] as const
            ).map((opt) => {
              const active = onSessionLost === opt.id;
              return (
                <button
                  key={opt.id}
                  type="button"
                  role="radio"
                  aria-checked={active}
                  disabled={launching}
                  onClick={() => setOnSessionLost(opt.id)}
                  className={cn(
                    'px-2.5 py-1 rounded-full text-[11.5px] font-semibold border transition-all cursor-pointer',
                    active
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                      : 'bg-surface-2 text-fg-secondary border-line-subtle hover:border-line-strong hover:text-fg',
                  )}
                >
                  {zh ? opt.zhLabel : opt.enLabel}
                </button>
              );
            })}
          </div>
        </div>

        {/* Idle Auto-Stop Duration Pills (`30 / 45 / 60 分钟`) */}
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-2xl border border-line-subtle bg-surface-1/60 px-3.5 py-2.5">
          <div className="flex items-center gap-2 text-[12.5px] font-medium text-fg">
            <Clock className="w-4 h-4 text-fg-muted shrink-0" />
            <span>{zh ? '防忘关机时长（无人操作自动停机省额度）' : 'Idle Auto-Stop Protection'}</span>
          </div>
          <div className="flex items-center gap-1.5" role="radiogroup" aria-label={zh ? '防忘关机时长' : 'Idle auto-stop duration'}>
            {IDLE_SHUTDOWN_PRESETS.map((mins) => {
              const active = idleMinutes === mins;
              return (
                <button
                  key={mins}
                  type="button"
                  role="radio"
                  aria-checked={active}
                  disabled={launching}
                  onClick={() => setIdleMinutes(mins)}
                  className={cn(
                    'px-3 py-1 rounded-full text-[12px] ch-num font-semibold border transition-all cursor-pointer',
                    active
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                      : 'bg-surface-2 text-fg-secondary border-line-subtle hover:border-line-strong hover:text-fg',
                  )}
                >
                  {zh ? `${mins} 分钟` : `${mins} min`}
                </button>
              );
            })}
          </div>
        </div>
      </section>
    </SlideOver>
  );
}

export default AppLaunchDrawer;
