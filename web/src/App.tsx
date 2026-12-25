import { Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AlertTriangle, RefreshCw, X } from 'lucide-react';
import {
  DEFAULT_HARDWARE_CATALOG,
  type Account,
  type DaemonHealthStatus,
  type Experiment,
  type HardwareSpec,
  type ProxyFailoverEvent,
  type QuotaSummary,
  type RuntimeSession,
  type WSEvent,
} from './types';
import {
  ADMIN_TOKEN_CHANGED_EVENT,
  api,
  APIError,
  getStoredAdminToken,
  UNAUTHORIZED_EVENT,
  useColabHiveEvents,
} from './lib/api';
import { WS_V11_EVENT } from './lib/apiV11';
import { usePolling } from './lib/usePolling';
import { useI18n } from './i18n';
import { AppShell } from './components/layout/AppShell';
import { useRouter } from './components/layout/navigation';
import {
  EMPTY_DAEMON_HEALTH,
  EMPTY_QUOTA_SUMMARY,
} from './components/layout/telemetryUi';
import { AgentConnectDrawer } from './components/connect/AgentConnectDrawer';
import {
  LayeredCard,
  QuickStartLaunchpad,
  QuickStartProvider,
  Skeleton,
  type QuickStartContextValue,
} from './components/ui/primitives';
import { ObservatoryPage } from './pages/ObservatoryPage';
import { TrayPopoverPage } from './pages/TrayPopoverPage';
import { LandingPage } from './pages/LandingPage';
import { getDemoSnapshot, isDemoSiteMode } from './lib/demoSiteAdapter';
import { AppErrorBoundary } from './components/ui/ErrorBoundary';
import {
  AccountPoolPage,
  AgentRouterPage,
  AppStorePage,
  LLMDeployPage,
  MediaStudioPage,
  SavingsPage,
  scheduleIdleRoutePreload,
  SettingsPage,
  WorkbenchPage,
} from './lib/routePreload';

/** Calm layered placeholder shown while a lazy route chunk loads. */
function RouteSkeleton() {
  const { t } = useI18n();
  return (
    <div className="flex flex-col gap-6" role="status" aria-live="polite">
      <span className="sr-only">{t('common.loading')}</span>

      <div className="space-y-2.5">
        <Skeleton className="h-7 w-56" />
        <Skeleton className="h-4 w-96 max-w-full" />
      </div>

      <div className="ui-stagger grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-4">
        {[0, 1, 2, 3].map((i) => (
          <LayeredCard key={i} padding="md">
            <Skeleton className="h-3.5 w-24" />
            <Skeleton className="mt-3 h-8 w-32" />
            <Skeleton className="mt-3 h-3 w-40 max-w-full" />
          </LayeredCard>
        ))}
      </div>

      <LayeredCard padding="md">
        <div className="space-y-3">
          <Skeleton className="h-4 w-48" />
          <Skeleton className="h-24 w-full rounded-xl" />
          <Skeleton className="h-3 w-2/3" />
        </div>
      </LayeredCard>
    </div>
  );
}

