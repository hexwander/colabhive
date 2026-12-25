import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Cloud,
  ExternalLink,
  Info,
  KeyRound,
  Loader2,
  Plus,
  RefreshCw,
  ShieldCheck,
  Sparkles,
  UserPlus,
  Zap,
} from 'lucide-react';
import type {
  Account,
  PublicAPIAutoInitStatus,
  PublicAPIBatchInitResult,
  PublicAPIInitResult,
  PublicAPIShareResult,
} from '../../types';
import { api, APIError } from '../../lib/api';
import { useI18n } from '../../i18n';
import { ActionButton, cn, StatusPill } from '../ui/primitives';

export interface PublicAPIV2PanelProps {
  accounts: Account[];
  onAddColab?: () => void;
  onAccountsChanged: () => void;
}

const GCP_UNIVERSAL_TERMS_URL = 'https://console.developers.google.com/terms/universal';

type BatchMode = 'self_then_dedicated' | 'shared' | 'self_only';

interface RowFeedback {
  ok: boolean;
  message: string;
  needsTerms?: boolean;
  termsUrl?: string;
  quotaProject?: string;
  mode?: string;
  steps?: string[];
}

function extractResultFromError(err: unknown): {
  message: string;
  initResult?: PublicAPIInitResult;
  shareResult?: PublicAPIShareResult;
  needsTerms: boolean;
  termsUrl: string;
} {
  let message = 'Request failed';
  let initResult: PublicAPIInitResult | undefined;
  let shareResult: PublicAPIShareResult | undefined;
  let needsTerms = false;
  let termsUrl = GCP_UNIVERSAL_TERMS_URL;

  if (err instanceof APIError) {
    message = err.message;
    const body = err.details as { error?: string; result?: PublicAPIInitResult & PublicAPIShareResult } | null;
    if (body && typeof body === 'object' && body.result) {
      const r = body.result;
      if ('account_id' in r) {
        initResult = r as PublicAPIInitResult;
      }
      if ('host_account_id' in r && 'results' in r) {
        shareResult = r as PublicAPIShareResult;
      }
      if (r.needs_terms_acceptance) {
        needsTerms = true;
      }
      if (r.terms_url) {
        termsUrl = r.terms_url;
      }
    }
  } else if (err instanceof Error && err.message) {
    message = err.message;
  } else if (typeof err === 'string') {
    message = err;
  }

  const low = message.toLowerCase();
  if (
    low.includes('terms of service') ||
    low.includes('terms/universal') ||
    low.includes('ureq_tos_not_accepted')
  ) {
    needsTerms = true;
  }

  return { message, initResult, shareResult, needsTerms, termsUrl };
}

function modeBadgeLabel(mode: string | undefined, zh: boolean): string {
  switch (mode) {
    case 'self':
      return zh ? '独立自建' : 'Self-owned';
    case 'host_dedicated':
      return zh ? '1对1专属代建' : '1:1 Dedicated';
    case 'host_shared':
      return zh ? '宿主共享' : 'Host shared';
    case 'manual':
      return zh ? '手动项目' : 'Manual project';
    default:
      return '';
  }
}

