import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Clock,
  Download,
  FolderOpen,
  Info,
  Loader2,
  Monitor,
  Plus,
  Puzzle,
  RefreshCw,
  ShieldCheck,
  Sparkles,
  Terminal,
  Unplug,
  Zap,
} from 'lucide-react';
import type {
  Account,
  BrowserBridgeConnection,
  BrowserBridgeDesktopStatus,
  BrowserBridgeExtensionExportResult,
  BrowserBridgeStatus,
} from '../../types';
import { api } from '../../lib/api';
import { useI18n } from '../../i18n';
import { CopyButton } from '../layout/telemetryUi';
import { ActionButton, cn, IconButton, StatusPill } from '../ui/primitives';

export interface BrowserBridgePanelProps {
  accounts: Account[];
  isCloudMode: boolean;
  /** Opens the existing "Add Colab account" OAuth wizard when there are no Colab accounts yet. */
  onAddColab?: () => void;
  /** Lets the parent account list show per-account browser-channel online/offline badges. */
  onStatusChange?: (status: BrowserBridgeStatus | null) => void;
}

type BridgeMode = 'extension' | 'desktop';

function errorMessage(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  if (typeof err === 'string') return err;
  return 'Request failed';
}

function formatLocalTime(iso: string | undefined, locale: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '—';
  try {
    return d.toLocaleString(locale === 'zh-CN' ? 'zh-CN' : 'en-US', {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    });
  } catch {
    return d.toLocaleString();
  }
}

function connectorLabel(connector: string, zh: boolean): string {
  if (connector === 'extension') return zh ? '浏览器扩展' : 'Extension';
  if (connector === 'desktop_cdp') return zh ? '本机浏览器' : 'Desktop browser';
  return connector || (zh ? '浏览器' : 'Browser');
}