export default function App() {
  const route = useRouter();
  const isTrayPopover = route.pathname.startsWith('/tray') || route.section === 'tray';
  const isLandingPage = route.section === 'landing';

  const [summary, setSummary] = useState<QuotaSummary>(() =>
    isDemoSiteMode() ? getDemoSnapshot().summary : EMPTY_QUOTA_SUMMARY,
  );
  const [accounts, setAccounts] = useState<Account[]>(() =>
    isDemoSiteMode() ? getDemoSnapshot().accounts : [],
  );
  const [health, setHealth] = useState<DaemonHealthStatus>(() =>
    isDemoSiteMode()
      ? {
          ...EMPTY_DAEMON_HEALTH,
          healthy: true,
          version: '1.2.0-demo',
          anti_zombie_armed: true,
          contributor_firewall_on: true,
        }
      : EMPTY_DAEMON_HEALTH,
  );
  const [experiments, setExperiments] = useState<Experiment[]>(() =>
    isDemoSiteMode() ? getDemoSnapshot().experiments : [],
  );
  const [sessions, setSessions] = useState<RuntimeSession[]>(() =>
    isDemoSiteMode() ? getDemoSnapshot().sessions : [],
  );
  const [hardwareCatalog, setHardwareCatalog] =
    useState<HardwareSpec[]>(DEFAULT_HARDWARE_CATALOG);
  const [offlineSnapshot, setOfflineSnapshot] = useState<boolean>(false);
  // False until the first sync settles. Until then the demo placeholders are on
  // screen without `offlineSnapshot` being known, so nothing may claim "done".
  const [telemetryReady, setTelemetryReady] = useState<boolean>(false);
  const [refreshing, setRefreshing] = useState<boolean>(false);
  const [authLocked, setAuthLocked] = useState<boolean>(false);

  // Global 1-Click Agent Connect Drawer
  const [connectDrawerOpen, setConnectDrawerOpen] = useState<boolean>(false);
  const [connectInitialKey, setConnectInitialKey] = useState<string | undefined>(undefined);
  const [proxyAlerts, setProxyAlerts] = useState<Array<{ id: string; event: ProxyFailoverEvent }>>([]);
  const { locale } = useI18n();
  const isZh = locale === 'zh-CN';

  const openConnectDrawer = useCallback((keyPrefixOrRaw?: string) => {
    setConnectInitialKey(keyPrefixOrRaw);
    setConnectDrawerOpen(true);
  }, []);

  const syncInFlightRef = useRef<boolean>(false);

  const syncTelemetry = useCallback(async (forceQuotaRefresh = false) => {
    if (syncInFlightRef.current && !forceQuotaRefresh) return;
    syncInFlightRef.current = true;
    setRefreshing(true);
    try {
      const h = await api.getHealth();
      setHealth(h);
      setOfflineSnapshot(false);

      if (h.auth_required && !getStoredAdminToken()) {
        setAuthLocked(true);
        return;
      }

      try {
        const [s, accts, hw, exps, sess] = await Promise.all([
          api.getQuotaSummary(forceQuotaRefresh),
          api.listAccounts(),
          api.getHardwareCatalog().catch(() => DEFAULT_HARDWARE_CATALOG),
          api.listExperiments().catch(() => [] as Experiment[]),
          api.listSessions({ active_only: true }).catch(() => [] as RuntimeSession[]),
        ]);
        if (s && typeof s === 'object') {
          setSummary(s);
        }
        setAccounts(Array.isArray(accts) ? accts : []);
        setExperiments(Array.isArray(exps) ? exps : []);
        setSessions(Array.isArray(sess) ? sess : []);
        if (Array.isArray(hw) && hw.length > 0) {
          setHardwareCatalog(hw);
        }
        setAuthLocked(false);
      } catch (innerErr) {
        if (innerErr instanceof APIError && (innerErr.status === 401 || innerErr.status === 403)) {
          setAuthLocked(true);
        } else {
          setOfflineSnapshot(true);
        }
      }
    } catch {
      // Backend daemon not running yet — retain crisp reference telemetry snapshot
      setOfflineSnapshot(true);
    } finally {
      syncInFlightRef.current = false;
      setRefreshing(false);
      setTelemetryReady(true);
    }
  }, []);

  useEffect(() => {
    const onUnauthorized = () => setAuthLocked(true);
    const onTokenChanged = (e: Event) => {
      const detail = (e as CustomEvent<{ hasToken?: boolean }>).detail;
      if (detail?.hasToken) {
        setAuthLocked(false);
        void syncTelemetry(true);
      } else {
        setAuthLocked(true);
      }
    };
    window.addEventListener(UNAUTHORIZED_EVENT, onUnauthorized);
    window.addEventListener(ADMIN_TOKEN_CHANGED_EVENT, onTokenChanged);
    return () => {
      window.removeEventListener(UNAUTHORIZED_EVENT, onUnauthorized);
      window.removeEventListener(ADMIN_TOKEN_CHANGED_EVENT, onTokenChanged);
    };
  }, [syncTelemetry]);

  // Initial public health + telemetry discovery (runs once on entering console routes)
  useEffect(() => {
    if (route.isPublicPortal || isTrayPopover || isLandingPage) return;
    void syncTelemetry(false);
    scheduleIdleRoutePreload();
  }, [isLandingPage, isTrayPopover, route.isPublicPortal, syncTelemetry]);

  // AGY-20: Visibility-aware, in-flight & authLocked-gated 30s background telemetry poll
  usePolling(
    () => syncTelemetry(false),
    {
      intervalMs: 30_000,
      enabled: !route.isPublicPortal && !isTrayPopover && !isLandingPage && !authLocked,
      visibleOnly: true,
      immediate: false,
      refreshOnVisible: true,
    },
  );

  const handleAccountsChanged = useCallback(() => {
    void syncTelemetry(false);
  }, [syncTelemetry]);

  const handleRefreshOneAccount = useCallback(async (accountId: string) => {
    try {
      const updated = await api.refreshAccountQuota(accountId);
      setAccounts((prev) => prev.map((a) => (a.id === updated.id ? updated : a)));
      const nextSummary = await api.getQuotaSummary(false);
      setSummary(nextSummary);
    } catch {
      // Ignore in offline snapshot mode
    }
  }, []);

  // Pause all CSS animations immediately when minimized/hidden to slash WebView2 GPU process CPU.
  useEffect(() => {
    if (typeof document === 'undefined') return;
    const syncHiddenAttr = () => {
      document.documentElement.dataset.pageHidden =
        document.visibilityState === 'hidden' ? 'true' : 'false';
    };
    syncHiddenAttr();
    document.addEventListener('visibilitychange', syncHiddenAttr);
    return () => {
      document.removeEventListener('visibilitychange', syncHiddenAttr);
      delete document.documentElement.dataset.pageHidden;
    };
  }, []);

  // Coalesce bursty WS session/experiment updates into a single debounced `/pool/summary` fetch (P2-7).
  const summaryDebounceRef = useRef<number | null>(null);
  const scheduleSummaryRefresh = useCallback(() => {
    if (typeof window === 'undefined') return;
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return;
    if (summaryDebounceRef.current !== null) return;
    summaryDebounceRef.current = window.setTimeout(() => {
      summaryDebounceRef.current = null;
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return;
      api
        .getQuotaSummary(false)
        .then((s) => {
          if (s && typeof s === 'object') setSummary(s);
        })
        .catch(() => {});
    }, 2000);
  }, []);

  useEffect(
    () => () => {
      if (summaryDebounceRef.current !== null) {
        window.clearTimeout(summaryDebounceRef.current);
        summaryDebounceRef.current = null;
      }
    },
    [],
  );

  // Real-time WebSocket updates (`/ws/events`)
  const handleWsEvent = useCallback((evt: WSEvent) => {
    if (evt.type === 'quota_updated' && evt.payload && typeof evt.payload === 'object') {
      const nextSum = evt.payload as QuotaSummary;
      if (typeof nextSum.total_available_cu === 'number') {
        setSummary(nextSum);
        setOfflineSnapshot(false);
      }
    } else if (evt.type === 'account_updated' && evt.payload && typeof evt.payload === 'object') {
      const updated = evt.payload as Account;
      if (!updated.id) return;
      setAccounts((prev) => {
        const exists = prev.some((a) => a.id === updated.id);
        return exists
          ? prev.map((a) => (a.id === updated.id ? updated : a))
          : [updated, ...prev];
      });
    } else if (evt.type === 'session_updated' && evt.payload && typeof evt.payload === 'object') {
      const updated = evt.payload as RuntimeSession;
      if (!updated.id) return;
      setSessions((prev) => {
        const exists = prev.some((s) => s.id === updated.id);
        return exists
          ? prev.map((s) => (s.id === updated.id ? updated : s))
          : [updated, ...prev];
      });
      scheduleSummaryRefresh();
    } else if (
      evt.type === 'experiment_updated' ||
      evt.type === 'guardrail_preempt' ||
      evt.type === 'zombie_alert'
    ) {
      if (evt.type === 'experiment_updated' && evt.payload && typeof evt.payload === 'object') {
        const updatedExp = evt.payload as Experiment;
        if (updatedExp.id) {
          setExperiments((prev) => {
            const exists = prev.some((e) => e.id === updatedExp.id);
            return exists
              ? prev.map((e) => (e.id === updatedExp.id ? updatedExp : e))
              : [updatedExp, ...prev];
          });
        }
      }
      scheduleSummaryRefresh();
    } else if (evt.type === 'proxy_failover' && evt.payload && typeof evt.payload === 'object') {
      const pf = evt.payload as ProxyFailoverEvent;
      if (pf.failed_proxy_id) {
        const alertId = `${pf.account_id}-${pf.failed_proxy_id}-${Date.now()}`;
        setProxyAlerts((prev) => [{ id: alertId, event: pf }, ...prev].slice(0, 3));
        if (typeof window !== 'undefined') {
          window.setTimeout(() => {
            setProxyAlerts((prev) => prev.filter((item) => item.id !== alertId));
          }, 14_000);
          window.dispatchEvent(new CustomEvent<WSEvent>(WS_V11_EVENT, { detail: evt }));
        }
      }
      scheduleSummaryRefresh();
    } else if (
      evt.type === 'llm_gateway_updated' ||
      evt.type === 'app_instance_updated' ||
      evt.type === 'operation_updated' ||
      evt.type === 'checkpoint_relay' ||
      evt.type === 'provider_updated'
    ) {
      if (typeof window !== 'undefined') {
        window.dispatchEvent(new CustomEvent<WSEvent>(WS_V11_EVENT, { detail: evt }));
      }
    }
  }, [scheduleSummaryRefresh]);

  const wsAllowed =
    !route.isPublicPortal &&
    !isTrayPopover &&
    !isLandingPage &&
    (!health.auth_required || (!authLocked && Boolean(getStoredAdminToken())));
  const wsState = useColabHiveEvents(handleWsEvent, wsAllowed);

  // Live inputs for the 3-step Quick Start launchpad, wherever it is rendered.
  const navigateTo = route.navigate;
  const quickStartValue = useMemo<QuickStartContextValue>(
    () => ({
      summary,
      accounts,
      offlineSnapshot,
      telemetryReady,
      onOpenConnectDrawer: openConnectDrawer,
      onNavigate: (path: string) => navigateTo(path),
      onRefreshTelemetry: () => {
        void syncTelemetry(true);
      },
    }),
    [summary, accounts, offlineSnapshot, telemetryReady, openConnectDrawer, navigateTo, syncTelemetry],
  );

  // Flagship Product Marketing Website & Live Interactive Sandbox (`/` on Pages, `/landing`, `/showcase`)
  if (isLandingPage) {
    return <LandingPage />;
  }

  // Standalone borderless 396×580 Magpie-style System Tray Popover (`/tray`)
  if (isTrayPopover) {
    return <TrayPopoverPage />;
  }

  return (
    <QuickStartProvider value={quickStartValue}>
      <AppShell
        route={route}
        summary={summary}
        accounts={accounts}
        experiments={experiments}
        sessions={sessions}
        health={health}
        wsState={wsState}
        offlineSnapshot={offlineSnapshot}
        onRefreshTelemetry={() => syncTelemetry(true)}
        onOpenConnectDrawer={openConnectDrawer}
        onOpenSavingsReceipt={() => route.navigate('/savings')}
      >
        <AppErrorBoundary
          scope="route"
          resetKey={`${route.section}:${route.pathname}`}
          onResetHome={() => route.navigate('/')}
        >
          <Suspense fallback={<RouteSkeleton />}>
          {route.section === 'chat' && (
            <LLMDeployPage
              accounts={accounts}
              summary={summary}
              authRequired={Boolean(health.auth_required)}
              publicUrl={health.public_url}
              onNavigate={(path) => route.navigate(path)}
            />
          )}

          {route.section === 'studio' && (
            <MediaStudioPage
              accounts={accounts}
              summary={summary}
              deploymentMode={health.deployment_mode}
              onNavigate={(path) => route.navigate(path)}
            />
          )}

          {route.section === 'apps' && (
            <AppStorePage
              accounts={accounts}
              summary={summary}
              deploymentMode={health.deployment_mode}
              onNavigate={(path) => route.navigate(path)}
            />
          )}

          {route.section === 'savings' && (
            <SavingsPage
              accounts={accounts}
              summary={summary}
              onNavigate={(path) => route.navigate(path)}
            />
          )}

          {route.section === 'observatory' && (
            <>
              {/* `hostFallback`: steps aside if the page renders its own launchpad. */}
              <QuickStartLaunchpad hostFallback className="mb-6" />
              <ObservatoryPage
                summary={summary}
                accounts={accounts}
                hardwareCatalog={hardwareCatalog}
                refreshing={refreshing}
                onRefreshAll={() => syncTelemetry(true)}
                onRefreshAccount={handleRefreshOneAccount}
              />
            </>
          )}

          {route.section === 'pool' && (
            <AccountPoolPage
              accounts={accounts}
              deploymentMode={health.deployment_mode}
              onAccountsChanged={handleAccountsChanged}
            />
          )}

          {route.section === 'workbench' && (
            <WorkbenchPage
              experimentId={route.experimentId}
              initialSessions={sessions}
              initialAccounts={accounts}
              initialExperiments={experiments}
              initialHardwareCatalog={hardwareCatalog}
              onOpenConnect={() => openConnectDrawer()}
              onNavigate={(path) => route.navigate(path)}
              onSessionsSynced={() => void syncTelemetry(false)}
            />
          )}

          {route.section === 'router' && (
            <AgentRouterPage
              initialSessions={sessions}
              initialAccounts={accounts}
              deploymentMode={health.deployment_mode}
              publicUrl={health.public_url}
              onOpenConnect={() => openConnectDrawer()}
              onNavigate={(path) => route.navigate(path)}
            />
          )}

          {route.section === 'settings' && (
            <SettingsPage
              health={health}
              onOpenConnectWithKey={(keyVal) => openConnectDrawer(keyVal)}
            />
          )}
          </Suspense>
        </AppErrorBoundary>
      </AppShell>

      <AgentConnectDrawer
        open={connectDrawerOpen}
        onClose={() => setConnectDrawerOpen(false)}
        initialKeyPrefix={connectInitialKey}
        deploymentMode={health.deployment_mode}
        publicUrl={health.public_url}
      />

      {proxyAlerts.length > 0 && (
        <div
          aria-live="polite"
          className="fixed bottom-4 right-4 z-[80] flex flex-col gap-2.5 w-[360px] max-w-[calc(100vw-2rem)] pointer-events-none"
        >
          {proxyAlerts.map(({ id, event: pf }) => {
            const switched = Boolean(pf.switched);
            return (
              <div
                key={id}
                role="alert"
                data-tone={switched ? 'amber' : 'coral'}
                className="pointer-events-auto ui-float ui-anim-pop rounded-2xl border p-3.5 shadow-[var(--shadow-card)] backdrop-blur-md"
                style={{
                  backgroundColor: 'var(--surface-2)',
                  borderColor: switched ? 'var(--amber-border)' : 'var(--coral-border)',
                }}
              >
                <div className="flex items-start gap-2.5">
                  <span
                    className="mt-0.5 flex items-center justify-center w-7 h-7 rounded-xl shrink-0"
                    style={{
                      backgroundColor: switched ? 'var(--amber-soft)' : 'var(--coral-soft)',
                      color: switched ? 'var(--amber-text)' : 'var(--coral-text)',
                    }}
                  >
                    {switched ? <RefreshCw className="w-3.5 h-3.5" /> : <AlertTriangle className="w-3.5 h-3.5" />}
                  </span>
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex items-center justify-between gap-2">
                      <span
                        className="text-[12.5px] font-semibold truncate"
                        style={{ color: switched ? 'var(--amber-text)' : 'var(--coral-text)' }}
                      >
                        {switched
                          ? isZh
                            ? '代理失效 · 已自动切换备用节点'
                            : 'Proxy Failed · Switched to Backup'
                          : isZh
                            ? '代理失效 · 暂无健康备用节点'
                            : 'Proxy Failed · No Healthy Spare'}
                      </span>
                      <button
                        type="button"
                        onClick={() => setProxyAlerts((prev) => prev.filter((x) => x.id !== id))}
                        className="p-0.5 rounded-md text-fg-muted hover:text-fg hover:bg-surface-1 cursor-pointer shrink-0"
                        aria-label={isZh ? '关闭提醒' : 'Dismiss'}
                      >
                        <X className="w-3.5 h-3.5" />
                      </button>
                    </div>
                    <div className="text-[11.5px] leading-relaxed text-fg-secondary break-words">
                      {switched
                        ? isZh
                          ? `账号 ${pf.account_email || pf.account_id} 的代理「${pf.failed_proxy_name}」连续失败 ${pf.consecutive_fails} 次已标为失效，已自动切至「${pf.new_proxy_name || pf.new_proxy_id}」${pf.new_proxy_region ? ` (${pf.new_proxy_region})` : ''}，抢卡继续运行。`
                          : `Proxy "${pf.failed_proxy_name}" on ${pf.account_email || pf.account_id} failed ${pf.consecutive_fails}× and was marked unhealthy. Switched to backup "${pf.new_proxy_name || pf.new_proxy_id}"${pf.new_proxy_region ? ` (${pf.new_proxy_region})` : ''}.`
                        : isZh
                          ? `账号 ${pf.account_email || pf.account_id} 的代理「${pf.failed_proxy_name}」连续失败 ${pf.consecutive_fails} 次已标为失效，代理池暂无健康备用 IP，请检查代理池。`
                          : `Proxy "${pf.failed_proxy_name}" on ${pf.account_email || pf.account_id} failed ${pf.consecutive_fails}× and no healthy spare proxy remains.`}
                    </div>
                    <div className="pt-0.5 flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => {
                          route.navigate('/settings');
                          setProxyAlerts((prev) => prev.filter((x) => x.id !== id));
                        }}
                        className="text-[11px] font-semibold underline underline-offset-2 text-fg hover:opacity-80 cursor-pointer"
                      >
                        {isZh ? '查看代理池 →' : 'Open Proxy Pool →'}
                      </button>
                    </div>
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </QuickStartProvider>
  );
}