export function PublicAPIV2Panel({
  accounts,
  onAddColab,
  onAccountsChanged,
}: PublicAPIV2PanelProps) {
  const { locale, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const [expanded, setExpanded] = useState(false);
  const [batchMode, setBatchMode] = useState<BatchMode>('self_then_dedicated');
  const [selectedHostId, setSelectedHostId] = useState('');
  const [customProjectInput, setCustomProjectInput] = useState('');
  const [showManualProject, setShowManualProject] = useState(false);

  const [batchBusy, setBatchBusy] = useState(false);
  const [hostBusy, setHostBusy] = useState(false);
  const [busyAccountId, setBusyAccountId] = useState('');
  const [batchSummary, setBatchSummary] = useState<PublicAPIBatchInitResult | null>(null);
  const [autoStatus, setAutoStatus] = useState<PublicAPIAutoInitStatus | null>(null);
  const [panelError, setPanelError] = useState('');
  const [panelNeedsHostGuidance, setPanelNeedsHostGuidance] = useState(false);
  const [rowFeedback, setRowFeedback] = useState<Record<string, RowFeedback>>({});
  const autoWasRunningRef = useRef(false);
  const hostManuallySelectedRef = useRef(false);

  const colabAccounts = useMemo(
    () =>
      accounts.filter(
        (a) =>
          (a.provider || 'colab') === 'colab' &&
          a.health !== 'REVOKED_BY_USER' &&
          a.health !== 'AUTH_EXPIRED',
      ),
    [accounts],
  );

  const schedulableColab = useMemo(
    () =>
      colabAccounts.filter(
        (a) => a.enabled && a.health !== 'QUARANTINED_DENYLIST',
      ),
    [colabAccounts],
  );

  const pausedColabCount = Math.max(0, colabAccounts.length - schedulableColab.length);

  const readySchedulable = useMemo(
    () => schedulableColab.filter((a) => a.public_api_supported),
    [schedulableColab],
  );

  const unreadySchedulable = useMemo(
    () => schedulableColab.filter((a) => !a.public_api_supported),
    [schedulableColab],
  );

  const readyHosts = useMemo(
    () =>
      colabAccounts.filter(
        (a) => a.public_api_supported && Boolean(a.quota_project?.trim()),
      ),
    [colabAccounts],
  );

  // Free or paused accounts make ideal isolated Quota Hosts (no GPU scheduling risk).
  const freeOrPausedHosts = useMemo(
    () =>
      colabAccounts.filter(
        (a) => a.subscription_tier === 'FREE' || !a.enabled,
      ),
    [colabAccounts],
  );

  useEffect(() => {
    const open = (ev?: Event) => {
      setExpanded(true);
      const custom = ev as CustomEvent<{ accountId?: string }> | undefined;
      if (custom?.detail?.accountId) {
        // Focus view cleanly when opened from a specific account pill.
        setPanelError('');
      }
    };
    window.addEventListener('colabhive:open-public-api-v2', open);
    return () => window.removeEventListener('colabhive:open-public-api-v2', open);
  }, []);

  useEffect(() => {
    let alive = true;
    let timer: number | undefined;
    let consecutiveErrs = 0;

    const pollAutoStatus = async () => {
      try {
        const st = await api.getPublicAPIAutoStatus();
        if (!alive) return;
        consecutiveErrs = 0;
        setAutoStatus(st);
        if (st.needs_host_guidance) {
          setPanelNeedsHostGuidance(true);
        }
        if (autoWasRunningRef.current && !st.running) {
          onAccountsChanged();
        }
        autoWasRunningRef.current = st.running;
        if (st.running) {
          timer = window.setTimeout(() => void pollAutoStatus(), 3500);
        }
      } catch {
        if (!alive) return;
        // Retry transient status fetch failures with backoff so background auto-init completion isn't missed.
        if (consecutiveErrs < 4) {
          consecutiveErrs += 1;
          timer = window.setTimeout(() => void pollAutoStatus(), 3500 * consecutiveErrs);
        }
      }
    };
    void pollAutoStatus();
    return () => {
      alive = false;
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [accounts.length, onAccountsChanged]);

  // Auto-select best host: prefer already-ready FREE/paused host -> any already-ready host -> any FREE/paused account -> first Colab account.
  // Unless the user manually chose a specific host in the dropdown, promote automatically when a ready host appears.
  useEffect(() => {
    const currentExists = Boolean(selectedHostId && colabAccounts.some((a) => a.id === selectedHostId));
    if (currentExists && hostManuallySelectedRef.current) return;
    const preferred =
      readyHosts.find((a) => a.subscription_tier === 'FREE' || !a.enabled) ||
      readyHosts[0] ||
      freeOrPausedHosts[0] ||
      colabAccounts[0];
    const nextId = preferred?.id || '';
    if (nextId !== selectedHostId) {
      setSelectedHostId(nextId);
    }
  }, [colabAccounts, freeOrPausedHosts, readyHosts, selectedHostId]);

  const selectedHost = useMemo(
    () => colabAccounts.find((a) => a.id === selectedHostId) || null,
    [colabAccounts, selectedHostId],
  );

  const anyReadyHost = readyHosts[0] || null;
  const zeroHostsReady = readyHosts.length === 0;
  const autoRunning = Boolean(autoStatus?.running);
  const showFreeHostGuide =
    zeroHostsReady ||
    panelNeedsHostGuidance ||
    Boolean(batchSummary?.needs_host_guidance) ||
    Boolean(autoStatus?.needs_host_guidance);

  const applyInitResultToRow = useCallback(
    (res: PublicAPIInitResult) => {
      setRowFeedback((prev) => ({
        ...prev,
        [res.account_id]: {
          ok: res.public_api_supported,
          message: res.public_api_supported
            ? zh
              ? `HTTP ${res.http_status || 200} OK · 已绑定 ${res.quota_project}`
              : `HTTP ${res.http_status || 200} OK · bound to ${res.quota_project}`
            : res.error || res.detail || (zh ? '尚未通过验证' : 'Verification failed'),
          needsTerms: res.needs_terms_acceptance,
          termsUrl: res.terms_url || GCP_UNIVERSAL_TERMS_URL,
          quotaProject: res.quota_project,
          mode: res.mode,
          steps: res.steps,
        },
      }));
    },
    [zh],
  );

  const handleCheckOne = useCallback(
    async (acc: Account) => {
      setBusyAccountId(acc.id);
      setPanelError('');
      try {
        const res = await api.checkAccountPublicAPI(acc.id);
        setRowFeedback((prev) => ({
          ...prev,
          [acc.id]: {
            ok: res.public_api_supported,
            message: res.public_api_supported
              ? zh
                ? `HTTP ${res.http_status} OK · ${res.quota_project || 'v1beta/runtimes 就绪'}`
                : `HTTP ${res.http_status} OK · ${res.quota_project || 'v1beta/runtimes ready'}`
              : `HTTP ${res.http_status}: ${res.detail}`,
            quotaProject: res.quota_project,
          },
        }));
        onAccountsChanged();
      } catch (err) {
        const parsed = extractResultFromError(err);
        setRowFeedback((prev) => ({
          ...prev,
          [acc.id]: {
            ok: false,
            message: parsed.message,
            needsTerms: parsed.needsTerms,
            termsUrl: parsed.termsUrl,
          },
        }));
      } finally {
        setBusyAccountId('');
      }
    },
    [onAccountsChanged, zh],
  );

  const handleInitOne = useCallback(
    async (acc: Account, explicitProjectId?: string) => {
      setBusyAccountId(acc.id);
      setPanelError('');
      try {
        const res = await api.initAccountPublicAPI(acc.id, explicitProjectId);
        applyInitResultToRow(res);
        onAccountsChanged();
      } catch (err) {
        const parsed = extractResultFromError(err);
        if (parsed.initResult) {
          applyInitResultToRow({
            ...parsed.initResult,
            error: parsed.message,
            needs_terms_acceptance: parsed.needsTerms,
            terms_url: parsed.termsUrl,
          });
        } else {
          setRowFeedback((prev) => ({
            ...prev,
            [acc.id]: {
              ok: false,
              message: parsed.message,
              needsTerms: parsed.needsTerms,
              termsUrl: parsed.termsUrl,
            },
          }));
        }
        if (parsed.needsTerms && readyHosts.length === 0) {
          setPanelNeedsHostGuidance(true);
        }
        onAccountsChanged();
      } finally {
        setBusyAccountId('');
      }
    },
    [applyInitResultToRow, onAccountsChanged, readyHosts.length],
  );

  const handleDedicatedUnlockOne = useCallback(
    async (target: Account, mode: 'dedicated' | 'shared' = 'dedicated') => {
      const host =
        (selectedHost && selectedHost.id !== target.id ? selectedHost : null) ||
        readyHosts.find((h) => h.id !== target.id) ||
        null;
      if (!host) {
        setPanelNeedsHostGuidance(true);
        setPanelError(
          zh
            ? '当前没有可用的配额宿主账号。请先选一个已同意 GCP 条款的账号（或导入一个免费 Gmail 作配额宿主）。'
            : 'No ready quota host account found. Select a ToS-accepted account or import any free Gmail as a quota host.',
        );
        return;
      }
      setBusyAccountId(target.id);
      setPanelError('');
      try {
        const res = await api.shareAccountPublicAPI(host.id, [target.id], mode);
        for (const r of res.results || []) {
          applyInitResultToRow(r);
        }
        onAccountsChanged();
      } catch (err) {
        const parsed = extractResultFromError(err);
        if (parsed.needsTerms) {
          setPanelNeedsHostGuidance(true);
          setRowFeedback((prev) => ({
            ...prev,
            [host.id]: {
              ok: false,
              message: zh
                ? `宿主账号 ${host.email} 需要先点一次同意 GCP Universal 条款`
                : `Host account ${host.email} must accept GCP Universal ToS once`,
              needsTerms: true,
              termsUrl: parsed.termsUrl,
            },
          }));
        }
        setRowFeedback((prev) => ({
          ...prev,
          [target.id]: {
            ok: false,
            message: parsed.message,
            needsTerms: parsed.needsTerms,
            termsUrl: parsed.termsUrl,
          },
        }));
      } finally {
        setBusyAccountId('');
      }
    },
    [applyInitResultToRow, onAccountsChanged, readyHosts, selectedHost, zh],
  );

  const handleInitSelectedHost = useCallback(async () => {
    if (!selectedHost) return;
    setHostBusy(true);
    setPanelError('');
    try {
      const res = await api.initAccountPublicAPI(selectedHost.id);
      applyInitResultToRow(res);
      if (res.public_api_supported) {
        setPanelNeedsHostGuidance(false);
      }
      onAccountsChanged();
    } catch (err) {
      const parsed = extractResultFromError(err);
      setRowFeedback((prev) => ({
        ...prev,
        [selectedHost.id]: {
          ok: false,
          message: parsed.message,
          needsTerms: parsed.needsTerms,
          termsUrl: parsed.termsUrl,
        },
      }));
      if (parsed.needsTerms) {
        setPanelNeedsHostGuidance(true);
      }
      setPanelError(parsed.message);
      onAccountsChanged();
    } finally {
      setHostBusy(false);
    }
  }, [applyInitResultToRow, onAccountsChanged, selectedHost]);

  const handleBatchInit = useCallback(
    async (overrideMode?: BatchMode, customProjectId?: string, forceReinit?: boolean) => {
      setBatchBusy(true);
      setPanelError('');
      setExpanded(true);
      try {
        const mode = overrideMode || batchMode;
        const res = await api.batchInitPublicAPI({
          mode,
          host_account_id: mode === 'self_only' ? undefined : selectedHostId || undefined,
          custom_project_id: customProjectId?.trim() || undefined,
          force_reinit: forceReinit || undefined,
        });
        setBatchSummary(res);
        setPanelNeedsHostGuidance(Boolean(res.needs_host_guidance));
        for (const item of res.results || []) {
          if (item && item.account_id) {
            applyInitResultToRow(item);
          }
        }
        onAccountsChanged();
      } catch (err) {
        const parsed = extractResultFromError(err);
        setPanelError(parsed.message);
        if (parsed.needsTerms) {
          setPanelNeedsHostGuidance(true);
        }
      } finally {
        setBatchBusy(false);
      }
    },
    [applyInitResultToRow, batchMode, onAccountsChanged, selectedHostId],
  );

  if (colabAccounts.length === 0) {
    return null;
  }

  const allSchedulableReady =
    schedulableColab.length > 0 && unreadySchedulable.length === 0;
  const statusTone = allSchedulableReady
    ? 'emerald'
    : readySchedulable.length > 0 || readyHosts.length > 0
      ? 'amber'
      : 'coral';

  const hostFeedback = selectedHost ? rowFeedback[selectedHost.id] : undefined;

  return (
    <section
      id="public-api-v2-panel"
      className="ui-card scroll-mt-20 overflow-hidden transition-all"
    >
      {/* Compact Collapsible Summary Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-3">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="flex min-w-0 flex-1 items-center gap-3 text-left bg-transparent border-0 p-0 cursor-pointer"
        >
          <span
            className={cn(
              'grid h-9 w-9 shrink-0 place-items-center rounded-xl',
              allSchedulableReady
                ? 'bg-[var(--emerald-soft)] text-[var(--emerald-text)]'
                : 'bg-[var(--sky-soft)] text-[var(--sky-text)]',
            )}
          >
            <Cloud className="h-4.5 w-4.5" />
          </span>

          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-[13.5px] font-semibold text-fg">
                {zh ? 'VS Code v2 新协议通道' : 'Official VS Code v2 Protocol'}
              </span>
              <StatusPill tone="sky" size="xs">
                {zh ? '官方推荐 · 优先使用' : 'Recommended'}
              </StatusPill>
              <StatusPill tone={statusTone} size="xs" dot>
                {allSchedulableReady
                  ? zh
                    ? `自动接管中 ${readySchedulable.length}/${schedulableColab.length}`
                    : `Auto-active ${readySchedulable.length}/${schedulableColab.length}`
                  : zh
                    ? `已就绪 ${readySchedulable.length}/${schedulableColab.length}`
                    : `${readySchedulable.length}/${schedulableColab.length} ready`}
              </StatusPill>
              {autoRunning && (
                <StatusPill tone="sky" size="xs" icon={<Loader2 className="animate-spin" />}>
                  {zh ? '后台自动识别开通中…' : 'Auto-enabling…'}
                </StatusPill>
              )}
              {anyReadyHost && !allSchedulableReady && (
                <StatusPill tone="amber" size="xs">
                  {zh
                    ? `${unreadySchedulable.length} 个仍在旧协议 · 建议升级`
                    : `${unreadySchedulable.length} on legacy tunnel`}
                </StatusPill>
              )}
            </div>
            <p className="mt-0.5 text-[11.5px] text-fg-muted line-clamp-1">
              {allSchedulableReady
                ? zh
                  ? '强烈推荐使用官方新协议（200s 异步等卡、G4/A100 命中率远高于旧隧道且不易 503）；已自动接管全部调度账号，新导入号也会自动开通'
                  : 'Strongly recommended official protocol (200s async wait, far higher G4/A100 success than legacy tunnel); auto-active for all scheduling accounts'
                : autoRunning
                  ? zh
                    ? '程序正在后台自动为调度账号升级到官方新协议（优先独立自建，未同意条款自动宿主 1 对 1 代建），无需手动点击…'
                    : 'Automatically upgrading scheduling accounts to the official v2 protocol in the background…'
                  : readyHosts.length > 0
                    ? zh
                      ? `强烈建议全部升级新协议：旧 /tun/m/assign 接口易 30s 报 503 且 Google 将逐步下线；还有 ${unreadySchedulable.length} 个调度号待升级`
                      : `Upgrade strongly recommended: legacy /tun/m/assign hits 30s 503s and is being retired; ${unreadySchedulable.length} scheduling account(s) pending`
                    : zh
                      ? '强烈建议启用官方新协议（替代即将下线的旧隧道接口）：只需任意 1 个免费 Gmail 点一次 GCP 条款，即可自动 1 对 1 解锁全池纯 OAuth 账号'
                      : 'Strongly recommended over the retiring legacy tunnel: accept free GCP Terms once on any 1 Gmail to auto-unlock the whole OAuth pool'}
            </p>
          </div>
        </button>

        <div className="flex items-center gap-2 shrink-0">
          {!allSchedulableReady && readyHosts.length > 0 && (
            <ActionButton
              variant="primary"
              size="sm"
              loading={batchBusy}
              disabled={autoRunning}
              icon={<Zap />}
              onClick={() => void handleBatchInit('self_then_dedicated')}
              title={
                autoRunning
                  ? zh
                    ? '后台正在自动开通中，请稍候完成'
                    : 'Background auto-init is running'
                  : zh
                    ? '自动为每个未就绪账号先尝试独立自建，未同意条款的由宿主 1 对 1 代建免费配额项目'
                    : 'Try self-owned project first, then 1:1 dedicated free quota project via host'
              }
            >
              {zh
                ? `一键开通 (${unreadySchedulable.length})`
                : `Enable All (${unreadySchedulable.length})`}
            </ActionButton>
          )}
          {!allSchedulableReady && readyHosts.length === 0 && (
            <ActionButton
              variant="primary"
              size="sm"
              icon={<Sparkles />}
              onClick={() => setExpanded(true)}
            >
              {zh ? '查看开通引导' : 'Setup Guide'}
            </ActionButton>
          )}
          <button
            type="button"
            onClick={() => setExpanded((v) => !v)}
            className="inline-flex h-8 w-8 items-center justify-center rounded-lg border border-line-subtle bg-surface-muted/50 text-fg-muted hover:text-fg hover:bg-surface-muted transition cursor-pointer"
            aria-label={expanded ? 'Collapse' : 'Expand'}
          >
            {expanded ? <ChevronUp className="h-4 w-4" /> : <ChevronDown className="h-4 w-4" />}
          </button>
        </div>
      </div>

      {/* Expanded Management Center */}
      {expanded && (
        <div className="border-t border-line-faint bg-surface-subtle/35 px-4 py-3.5 space-y-3.5">
          {/* Always-visible New Protocol Recommendation & Plain-Language Explainer */}
          <div className="rounded-xl border border-[var(--sky-border,rgba(14,165,233,0.28))] bg-[var(--sky-soft)]/45 p-3.5 text-[12px]">
            <div className="flex items-start gap-2.5">
              <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-[var(--sky-text)]" />
              <div className="min-w-0 flex-1 space-y-1.5">
                <div className="flex flex-wrap items-center gap-2 font-semibold text-fg">
                  <span>
                    {zh
                      ? '为什么强烈建议尽量使用 VS Code v2 官方新协议？'
                      : 'Why should you always prefer the new VS Code v2 protocol?'}
                  </span>
                  <StatusPill tone="emerald" size="xs">
                    {zh ? '零费用 · 免绑卡 · 默认自动接管' : 'Free · No card · Auto-active'}
                  </StatusPill>
                </div>
                <ul className="m-0 grid grid-cols-1 gap-1.5 pl-4 text-[11.5px] leading-relaxed text-fg-muted md:grid-cols-3">
                  <li>
                    <strong className="text-fg">
                      {zh ? '抢 G4/A100 稳得多：' : 'Far higher G4/A100 success: '}
                    </strong>
                    {zh
                      ? '旧 /tun/m/assign 协议约 30 秒必报 503 且 Google 官方已计划逐步下线；新协议支持最长 200 秒异步等卡，显著降低 503 与风控概率。'
                      : 'Legacy /tun/m/assign times out at ~30s with HTTP 503 and is being retired; v2 waits up to 200s asynchronously.'}
                  </li>
                  <li>
                    <strong className="text-fg">
                      {zh ? '纯 OAuth 号免登录也能用：' : 'Works for OAuth-only accounts: '}
                    </strong>
                    {zh
                      ? '有各自条款的号会自动建独立免费 GCP 项目；未同意条款的号由任意 1 个已过条款的宿主号（含暂停调度的免费 Gmail）1 对 1 专属代建。'
                      : 'Accounts with GCP ToS create their own free project; others get 1:1 isolated free projects via any 1 ToS-accepted host (even a paused free Gmail).'}
                  </li>
                  <li>
                    <strong className="text-fg">
                      {zh ? '零费用、算力仍走各号余额：' : 'Zero GCP cost, own CU billing: '}
                    </strong>
                    {zh
                      ? 'GCP 配额项目完全免费且无需绑卡，GPU 算力 CU 仍完全从各 Colab 账号自己余额扣除；开通后无需手动切换，抢卡自动优先走新协议。'
                      : 'Quota projects are free without billing; compute units still charge each Colab account directly, and all grabs automatically use v2.'}
                  </li>
                </ul>
              </div>
            </div>
          </div>

          {/* Scenario Guidance Banner when ZERO hosts have accepted GCP Universal ToS */}
          {showFreeHostGuide && (
            <div className="rounded-xl border border-[var(--amber-border,rgba(245,158,11,0.35))] bg-[var(--amber-soft)]/55 p-3.5 text-[12px]">
              <div className="flex items-start gap-2.5">
                <Info className="mt-0.5 h-4 w-4 shrink-0 text-[var(--amber-text)]" />
                <div className="min-w-0 flex-1 space-y-2">
                  <div className="font-semibold text-fg">
                    {zh
                      ? '全池都是纯 OAuth 授权号、且未同意过 GCP 服务条款？3 步零费用解锁全部账号'
                      : 'All OAuth-only accounts without GCP Terms accepted? Unlock the entire pool in 3 free steps'}
                  </div>
                  <p className="leading-relaxed text-fg-muted">
                    {zh
                      ? 'Google 规定首次启用 colaboratory.googleapis.com 需要至少 1 个 Google 账号在网页上点击同意一次免费 GCP Universal 条款（零费用、无需绑信用卡、也不需要 Colab 付费会员）。该账号可以关闭算力调度、仅作为「免费配额宿主」，替池子里所有纯 OAuth Ultra 账号免登录 1 对 1 代建独立免费配额项目；算力 CU 依然完全走每个 Ultra 号自己余额。'
                      : 'Google requires at least 1 Google account to accept the free GCP Universal ToS once in a browser (no billing/credit card, no Colab Pro required). Import any personal free Gmail (you can leave GPU scheduling paused on it) to act as a Quota Host and unlock all OAuth-only Ultra accounts with 1:1 isolated free projects.'}
                  </p>
                  <div className="flex flex-wrap items-center gap-2 pt-0.5">
                    {onAddColab && (
                      <ActionButton
                        variant="primary"
                        size="sm"
                        icon={<UserPlus />}
                        onClick={onAddColab}
                      >
                        {zh ? '导入免费 Gmail 作配额宿主' : 'Import Free Gmail as Quota Host'}
                      </ActionButton>
                    )}
                    <a
                      href={GCP_UNIVERSAL_TERMS_URL}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center gap-1.5 rounded-lg border border-line-subtle bg-surface px-2.5 py-1.5 text-[12px] font-medium text-fg hover:bg-surface-muted transition no-underline"
                    >
                      <ExternalLink className="h-3.5 w-3.5" />
                      {zh ? '一键直达：同意 GCP Universal 条款' : 'Open GCP Universal Terms'}
                    </a>
                    {selectedHost && (
                      <ActionButton
                        variant="secondary"
                        size="sm"
                        loading={hostBusy}
                        icon={<RefreshCw />}
                        onClick={() => void handleInitSelectedHost()}
                      >
                        {zh
                          ? `我已同意，验证宿主 (${displayEmail(selectedHost.email)})`
                          : `Accepted — Verify Host`}
                      </ActionButton>
                    )}
                  </div>
                </div>
              </div>
            </div>
          )}

          {/* Mode & Quota Host Configuration Row */}
          <div className="grid grid-cols-1 gap-3 lg:grid-cols-12">
            {/* Strategy Mode */}
            <div className="lg:col-span-7 space-y-1.5">
              <div className="text-[11.5px] font-medium text-fg-muted">
                {zh ? '配额项目分配策略' : 'Quota Project Provisioning Strategy'}
              </div>
              <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
                {(
                  [
                    {
                      id: 'self_then_dedicated' as BatchMode,
                      title: zh ? '智能 1 对 1（推荐）' : 'Smart 1:1 (Rec.)',
                      desc: zh
                        ? '优先各自独立建项目；未同意条款的由宿主 1对1 专属代建，零交叉关联'
                        : 'Self-owned first; ToS-blocked get 1:1 isolated projects via host',
                    },
                    {
                      id: 'shared' as BatchMode,
                      title: zh ? '共享宿主项目（极速）' : 'Shared Host (Fast)',
                      desc: zh
                        ? '全部共用宿主的 1 个免费项目，30 秒极速全池开通'
                        : 'Reuse 1 host project for all accounts (~30s)',
                    },
                    {
                      id: 'self_only' as BatchMode,
                      title: zh ? '仅各号独立自建' : 'Self-Owned Only',
                      desc: zh
                        ? '只用各号自己建项目，未同意条款的给出直达链接'
                        : 'Only own projects; shows Terms links if needed',
                    },
                  ] as const
                ).map((opt) => {
                  const active = batchMode === opt.id;
                  return (
                    <button
                      key={opt.id}
                      type="button"
                      onClick={() => setBatchMode(opt.id)}
                      className={cn(
                        'rounded-xl border px-2.5 py-2 text-left transition cursor-pointer',
                        active
                          ? 'border-[var(--brand-ring,var(--sky-text))] bg-[var(--sky-soft)]/50 text-fg'
                          : 'border-line-subtle bg-surface hover:bg-surface-muted/40 text-fg',
                      )}
                    >
                      <div className="flex items-center justify-between gap-1 text-[12px] font-semibold">
                        <span>{opt.title}</span>
                        {active && <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-[var(--sky-text)]" />}
                      </div>
                      <p className="mt-0.5 text-[11px] leading-snug text-fg-muted">{opt.desc}</p>
                    </button>
                  );
                })}
              </div>
            </div>

            {/* Quota Host Selector */}
            <div className="lg:col-span-5 space-y-1.5">
              <div className="flex items-center justify-between text-[11.5px] font-medium text-fg-muted">
                <span>{zh ? '配额宿主账号（支持暂停中的免费 Gmail）' : 'Quota Host Account (Free/Paused OK)'}</span>
                <a
                  href={GCP_UNIVERSAL_TERMS_URL}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex items-center gap-1 text-[11px] text-[var(--sky-text)] hover:underline no-underline"
                >
                  {zh ? '条款直达' : 'Terms URL'}
                  <ExternalLink className="h-3 w-3" />
                </a>
              </div>

              <div className="flex items-center gap-2">
                <select
                  value={selectedHostId}
                  onChange={(e) => {
                    hostManuallySelectedRef.current = true;
                    setSelectedHostId(e.target.value);
                  }}
                  disabled={batchMode === 'self_only'}
                  className="h-9 min-w-0 flex-1 rounded-lg border border-line-subtle bg-surface px-2.5 text-[12px] text-fg focus:outline-none focus:ring-2 focus:ring-[var(--sky-text)]/30 disabled:opacity-50"
                >
                  {colabAccounts.map((a) => {
                    const tags: string[] = [];
                    if (a.public_api_supported) tags.push(zh ? 'v2就绪' : 'v2 ready');
                    else tags.push(zh ? '未初始化' : 'uninit');
                    if (a.subscription_tier === 'FREE') tags.push(zh ? '免费号·理想宿主' : 'FREE host');
                    else if (!a.enabled) tags.push(zh ? '暂停调度' : 'paused');
                    else tags.push(a.subscription_tier);
                    return (
                      <option key={a.id} value={a.id}>
                        {displayEmail(a.email)} ({tags.join(' · ')})
                      </option>
                    );
                  })}
                </select>
                {selectedHost && !selectedHost.public_api_supported && batchMode !== 'self_only' && (
                  <ActionButton
                    variant="secondary"
                    size="sm"
                    loading={hostBusy}
                    icon={<Zap />}
                    onClick={() => void handleInitSelectedHost()}
                    title={
                      zh
                        ? '先初始化/验证该宿主账号是否已同意 GCP Universal 条款'
                        : 'Initialize & verify this host account first'
                    }
                  >
                    {zh ? '激活宿主' : 'Init Host'}
                  </ActionButton>
                )}
              </div>

              {hostFeedback && !hostFeedback.ok && hostFeedback.needsTerms && selectedHost && (
                <div className="flex flex-wrap items-center gap-2 rounded-lg border border-[var(--amber-border,rgba(245,158,11,0.35))] bg-[var(--amber-soft)]/45 px-2.5 py-1.5 text-[11px] text-fg">
                  <AlertCircle className="h-3.5 w-3.5 shrink-0 text-[var(--amber-text)]" />
                  <span className="flex-1 min-w-0">
                    {zh
                      ? `宿主 ${displayEmail(selectedHost.email)} 尚未同意 GCP 条款：点右侧链接登录后点一次「同意」即可。`
                      : `Host ${displayEmail(selectedHost.email)} has not accepted GCP Terms yet.`}
                  </span>
                  <a
                    href={hostFeedback.termsUrl || GCP_UNIVERSAL_TERMS_URL}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex items-center gap-1 font-semibold text-[var(--sky-text)] hover:underline no-underline"
                  >
                    {zh ? '去同意 ↗' : 'Accept ↗'}
                  </a>
                </div>
              )}

              <div className="flex flex-wrap items-center gap-2 pt-0.5">
                <ActionButton
                  variant="primary"
                  size="sm"
                  loading={batchBusy}
                  disabled={autoRunning}
                  icon={<Zap />}
                  onClick={() => void handleBatchInit(undefined, undefined, unreadySchedulable.length === 0)}
                >
                  {batchBusy
                    ? zh
                      ? '正在建项目并等待 GCP 生效（约 30-75s）…'
                      : 'Provisioning & waiting for GCP propagation…'
                    : autoRunning
                      ? zh
                        ? '后台自动开通进行中…'
                        : 'Auto-init running…'
                      : zh
                        ? `一键为全部调度账号开通 (${unreadySchedulable.length > 0 ? `${unreadySchedulable.length} 待开通` : '复检'})`
                        : `Provision All Active (${unreadySchedulable.length > 0 ? `${unreadySchedulable.length} pending` : 'Re-check'})`}
                </ActionButton>
                <button
                  type="button"
                  onClick={() => setShowManualProject((v) => !v)}
                  className="inline-flex items-center gap-1 rounded-lg border border-line-subtle bg-surface px-2.5 py-1.5 text-[11.5px] text-fg-muted hover:text-fg cursor-pointer"
                >
                  <KeyRound className="h-3.5 w-3.5" />
                  {zh ? '手动填已有项目 ID' : 'Manual Project ID'}
                </button>
              </div>
            </div>
          </div>

          {/* Optional Manual Project ID Binder */}
          {showManualProject && (
            <div className="flex flex-wrap items-center gap-2 rounded-xl border border-line-faint bg-surface px-3 py-2.5 text-[12px]">
              <span className="text-fg-muted shrink-0">
                {zh ? '手动绑定已有 GCP 项目 ID：' : 'Bind existing GCP Project ID:'}
              </span>
              <input
                type="text"
                value={customProjectInput}
                onChange={(e) => setCustomProjectInput(e.target.value)}
                placeholder="e.g. colabhive-public-api-c7151195"
                className="h-8 min-w-[220px] flex-1 rounded-lg border border-line-subtle bg-surface-subtle px-2.5 font-mono text-[12px] text-fg focus:outline-none focus:ring-2 focus:ring-[var(--sky-text)]/30"
              />
              <ActionButton
                variant="secondary"
                size="sm"
                loading={batchBusy}
                disabled={!customProjectInput.trim()}
                onClick={() => void handleBatchInit(undefined, customProjectInput)}
              >
                {zh ? '绑定全部调度账号并检测' : 'Bind All & Verify'}
              </ActionButton>
            </div>
          )}

          {/* Batch Result / Error Summary */}
          {panelError && (
            <div className="flex items-start gap-2 rounded-xl border border-[var(--coral-border,rgba(239,68,68,0.3))] bg-[var(--coral-soft)]/50 px-3 py-2 text-[12px] text-[var(--coral-text)]">
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
              <span className="min-w-0 flex-1 break-words">{panelError}</span>
            </div>
          )}

          {batchSummary && (
            <div className="flex flex-wrap items-center gap-2 rounded-xl border border-line-faint bg-surface px-3 py-2 text-[12px]">
              <ShieldCheck className="h-4 w-4 shrink-0 text-[var(--emerald-text)]" />
              <span className="font-medium text-fg">
                {zh
                  ? `批量执行完成：新开通 ${batchSummary.newly_activated} · 原已就绪 ${batchSummary.already_ready} · 需同意条款 ${batchSummary.needs_terms_count} · 失败 ${batchSummary.failed_count}`
                  : `Batch complete: ${batchSummary.newly_activated} newly enabled · ${batchSummary.already_ready} already ready · ${batchSummary.needs_terms_count} need ToS · ${batchSummary.failed_count} failed`}
              </span>
              {batchSummary.host_email && (
                <StatusPill tone="sky" size="xs">
                  {zh ? `宿主: ${displayEmail(batchSummary.host_email)}` : `Host: ${displayEmail(batchSummary.host_email)}`}
                </StatusPill>
              )}
            </div>
          )}

          {/* Per-Account Status & Quick Actions List (ONLY actively scheduling Colab accounts) */}
          <div className="space-y-1.5">
            <div className="flex flex-wrap items-center justify-between gap-2 px-0.5 text-[11.5px] text-fg-muted">
              <span>
                {zh
                  ? `参与调度的 Colab 账号（${schedulableColab.length} 个）`
                  : `Scheduling Colab accounts (${schedulableColab.length})`}
              </span>
              {pausedColabCount > 0 && (
                <span>
                  {zh
                    ? `已自动隐藏 ${pausedColabCount} 个不参与调度的暂停账号（如需作免费宿主可在上方下拉框选择）`
                    : `${pausedColabCount} paused/non-scheduling account(s) hidden (still selectable as Quota Host above)`}
                </span>
              )}
            </div>

            <div className="rounded-xl border border-line-faint bg-surface divide-y divide-line-faint">
              {schedulableColab.length === 0 ? (
                <div className="px-3.5 py-4 text-center text-[12px] text-fg-muted">
                  {zh
                    ? '当前没有已开启调度的 Colab 账号；开启账号调度后，系统将自动识别并开通官方 v2 新协议。'
                    : 'No scheduling Colab accounts yet. Enable scheduling on any account to auto-activate the v2 protocol.'}
                </div>
              ) : (
                schedulableColab.map((acc) => {
                  const fb = rowFeedback[acc.id];
                  const isBusy = busyAccountId === acc.id;
                  const canDelegate =
                    !acc.public_api_supported &&
                    readyHosts.some((h) => h.id !== acc.id);
                  const isHostSlot = Boolean(acc.quota_project?.startsWith('colabhive-slot-'));

                  return (
                    <div key={acc.id} className="px-3 py-2.5 space-y-1.5">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex flex-wrap items-center gap-2 min-w-0">
                          <span className="text-[12.5px] font-medium text-fg truncate">
                            {displayEmail(acc.email)}
                          </span>
                          <StatusPill tone={acc.subscription_tier === 'AI_ULTRA' ? 'sky' : 'neutral'} size="xs">
                            {acc.subscription_tier}
                          </StatusPill>
                          {acc.public_api_supported ? (
                            <StatusPill tone="emerald" size="xs" dot>
                              {acc.quota_project
                                ? `v2 · ${acc.quota_project}`
                                : zh
                                  ? 'v2 已就绪'
                                  : 'v2 ready'}
                            </StatusPill>
                          ) : (
                            <StatusPill tone="amber" size="xs">
                              {acc.quota_project
                                ? zh
                                  ? `旧协议兜底 · 待验证 (${acc.quota_project})`
                                  : `Legacy fallback · unverified (${acc.quota_project})`
                                : zh
                                  ? '仍在旧协议 · 建议升级'
                                  : 'On legacy tunnel'}
                            </StatusPill>
                          )}
                          {acc.public_api_supported && (
                            <StatusPill tone="neutral" size="xs">
                              {isHostSlot
                                ? zh
                                  ? '1对1专属代建'
                                  : '1:1 Host Slot'
                                : zh
                                  ? '自有独立项目'
                                  : 'Self-Owned'}
                            </StatusPill>
                          )}
                          {fb?.mode && modeBadgeLabel(fb.mode, zh) && (
                            <StatusPill tone="sky" size="xs">
                              {modeBadgeLabel(fb.mode, zh)}
                            </StatusPill>
                          )}
                        </div>

                        <div className="flex flex-wrap items-center gap-1.5 shrink-0">
                          <ActionButton
                            variant="ghost"
                            size="sm"
                            loading={isBusy}
                            icon={<RefreshCw />}
                            onClick={() => void handleCheckOne(acc)}
                          >
                            {zh ? '检测' : 'Check'}
                          </ActionButton>
                          {!acc.public_api_supported ? (
                            <>
                              <ActionButton
                                variant="secondary"
                                size="sm"
                                loading={isBusy}
                                disabled={autoRunning || batchBusy}
                                icon={<Plus />}
                                onClick={() => void handleInitOne(acc)}
                                title={
                                  zh
                                    ? '用该账号自己的 OAuth 自动建独立免费项目并启用 colaboratory.googleapis.com'
                                    : 'Create/enable a dedicated free GCP project using this account'
                                }
                              >
                                {zh ? '自建开通' : 'Self Init'}
                              </ActionButton>
                              {canDelegate && (
                                <ActionButton
                                  variant="primary"
                                  size="sm"
                                  loading={isBusy}
                                  disabled={autoRunning || batchBusy}
                                  icon={<Zap />}
                                  onClick={() => void handleDedicatedUnlockOne(acc, 'dedicated')}
                                  title={
                                    zh
                                      ? '免登录该账号：由宿主号为其单独建 1 个 1 对 1 专属免费项目并授予 serviceUsageConsumer'
                                      : 'Unlock without browser login: create a 1:1 dedicated free project via host'
                                  }
                                >
                                  {zh ? '宿主 1对1 解锁' : '1:1 Host Unlock'}
                                </ActionButton>
                              )}
                            </>
                          ) : isHostSlot ? (
                            <ActionButton
                              variant="ghost"
                              size="sm"
                              loading={isBusy}
                              icon={<Plus />}
                              onClick={() => void handleInitOne(acc)}
                              title={
                                zh
                                  ? '若该账号已自行同意 GCP 条款，可尝试切换为该号自己名下的独立项目'
                                  : 'If this account has accepted GCP ToS, try switching to a self-owned project'
                              }
                            >
                              {zh ? '尝试转自建' : 'Try Self-Owned'}
                            </ActionButton>
                          ) : null}
                        </div>
                      </div>

                      {/* Per-row feedback & actionable ToS guidance */}
                      {fb && (
                        <div
                          className={cn(
                            'flex flex-wrap items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-[11.5px]',
                            fb.ok
                              ? 'bg-[var(--emerald-soft)]/45 text-[var(--emerald-text)]'
                              : fb.needsTerms
                                ? 'bg-[var(--amber-soft)]/50 text-fg'
                                : 'bg-[var(--coral-soft)]/45 text-[var(--coral-text)]',
                          )}
                        >
                          <span className="min-w-0 flex-1 break-words">
                            {fb.ok ? (
                              <CheckCircle2 className="mr-1 inline h-3.5 w-3.5 align-text-bottom" />
                            ) : (
                              <AlertCircle className="mr-1 inline h-3.5 w-3.5 align-text-bottom text-[var(--amber-text)]" />
                            )}
                            {fb.needsTerms
                              ? zh
                                ? '该账号未在网页同意过 GCP Universal 服务条款（免费、无需绑卡）。如果你能登该号可点右侧链接同意后重试；如果只有 OAuth 登不上，点「宿主 1对1 解锁」即可免登录开通。'
                                : 'This account has not accepted GCP Universal ToS yet (free, no credit card). Accept once via the link and retry, or use 1:1 Host Unlock without logging in.'
                              : fb.message}
                          </span>

                          {fb.needsTerms && (
                            <div className="flex flex-wrap items-center gap-1.5 shrink-0">
                              <a
                                href={fb.termsUrl || GCP_UNIVERSAL_TERMS_URL}
                                target="_blank"
                                rel="noopener noreferrer"
                                className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-surface px-2 py-1 text-[11px] font-medium text-fg hover:bg-surface-muted no-underline"
                              >
                                <ExternalLink className="h-3 w-3" />
                                {zh ? '前往同意条款' : 'Accept Terms'}
                              </a>
                              <button
                                type="button"
                                onClick={() => void handleInitOne(acc)}
                                disabled={isBusy}
                                className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-surface px-2 py-1 text-[11px] font-medium text-fg hover:bg-surface-muted cursor-pointer"
                              >
                                {isBusy ? <Loader2 className="h-3 w-3 animate-spin" /> : <RefreshCw className="h-3 w-3" />}
                                {zh ? '已同意，重试' : 'Retry'}
                              </button>
                              {canDelegate ? (
                                <button
                                  type="button"
                                  onClick={() => void handleDedicatedUnlockOne(acc, 'dedicated')}
                                  disabled={isBusy}
                                  className="inline-flex items-center gap-1 rounded-md bg-[var(--brand-bg)] px-2 py-1 text-[11px] font-medium text-white hover:opacity-90 cursor-pointer border-0"
                                >
                                  <Zap className="h-3 w-3" />
                                  {zh ? '免登录 1对1 解锁' : '1:1 Host Unlock'}
                                </button>
                              ) : (
                                onAddColab && (
                                  <button
                                    type="button"
                                    onClick={onAddColab}
                                    className="inline-flex items-center gap-1 rounded-md bg-[var(--brand-bg)] px-2 py-1 text-[11px] font-medium text-white hover:opacity-90 cursor-pointer border-0"
                                  >
                                    <UserPlus className="h-3 w-3" />
                                    {zh ? '导入免费号作宿主' : 'Add Free Host'}
                                  </button>
                                )
                              )}
                            </div>
                          )}
                        </div>
                      )}
                    </div>
                  );
                })
              )}
            </div>
          </div>
        </div>
      )}
    </section>
  );
}