export function BrowserBridgePanel({
  accounts,
  isCloudMode,
  onAddColab,
  onStatusChange,
}: BrowserBridgePanelProps) {
  const { locale, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  const [status, setStatus] = useState<BrowserBridgeStatus | null>(null);
  const [desktop, setDesktop] = useState<BrowserBridgeDesktopStatus | null>(null);
  const [initialLoading, setInitialLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [actionError, setActionError] = useState('');
  const [refreshing, setRefreshing] = useState(false);
  const [expanded, setExpanded] = useState(false);

  const [mode, setMode] = useState<BridgeMode>('extension');
  const [selectedAccountId, setSelectedAccountId] = useState('');
  const [desktopBusy, setDesktopBusy] = useState(false);
  const [extExportBusy, setExtExportBusy] = useState(false);
  const [extExport, setExtExport] = useState<BrowserBridgeExtensionExportResult | null>(null);
  const [disconnectingId, setDisconnectingId] = useState('');
  const inFlightRef = useRef(false);
  const lastBridgeKeyRef = useRef('');

  const colabAccounts = useMemo(
    () => accounts.filter((a) => (a.provider || 'colab') === 'colab'),
    [accounts],
  );

  const connections = useMemo(() => status?.connections || [], [status]);
  const enabled = Boolean(status?.enabled);

  const connectionsByAccount = useMemo(() => {
    const map = new Map<string, BrowserBridgeConnection>();
    for (const conn of connections) {
      map.set(conn.account_id, conn);
    }
    return map;
  }, [connections]);

  const selectedAccount = useMemo(
    () => colabAccounts.find((a) => a.id === selectedAccountId) || null,
    [colabAccounts, selectedAccountId],
  );

  useEffect(() => {
    const open = () => setExpanded(true);
    window.addEventListener('colabhive:open-browser-bridge', open);
    return () => window.removeEventListener('colabhive:open-browser-bridge', open);
  }, []);

  useEffect(() => {
    if (selectedAccountId && colabAccounts.some((a) => a.id === selectedAccountId)) return;
    const usable = (a: Account) =>
      a.enabled && a.health !== 'AUTH_EXPIRED' && a.health !== 'REVOKED_BY_USER';
    const preferred =
      colabAccounts.find((a) => usable(a) && a.active_assignments === 0) ||
      colabAccounts.find(usable) ||
      colabAccounts[0];
    setSelectedAccountId(preferred?.id || '');
  }, [colabAccounts, selectedAccountId]);

  const refresh = useCallback(async (manual = false) => {
    if (inFlightRef.current) return;
    inFlightRef.current = true;
    if (manual) setRefreshing(true);
    try {
      const [bridgeRes, desktopRes] = await Promise.allSettled([
        api.getBrowserBridgeStatus(),
        api.getBrowserBridgeDesktopStatus(),
      ]);
      if (bridgeRes.status === 'fulfilled') {
        setStatus(bridgeRes.value);
        setLoadError('');
      } else {
        setLoadError(errorMessage(bridgeRes.reason));
      }
      if (desktopRes.status === 'fulfilled') {
        setDesktop(desktopRes.value);
      }
    } finally {
      inFlightRef.current = false;
      setInitialLoading(false);
      if (manual) setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    const tick = () => {
      if (typeof document === 'undefined' || !document.hidden) void refresh();
    };
    void tick();
    const id = window.setInterval(tick, 2500);
    const onVisibility = () => {
      if (typeof document === 'undefined' || !document.hidden) void refresh();
    };
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisibility);
    }
    return () => {
      window.clearInterval(id);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisibility);
      }
    };
  }, [refresh]);

  useEffect(() => {
    if (!onStatusChange) return;
    const key = status
      ? JSON.stringify({
          enabled: Boolean(status.enabled),
          connections: (status.connections || []).map((c) => [
            c.connection_id,
            c.account_id,
            c.busy,
            c.connector,
            c.version || '',
            c.connected_at || '',
            c.page_url || '',
          ]),
        })
      : '';
    if (lastBridgeKeyRef.current === key) return;
    lastBridgeKeyRef.current = key;
    onStatusChange(status);
  }, [status, onStatusChange]);

  const selectedConnection = selectedAccount
    ? connectionsByAccount.get(selectedAccount.id)
    : undefined;
  const desktopInstances = useMemo(() => desktop?.instances || [], [desktop]);
  const runningDesktopInstances = useMemo(
    () => desktopInstances.filter((inst) => inst.running),
    [desktopInstances],
  );
  const selectedDesktopRunning = Boolean(
    selectedAccount &&
      runningDesktopInstances.some((inst) => inst.account_id === selectedAccount.id),
  );
  const desktopConnection =
    desktop?.account_id ? connectionsByAccount.get(desktop.account_id) : undefined;

  const handleLaunchDesktop = useCallback(async () => {
    if (!enabled) {
      setActionError(
        zh
          ? 'Browser Bridge 后端未启用，无法启动本机浏览器。'
          : 'Browser Bridge is disabled on the server, so the local browser cannot be launched.',
      );
      return;
    }
    if (!selectedAccount) {
      setActionError(
        zh
          ? '请先添加并选择一个 Google Colab 账号。'
          : 'Add and select a Google Colab account first.',
      );
      return;
    }
    setDesktopBusy(true);
    setActionError('');
    try {
      await api.launchBrowserBridgeDesktop({ account_id: selectedAccount.id });
      await refresh();
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setDesktopBusy(false);
    }
  }, [enabled, refresh, selectedAccount, zh]);

  const handleStopDesktop = useCallback(
    async (accountId?: string) => {
      setDesktopBusy(true);
      setActionError('');
      try {
        await api.stopBrowserBridgeDesktop(accountId ? { account_id: accountId } : undefined);
        await refresh();
      } catch (err) {
        setActionError(errorMessage(err));
      } finally {
        setDesktopBusy(false);
      }
    },
    [refresh],
  );

  const handleDisconnect = useCallback(
    async (conn: BrowserBridgeConnection) => {
      setDisconnectingId(conn.connection_id);
      setActionError('');
      try {
        await api.disconnectBrowserBridge({ connection_id: conn.connection_id });
        await refresh();
      } catch (err) {
        setActionError(errorMessage(err));
      } finally {
        setDisconnectingId('');
      }
    },
    [refresh],
  );

  const handleExportExtension = useCallback(async () => {
    setExtExportBusy(true);
    setActionError('');
    try {
      const res = await api.exportBrowserBridgeExtension({ open_folder: true });
      setExtExport(res);
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setExtExportBusy(false);
    }
  }, []);

  const handleDownloadExtensionZip = useCallback(async () => {
    setExtExportBusy(true);
    setActionError('');
    try {
      await api.downloadBrowserBridgeExtensionZip();
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setExtExportBusy(false);
    }
  }, []);

  if (initialLoading && !status && !desktop) {
    return (
      <section
        id="browser-bridge-panel"
        className="ui-card scroll-mt-20 flex items-center gap-3 px-3.5 py-3"
      >
        <span className="grid h-9 w-9 place-items-center rounded-xl bg-[var(--brand-bg)] text-[#fcd34d]">
          <Sparkles className="h-4 w-4" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13.5px] font-semibold text-fg">Browser Bridge</div>
          <div className="mt-0.5 flex items-center gap-1.5 text-[11.5px] text-fg-muted">
            <Loader2 className="h-3 w-3 animate-spin" />
            {zh ? '正在检查浏览器通道状态…' : 'Checking browser channel status…'}
          </div>
        </div>
      </section>
    );
  }

  const serverOrigin =
    typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:7860';
  const cliCommand = selectedAccount
    ? `colabhive browser-host --server ${serverOrigin} --account-email ${selectedAccount.email}`
    : `colabhive browser-host --server ${serverOrigin} --account-email <account-email>`;
  const desktopUnavailable = desktop != null && desktop.available === false;
  const selectedAuthUnhealthy =
    selectedAccount != null &&
    (selectedAccount.health === 'AUTH_EXPIRED' || selectedAccount.health === 'REVOKED_BY_USER');

  const anyBusy = connections.some((c) => c.busy);
  const primaryConn = connections[0];
  const statusTone = loadError && !status
    ? 'rose'
    : !enabled
      ? 'rose'
      : connections.length > 0
        ? anyBusy
          ? 'amber'
          : 'emerald'
        : 'neutral';
  const statusLabel =
    loadError && !status
      ? zh
        ? '状态不可用'
        : 'Status unavailable'
      : !enabled
        ? zh
          ? '后端未启用'
          : 'Backend disabled'
        : connections.length > 0
          ? anyBusy
            ? zh
              ? '抢卡中'
              : 'Grabbing'
            : zh
              ? `${connections.length} 个浏览器在线`
              : `${connections.length} browser${connections.length === 1 ? '' : 's'} online`
          : zh
            ? '尚未连接浏览器'
            : 'No browser connected';

  const headerSubtitle = primaryConn
    ? `${displayEmail(primaryConn.account_email)}${connections.length > 1 ? ` +${connections.length - 1}` : ''} · ${connectorLabel(primaryConn.connector, zh)}`
    : zh
      ? '可选增强通道 · 仅在需要本机浏览器补充抢卡时连接（日常推荐优先使用上方 VS Code v2 新协议）'
      : 'Optional companion channel · connect local browser when needed (VS Code v2 protocol above is recommended by default)';

  return (
    <section
      id="browser-bridge-panel"
      className="ui-card scroll-mt-20 overflow-hidden"
    >
      <div className="flex items-center gap-3 px-3.5 py-3">
        <span className="grid h-9 w-9 shrink-0 place-items-center rounded-xl bg-[var(--brand-bg)] text-[#fcd34d] shadow-[var(--shadow-control)]">
          <Sparkles className="h-4 w-4" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
            <h3 className="text-[13.5px] font-semibold leading-tight text-fg">Browser Bridge</h3>
            <span className="text-[11px] text-fg-muted">
              {zh ? '真实浏览器抢卡通道' : 'Real-browser grab channel'}
            </span>
          </div>
          <p className="mt-1 truncate text-[11.5px] text-fg-secondary" title={headerSubtitle}>
            {headerSubtitle}
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <StatusPill tone={statusTone} size="xs" dot>
            {statusLabel}
          </StatusPill>
          <IconButton
            label={zh ? '刷新 Browser Bridge 状态' : 'Refresh Browser Bridge status'}
            size="sm"
            onClick={() => void refresh(true)}
            disabled={refreshing}
          >
            <RefreshCw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
          </IconButton>
          <button
            type="button"
            onClick={() => setExpanded((v) => !v)}
            aria-expanded={expanded}
            className="ui-btn ui-btn-secondary ui-btn-xs shrink-0"
          >
            {expanded ? <ChevronUp className="h-3.5 w-3.5" /> : <ChevronDown className="h-3.5 w-3.5" />}
            <span>{expanded ? (zh ? '收起' : 'Collapse') : zh ? '配置' : 'Setup'}</span>
          </button>
        </div>
      </div>

      {expanded && (
        <div className="space-y-3 border-t border-line-faint px-3.5 py-3">
          {loadError && (
            <div
              role="alert"
              className="flex flex-wrap items-start justify-between gap-2 rounded-xl border px-3 py-2 text-[12px]"
              style={{
                color: 'var(--tone-fg)',
                backgroundColor: 'var(--tone-soft)',
                borderColor: 'var(--tone-border)',
              }}
              data-tone="rose"
            >
              <div className="flex min-w-0 flex-1 items-start gap-2">
                <AlertCircle className="mt-px h-4 w-4 shrink-0" />
                <div className="min-w-0">
                  <div className="break-words">
                    {zh
                      ? `无法获取 Browser Bridge 状态：${loadError}`
                      : `Unable to load Browser Bridge status: ${loadError}`}
                  </div>
                  <div className="mt-0.5 text-[11px] opacity-80">
                    {zh
                      ? '请确认 ColabHive 后端已启动，并在需要时完成管理令牌登录。'
                      : 'Make sure the ColabHive backend is running and you are signed in with the admin token when required.'}
                  </div>
                </div>
              </div>
              <ActionButton
                variant="secondary"
                size="xs"
                icon={<RefreshCw className="h-3 w-3" />}
                onClick={() => void refresh(true)}
              >
                {zh ? '重试' : 'Retry'}
              </ActionButton>
            </div>
          )}

          {status && !enabled && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-xl border px-3 py-2 text-[12px]"
              style={{
                color: 'var(--tone-fg)',
                backgroundColor: 'var(--tone-soft)',
                borderColor: 'var(--tone-border)',
              }}
              data-tone="amber"
            >
              <Info className="mt-px h-4 w-4 shrink-0" />
              <span>
                {zh
                  ? '当前后端未启用 Browser Bridge（可能由旧版本或测试服务启动）。升级/重启 ColabHive 后即可使用；现有 OAuth 抢卡不受影响。'
                  : 'Browser Bridge is not enabled on this backend (for example an older or test server). Restart/upgrade ColabHive to use it; existing OAuth grabs are unaffected.'}
              </span>
            </div>
          )}

          {actionError && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-xl border px-3 py-2 text-[12px]"
              style={{
                color: 'var(--tone-fg)',
                backgroundColor: 'var(--tone-soft)',
                borderColor: 'var(--tone-border)',
              }}
              data-tone="rose"
            >
              <AlertCircle className="mt-px h-4 w-4 shrink-0" />
              <span className="break-words">{actionError}</span>
            </div>
          )}

          {colabAccounts.length === 0 && (
            <div
              className="flex flex-wrap items-center justify-between gap-2 rounded-xl border px-3 py-2 text-[12px]"
              style={{
                color: 'var(--tone-fg)',
                backgroundColor: 'var(--tone-soft)',
                borderColor: 'var(--tone-border)',
              }}
              data-tone="amber"
            >
              <div className="flex min-w-0 flex-1 items-center gap-2">
                <Info className="h-4 w-4 shrink-0" />
                <span>
                  {zh
                    ? '还没有 Google Colab 账号。先添加并登录一个账号，再回来连接浏览器通道。'
                    : 'No Google Colab account yet. Add and sign in to one, then connect the browser channel.'}
                </span>
              </div>
              {onAddColab && (
                <ActionButton
                  variant="primary"
                  size="xs"
                  icon={<Plus className="h-3.5 w-3.5" />}
                  onClick={onAddColab}
                >
                  {zh ? '添加 Colab 账号' : 'Add Colab account'}
                </ActionButton>
              )}
            </div>
          )}

          <div className="grid gap-2.5 lg:grid-cols-[minmax(0,1fr)_auto] lg:items-center">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <label
                htmlFor="browser-bridge-account"
                className="shrink-0 text-[11px] font-medium uppercase tracking-[0.08em] text-fg-muted"
              >
                {zh ? '绑定账号' : 'Account'}
              </label>
              <select
                id="browser-bridge-account"
                className="ui-input min-w-0 flex-1 py-1.5 text-[12px]"
                value={selectedAccountId}
                onChange={(e) => {
                  setSelectedAccountId(e.target.value);
                  setActionError('');
                }}
              >
                {colabAccounts.length === 0 && (
                  <option value="">
                    {zh ? '先添加一个 Google Colab 账号' : 'Add a Google Colab account first'}
                  </option>
                )}
                {colabAccounts.map((a) => {
                  const connected = connectionsByAccount.has(a.id);
                  return (
                    <option key={a.id} value={a.id}>
                      {displayEmail(a.email)} · {a.subscription_tier}
                      {a.active_assignments > 0 ? ` · ${a.active_assignments} active` : ''}
                      {connected ? (zh ? ' · 浏览器已连接' : ' · browser connected') : ''}
                      {!a.enabled ? (zh ? ' · 已暂停' : ' · paused') : ''}
                    </option>
                  );
                })}
              </select>
              {selectedAccount ? (
                selectedConnection ? (
                  <StatusPill
                    tone={selectedConnection.busy ? 'amber' : 'emerald'}
                    size="xs"
                    dot
                  >
                    {selectedConnection.busy
                      ? zh
                        ? `${connectorLabel(selectedConnection.connector, zh)} 抢卡中`
                        : `${connectorLabel(selectedConnection.connector, zh)} grabbing`
                      : zh
                        ? `${connectorLabel(selectedConnection.connector, zh)} 已连接`
                        : `${connectorLabel(selectedConnection.connector, zh)} connected`}
                  </StatusPill>
                ) : (
                  <StatusPill tone="neutral" size="xs" dot>
                    {zh ? '离线 · 回退 OAuth' : 'Offline · OAuth fallback'}
                  </StatusPill>
                )
              ) : null}
            </div>

            <div className="flex items-center gap-1 rounded-lg border border-line-faint bg-surface-1 p-0.5">
              <button
                type="button"
                onClick={() => {
                  setMode('extension');
                  setActionError('');
                }}
                aria-pressed={mode === 'extension'}
                className={cn(
                  'inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-[11.5px] font-medium transition-colors cursor-pointer',
                  mode === 'extension'
                    ? 'bg-surface-2 text-fg shadow-[var(--shadow-control)]'
                    : 'text-fg-muted hover:text-fg',
                )}
              >
                <Puzzle className="h-3.5 w-3.5" />
                {zh ? '浏览器扩展' : 'Extension'}
              </button>
              <button
                type="button"
                onClick={() => {
                  setMode('desktop');
                  setActionError('');
                }}
                aria-pressed={mode === 'desktop'}
                className={cn(
                  'inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-[11.5px] font-medium transition-colors cursor-pointer',
                  mode === 'desktop'
                    ? 'bg-surface-2 text-fg shadow-[var(--shadow-control)]'
                    : 'text-fg-muted hover:text-fg',
                )}
              >
                <Monitor className="h-3.5 w-3.5" />
                {zh ? '本机浏览器' : 'Local browser'}
              </button>
            </div>
          </div>

          {selectedAccount && !selectedAccount.enabled && (
            <p className="text-[11.5px] leading-relaxed text-[var(--amber-text)]">
              {zh
                ? '该账号当前已暂停调度；浏览器通道可以预先连接，但恢复启用后才会用于抢卡。'
                : 'This account is paused. You can connect the browser now, but grabs will only use it after you re-enable it.'}
            </p>
          )}
          {selectedAuthUnhealthy && (
            <p className="text-[11.5px] leading-relaxed text-[var(--amber-text)]">
              {zh
                ? '该账号的 OAuth 登录态已失效；请同步重新授权 OAuth——虽然抢卡可走浏览器通道，但算力池调度、定时保活、1 小时代理 Token 续期及停机释放仍依赖有效 OAuth。'
                : 'This account’s OAuth session is unhealthy. Please re-authorize OAuth as well — Browser Bridge handles allocation, but pool scheduling, keepalive, 1h proxy token refresh, and teardown still require a valid OAuth token.'}
            </p>
          )}

          {mode === 'extension' ? (
            <div className="rounded-xl border border-line-faint bg-surface-1/70 p-3 space-y-2">
              {isCloudMode ? (
                <div
                  className="flex items-start gap-2 rounded-lg border px-2.5 py-2 text-[11.5px] leading-relaxed"
                  style={{
                    color: 'var(--tone-fg)',
                    backgroundColor: 'var(--tone-soft)',
                    borderColor: 'var(--tone-border)',
                  }}
                  data-tone="amber"
                >
                  <Info className="mt-px h-3.5 w-3.5 shrink-0" />
                  <span>
                    {zh
                      ? 'Cloud 模式不支持扩展的本地一键连接，请切到「本机浏览器」并运行下方 browser-host CLI。'
                      : 'Cloud mode does not support the extension’s local one-click connect. Switch to Local browser and use the browser-host CLI below.'}
                  </span>
                </div>
              ) : (
                <div className="flex items-start gap-2 text-[12px] leading-relaxed text-fg-secondary">
                  <span className="mt-0.5 grid h-5 w-5 shrink-0 place-items-center rounded-md bg-[var(--emerald-soft)] text-[var(--emerald-text)]">
                    <Zap className="h-3 w-3" />
                  </span>
                  <div className="min-w-0 space-y-1">
                    <div className="font-medium text-fg">
                      {zh
                        ? '本机桌面端无需配对码，支持单浏览器多账号并行'
                        : 'No pairing code — multi-account concurrent local connect'}
                    </div>
                    <p className="text-[11.5px] text-fg-muted">
                      {zh
                        ? '扩展已直接内嵌在 ColabHive 程序内：点下方按钮一键释放并打开目录，在 Chrome/Edge 加载后，可在扩展弹窗连续一键接入多个 Google 账号（自动分配独立 Colab 标签页并行抢卡）。'
                        : 'The extension is embedded right inside ColabHive: extract & load it in Chrome/Edge, then connect multiple Google accounts in one browser (each gets its own Colab tab for parallel grabbing).'}
                    </p>
                  </div>
                </div>
              )}

              <div className="flex flex-wrap items-center gap-2 pt-0.5">
                {!isCloudMode && !desktopUnavailable ? (
                  <ActionButton
                    variant="primary"
                    size="sm"
                    icon={<FolderOpen className="h-3.5 w-3.5" />}
                    loading={extExportBusy}
                    onClick={() => void handleExportExtension()}
                  >
                    {zh ? '一键释放并打开扩展目录' : 'Extract & open extension folder'}
                  </ActionButton>
                ) : null}
                <ActionButton
                  variant="secondary"
                  size="sm"
                  icon={<Download className="h-3.5 w-3.5" />}
                  loading={extExportBusy && (isCloudMode || desktopUnavailable)}
                  disabled={desktopUnavailable}
                  onClick={() => void handleDownloadExtensionZip()}
                >
                  {zh ? '下载扩展包 (.zip)' : 'Download extension (.zip)'}
                </ActionButton>
                <div className="inline-flex items-center gap-1 rounded-lg border border-line-faint bg-surface-1 px-2 py-1 text-[11px] text-fg-muted">
                  <code>chrome://extensions</code>
                  <CopyButton text="chrome://extensions" label={zh ? '复制地址' : 'Copy URL'} />
                </div>
              </div>

              {extExport && (
                <div className="rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 space-y-1.5 text-[11.5px]">
                  <div className="flex flex-wrap items-center gap-1.5 text-[var(--emerald-text)]">
                    <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
                    <span>
                      {zh
                        ? `已释放扩展 v${extExport.version || '1.0.0'}（${extExport.files.length} 个文件）${extExport.opened ? '并已打开目录' : ''}；在 chrome://extensions 打开开发者模式 →「加载已解压的扩展程序」选择下方目录即可：`
                        : `Extracted extension v${extExport.version || '1.0.0'} (${extExport.files.length} files)${extExport.opened ? ' and opened folder' : ''}; enable Developer mode in chrome://extensions → Load unpacked and select:`}
                    </span>
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5">
                    <code className="min-w-0 flex-1 truncate rounded-md border border-line bg-surface-2 px-2 py-1 text-[11px] text-fg" title={extExport.path}>
                      {extExport.path}
                    </code>
                    <CopyButton text={extExport.path} label={zh ? '复制路径' : 'Copy path'} />
                  </div>
                </div>
              )}

              <details className="group">
                <summary className="cursor-pointer text-[11.5px] font-medium text-fg-muted hover:text-fg">
                  {zh ? '首次使用？查看扩展安装步骤' : 'First time? Show extension install steps'}
                </summary>
                <ol className="mt-2 list-decimal space-y-1 pl-4 text-[11.5px] leading-relaxed text-fg-secondary">
                  <li>
                    {zh ? (
                      <>
                        点上方「一键释放并打开扩展目录」（自动释放到 <code className="text-[11px]">~/.colabhive/browser-extension</code>，升级后点一次即同步更新）。
                      </>
                    ) : (
                      <>
                        Click <strong>Extract &amp; open extension folder</strong> above (writes to <code className="text-[11px]">~/.colabhive/browser-extension</code>; click again after upgrades to refresh).
                      </>
                    )}
                  </li>
                  <li>
                    {zh ? (
                      <>
                        Chrome / Edge 地址栏打开 <code className="text-[11px]">chrome://extensions</code> → 开启右上角「开发者模式」→「加载已解压的扩展程序」→ 选中刚释放的目录。
                      </>
                    ) : (
                      <>
                        Open <code className="text-[11px]">chrome://extensions</code> in Chrome/Edge → enable Developer mode → Load unpacked → select the extracted folder.
                      </>
                    )}
                  </li>
                  <li>
                    {zh
                      ? '在同一浏览器登录目标 Google 账号，点扩展图标 → 选择账号 →「一键连接」；看到「已连接」后抢 G4/H100/A100 会自动优先走浏览器通道。'
                      : 'Sign in to the target Google account in that browser, open the extension popup → pick the account → one-click Connect. Grabs for G4/H100/A100 will prefer the browser channel.'}
                  </li>
                </ol>
              </details>
              {selectedConnection && (
                <span className="inline-flex items-center gap-1.5 text-[11.5px] text-[var(--emerald-text)]">
                  <CheckCircle2 className="h-3.5 w-3.5" />
                  {zh
                    ? '该账号浏览器通道已在线，抢卡会自动优先使用它。'
                    : 'Browser channel is online for this account; grabs will prefer it.'}
                </span>
              )}
            </div>
          ) : (
            <div className="rounded-xl border border-line-faint bg-surface-1/70 p-3 space-y-2.5">
              <p className="text-[11.5px] leading-relaxed text-fg-secondary">
                {zh
                  ? '由 ColabHive 为每个账号启动独立隔离的 Chrome/Edge 窗口并自动打开 Colab notebook；支持同时多开多个账号并行抢卡，无需安装扩展。'
                  : 'ColabHive launches an isolated Chrome/Edge profile per account and opens Colab automatically. Supports launching multiple accounts concurrently with no extension needed.'}
              </p>
              {isCloudMode ? (
                <div className="flex items-start gap-2 rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] text-fg-secondary">
                  <Info className="mt-px h-3.5 w-3.5 shrink-0 text-fg-muted" />
                  <span>
                    {zh
                      ? '当前是 Cloud 模式，服务端不会启动浏览器。请在本机运行下方 browser-host 命令连接此服务器。'
                      : 'Cloud mode does not launch a browser server-side. Run the browser-host command below on your own machine.'}
                  </span>
                </div>
              ) : desktopUnavailable ? (
                <div className="flex items-start gap-2 rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] text-fg-secondary">
                  <Info className="mt-px h-3.5 w-3.5 shrink-0 text-fg-muted" />
                  <span>
                    {zh
                      ? '当前服务未提供一键启动本机浏览器（例如静态演示环境）。请使用浏览器扩展或下方 CLI。'
                      : 'This server does not expose one-click local browser launch (for example a static demo). Use the extension or the CLI below.'}
                  </span>
                </div>
              ) : desktop && !desktop.browser_installed ? (
                <div className="flex items-start gap-2 rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] text-fg-secondary">
                  <AlertCircle className="mt-px h-3.5 w-3.5 shrink-0 text-[var(--amber-text)]" />
                  <span>
                    {zh
                      ? '本机未检测到 Chrome / Edge。请先安装，或用 CLI `--browser` 指定路径。'
                      : 'No Chrome/Edge found on this machine. Install one or pass `--browser` to the CLI.'}
                  </span>
                </div>
              ) : null}

              <div className="flex flex-wrap items-center gap-2">
                <ActionButton
                  variant="primary"
                  size="sm"
                  icon={
                    selectedDesktopRunning ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Monitor className="h-3.5 w-3.5" />
                    )
                  }
                  loading={desktopBusy}
                  disabled={
                    !selectedAccount ||
                    !enabled ||
                    isCloudMode ||
                    desktopUnavailable ||
                    selectedDesktopRunning ||
                    Boolean(desktop && !desktop.browser_installed)
                  }
                  onClick={() => void handleLaunchDesktop()}
                >
                  {selectedDesktopRunning
                    ? zh
                      ? '该账号本机浏览器运行中'
                      : 'Running for this account'
                    : runningDesktopInstances.length > 0
                      ? zh
                        ? '再启动一个账号的本机浏览器'
                        : 'Launch another local browser'
                      : zh
                        ? '启动本机浏览器并登录'
                        : 'Launch local browser & sign in'}
                </ActionButton>
                {runningDesktopInstances.length > 0 && (
                  <ActionButton
                    variant="secondary"
                    size="sm"
                    icon={<Unplug className="h-3.5 w-3.5" />}
                    loading={desktopBusy}
                    onClick={() => void handleStopDesktop()}
                  >
                    {runningDesktopInstances.length > 1
                      ? zh
                        ? `全部停止 (${runningDesktopInstances.length})`
                        : `Stop all (${runningDesktopInstances.length})`
                      : zh
                        ? '停止'
                        : 'Stop'}
                  </ActionButton>
                )}
              </div>

              {runningDesktopInstances.length > 0 ? (
                <div className="space-y-1.5">
                  {runningDesktopInstances.map((inst) => {
                    const instConn = connectionsByAccount.get(inst.account_id);
                    return (
                      <div
                        key={inst.account_id}
                        className="rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] leading-relaxed text-fg-secondary space-y-1"
                      >
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="flex flex-wrap items-center gap-2 min-w-0">
                            <StatusPill
                              tone={
                                instConn
                                  ? instConn.busy
                                    ? 'amber'
                                    : 'emerald'
                                  : 'amber'
                              }
                              size="xs"
                              dot
                            >
                              {instConn
                                ? instConn.busy
                                  ? zh
                                    ? '已连接 · 抢卡中'
                                    : 'Connected · grabbing'
                                  : zh
                                    ? '已连接 · 在线'
                                    : 'Connected · online'
                                : zh
                                  ? '等待登录'
                                  : 'Waiting for sign-in'}
                            </StatusPill>
                            <span className="truncate font-medium text-fg">
                              {displayEmail(inst.account_email || inst.account_id)}
                            </span>
                            {inst.started_at && (
                              <span className="text-fg-muted">
                                · {formatLocalTime(inst.started_at, locale)}
                              </span>
                            )}
                          </div>
                          <ActionButton
                            variant="secondary"
                            size="xs"
                            icon={<Unplug className="h-3 w-3" />}
                            loading={desktopBusy}
                            onClick={() => void handleStopDesktop(inst.account_id)}
                          >
                            {zh ? '停止' : 'Stop'}
                          </ActionButton>
                        </div>
                        {inst.last_log && <div className="break-words text-fg-muted">{inst.last_log}</div>}
                      </div>
                    );
                  })}
                </div>
              ) : desktop?.running ? (
                <div className="rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] leading-relaxed text-fg-secondary space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <StatusPill
                      tone={
                        desktopConnection
                          ? desktopConnection.busy
                            ? 'amber'
                            : 'emerald'
                          : 'amber'
                      }
                      size="xs"
                      dot
                    >
                      {desktopConnection
                        ? desktopConnection.busy
                          ? zh
                            ? '已连接 · 抢卡中'
                            : 'Connected · grabbing'
                          : zh
                            ? '已连接 · 在线'
                            : 'Connected · online'
                        : zh
                          ? '等待登录'
                          : 'Waiting for sign-in'}
                    </StatusPill>
                    <span>
                      {desktop.account_email || desktop.account_id || '—'}
                    </span>
                    {desktop.started_at && (
                      <span className="text-fg-muted">
                        · {formatLocalTime(desktop.started_at, locale)}
                      </span>
                    )}
                  </div>
                  {desktop.last_log && <div className="break-words text-fg-muted">{desktop.last_log}</div>}
                </div>
              ) : null}
              {desktop?.last_error && !desktop.running && (
                <div className="rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2 text-[11.5px] text-[var(--rose-text)] break-words">
                  {desktop.last_error}
                </div>
              )}

              <div className="space-y-1.5">
                <div className="flex items-center gap-1.5 text-[11px] text-fg-muted">
                  <Terminal className="h-3.5 w-3.5" />
                  {zh ? 'CLI 方式（本地/远程服务器均可）' : 'CLI alternative (local or remote server)'}
                </div>
                <div className="flex flex-wrap items-center gap-1.5">
                  <code className="min-w-0 flex-1 truncate rounded-lg border border-line bg-surface-1 px-2 py-1.5 text-[11px] text-fg">
                    {cliCommand}
                  </code>
                  <CopyButton text={cliCommand} label={zh ? '复制' : 'Copy'} />
                </div>
                <p className="text-[11px] leading-relaxed text-fg-muted">
                  {zh
                    ? '如启用 Admin Token，请追加 `--admin-token <token>` 或设置 `COLABHIVE_ADMIN_TOKEN`；默认按账号隔离浏览器 profile。'
                    : 'If an Admin Token is enabled, pass `--admin-token <token>` or set `COLABHIVE_ADMIN_TOKEN`. Profiles are isolated per account by default.'}
                </p>
              </div>
            </div>
          )}

          {connections.length > 0 && (
            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2 px-0.5">
                <span className="text-[11px] font-medium uppercase tracking-[0.08em] text-fg-muted">
                  {zh ? `已连接的浏览器 · ${connections.length}` : `Connected browsers · ${connections.length}`}
                </span>
              </div>
              <div className="space-y-1.5">
                {connections.map((conn) => {
                  const isBusy = conn.busy;
                  return (
                    <div
                      key={conn.connection_id}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line-faint bg-surface-1 px-2.5 py-2"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="truncate text-[12px] font-medium text-fg">
                            {displayEmail(conn.account_email)}
                          </span>
                          <StatusPill tone={isBusy ? 'amber' : 'emerald'} size="xs" dot>
                            {isBusy ? (zh ? '抢卡中' : 'Grabbing') : zh ? '在线' : 'Online'}
                          </StatusPill>
                          <StatusPill tone="neutral" size="xs">
                            {connectorLabel(conn.connector, zh)}
                          </StatusPill>
                          {conn.version && (
                            <span className="text-[10.5px] text-fg-muted">v{conn.version}</span>
                          )}
                        </div>
                        <div className="mt-0.5 flex flex-wrap items-center gap-x-2.5 gap-y-0.5 text-[10.5px] text-fg-muted">
                          <span>
                            {formatLocalTime(conn.connected_at, locale)}
                          </span>
                          {conn.page_url && (
                            <span className="max-w-full truncate" title={conn.page_url}>
                              {conn.page_url}
                            </span>
                          )}
                        </div>
                      </div>
                      <ActionButton
                        variant="secondary"
                        size="xs"
                        icon={<Unplug className="h-3.5 w-3.5" />}
                        loading={disconnectingId === conn.connection_id}
                        onClick={() => void handleDisconnect(conn)}
                      >
                        {zh ? '断开' : 'Disconnect'}
                      </ActionButton>
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-fg-muted">
            <span className="inline-flex items-center gap-1.5">
              <ShieldCheck className="h-3.5 w-3.5 text-[var(--emerald-text)]" />
              {zh
                ? 'Cookie 留在浏览器，ColabHive 只接收 runtime endpoint 与 proxy token。'
                : 'Cookies stay in the browser; ColabHive only receives the runtime endpoint and proxy token.'}
            </span>
            <span className="inline-flex items-center gap-1.5">
              <Clock className="h-3.5 w-3.5" />
              {zh
                ? '断开后重新点扩展的一键连接即可恢复；抢卡时保持浏览器窗口打开。'
                : 'Click one-click Connect again after disconnecting; keep the browser window open while grabbing.'}
            </span>
          </div>
        </div>
      )}
    </section>
  );
}

export default BrowserBridgePanel;
