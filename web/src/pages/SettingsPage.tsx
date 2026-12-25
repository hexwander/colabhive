import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  CheckCircle2,
  Globe,
  KeyRound,
  Lock,
  LogOut,
  Plus,
  RefreshCw,
  Shuffle,
  Trash2,
  Upload,
  Wifi,
  X,
  Zap,
} from 'lucide-react';
import type {
  AcceleratorType,
  AgentAPIKey,
  DaemonHealthStatus,
  ProxyConfig,
  ProxyProbeResult,
  RouterPolicy,
  RoutingStrategy,
} from '../types';
import { ALL_ACCELERATORS, ALL_ROUTING_STRATEGIES } from '../types';
import {
  api,
  APIError,
  clearStoredAdminToken,
  formatCU,
  getStoredAdminToken,
  UNAUTHORIZED_EVENT,
} from '../lib/api';
import { WS_V11_EVENT } from '../lib/apiV11';
import { isDemoSiteMode } from '../lib/demoSiteAdapter';
import { getPageCache, setPageCache } from '../lib/pageCache';
import { useI18n } from '../i18n';
import {
  CopyButton,
  DEMO_API_KEYS,
  DEMO_PROXIES,
  HardwareTierBadge,
} from '../components/layout/telemetryUi';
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
  StatusPill,
  Switch,
} from '../components/ui/primitives';

export interface SettingsPageProps {
  health?: DaemonHealthStatus;
  onOpenConnectWithKey?: (keyValueOrPrefix: string) => void;
}

type SettingsTab = 'keys' | 'proxies';

const ADD_PROXY_FORM_ID = 'settings-add-proxy-form';
const IMPORT_PROXY_FORM_ID = 'settings-import-proxy-form';
const CREATE_KEY_FORM_ID = 'settings-create-key-form';

const fmtCU1 = (v: number) => formatCU(v, 1);

/** Plain-Chinese names for the account-picking strategies. */
const STRATEGY_LABEL_ZH: Record<RoutingStrategy, string> = {
  'free-first': '优先烧免费额度（白嫖优先）',
  'waste-zero': '防过期优先（推荐）',
  'max-balance': '大余额优先',
  'sticky-session': '固定环境优先',
  'round-robin': '多号轮流分摊',
  'free-opportunistic': '优先免费卡',
};

function strategyLabel(strategy: RoutingStrategy, zh: boolean): string {
  return zh ? (STRATEGY_LABEL_ZH[strategy] ?? strategy) : strategy;
}

/** "When do you need this?" helper shown at the top of each tab. */
function WhenToUseCard({
  icon,
  title,
  lead,
  body,
}: {
  icon: React.ReactNode;
  title: string;
  lead: string;
  body: string;
}) {
  return (
    <LayeredCard subtle padding="md" staggerIndex={0}>
      <div className="flex items-start gap-3.5">
        <span
          className="flex items-center justify-center w-9 h-9 shrink-0 rounded-xl [&>svg]:w-[18px] [&>svg]:h-[18px]"
          style={{ color: 'var(--accent-text)', backgroundColor: 'var(--accent-soft)' }}
        >
          {icon}
        </span>
        <div className="min-w-0 space-y-1.5">
          <h2 className="text-[14px] font-semibold leading-snug text-fg">{title}</h2>
          <p className="text-[13px] font-medium leading-relaxed text-fg">{lead}</p>
          <p className="max-w-3xl text-[12.5px] leading-relaxed text-fg-secondary">{body}</p>
        </div>
      </div>
    </LayeredCard>
  );
}

function Field({
  label,
  htmlFor,
  children,
  className,
}: {
  label: React.ReactNode;
  htmlFor?: string;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <div className={cn('space-y-1.5', className)}>
      <label htmlFor={htmlFor} className="block text-[11.5px] font-medium text-fg-secondary">
        {label}
      </label>
      {children}
    </div>
  );
}

export function SettingsPage({ health, onOpenConnectWithKey }: SettingsPageProps) {
  const { locale, t, displayIP, displayProxy, displaySecret } = useI18n();
  const zh = locale === 'zh-CN';

  const [activeTab, setActiveTab] = useState<SettingsTab>('keys');
  const [refreshing, setRefreshing] = useState(false);
  const [localAuthRequired, setLocalAuthRequired] = useState<boolean>(
    () => Boolean(health?.auth_required),
  );

  useEffect(() => {
    if (health?.auth_required !== undefined) {
      setLocalAuthRequired(Boolean(health.auth_required));
      return;
    }
    api
      .getHealth()
      .then((h) => setLocalAuthRequired(Boolean(h?.auth_required)))
      .catch(() => {});
  }, [health?.auth_required]);

  const handleLockConsole = useCallback(() => {
    clearStoredAdminToken();
    if (typeof window !== 'undefined') {
      window.dispatchEvent(new CustomEvent(UNAUTHORIZED_EVENT, { detail: { path: '/cfg' } }));
    }
  }, []);

  // Hydrate immediately from SWR cache (and only fall back to DEMO fixtures in demo mode).
  const initialSettingsCache = getPageCache('settings');
  const settingsSyncedRef = useRef<boolean>(Boolean(initialSettingsCache));

  // Scoped API Keys State
  const [keys, setKeys] = useState<AgentAPIKey[]>(() =>
    initialSettingsCache
      ? initialSettingsCache.keys
      : isDemoSiteMode()
        ? DEMO_API_KEYS
        : [],
  );
  const [createKeyModalOpen, setCreateKeyModalOpen] = useState(false);
  const [newlyCreatedKey, setNewlyCreatedKey] = useState<AgentAPIKey | null>(null);

  // Sticky Proxy Pool State
  const [proxies, setProxies] = useState<ProxyConfig[]>(() =>
    initialSettingsCache
      ? initialSettingsCache.proxies
      : isDemoSiteMode()
        ? DEMO_PROXIES
        : [],
  );
  const [addProxyModalOpen, setAddProxyModalOpen] = useState(false);
  const [importProxyModalOpen, setImportProxyModalOpen] = useState(false);
  const [assignModalOpen, setAssignModalOpen] = useState(false);
  const [importRawText, setImportRawText] = useState('');
  const [importProtocol, setImportProtocol] = useState<'http' | 'socks5' | 'https'>('socks5');
  const [importPrefix, setImportPrefix] = useState('Webshare');
  const [importAutoTest, setImportAutoTest] = useState(true);
  const [importDragActive, setImportDragActive] = useState(false);
  const [importFileNames, setImportFileNames] = useState<string[]>([]);
  const [importingProxies, setImportingProxies] = useState(false);
  const [testingAllProxies, setTestingAllProxies] = useState(false);
  const [assigningProxies, setAssigningProxies] = useState(false);
  const [cleaningUnhealthy, setCleaningUnhealthy] = useState(false);
  const [routerPolicy, setRouterPolicy] = useState<RouterPolicy | null>(null);
  const [savingGrabOnly, setSavingGrabOnly] = useState(false);
  const importFileInputRef = useRef<HTMLInputElement | null>(null);
  const [proxyName, setProxyName] = useState('');
  const [proxyUrl, setProxyUrl] = useState('');
  const [proxyRegion, setProxyRegion] = useState('');
  const [probeMap, setProbeMap] = useState<Record<string, ProxyProbeResult>>({});
  const [inlineProbe, setInlineProbe] = useState<ProxyProbeResult | null>(null);
  const [probingId, setProbingId] = useState<string | null>(null);
  const [savingProxy, setSavingProxy] = useState(false);
  const [banner, setBanner] = useState<{ kind: 'ok' | 'err'; text: string } | null>(null);

  const proxyStats = useMemo(() => {
    let healthy = 0;
    let unreachable = 0;
    let totalBound = 0;
    const regions = new Set<string>();
    for (const p of proxies) {
      const pr = probeMap[p.id];
      const isHealthy = pr ? pr.healthy : p.healthy;
      const checked = Boolean(pr || p.last_checked_at);
      if (isHealthy) healthy += 1;
      else if (checked) unreachable += 1;
      totalBound += p.bound_accounts || 0;
      const reg = (pr?.region || p.region || '').split('·')[0].trim();
      if (reg) regions.add(reg);
    }
    return { total: proxies.length, healthy, unreachable, totalBound, regionCount: regions.size };
  }, [proxies, probeMap]);

  const importPreviewCount = useMemo(() => {
    const lines = importRawText
      .split(/\r?\n/)
      .map((l) => l.replace(/^\uFEFF/, '').trim())
      .filter((l) => l && !l.startsWith('#') && !l.startsWith('//'));
    return lines.length;
  }, [importRawText]);

  // Keep SWR cache synchronized after any fetch or key/proxy mutation.
  useEffect(() => {
    if (!settingsSyncedRef.current) return;
    setPageCache('settings', {
      keys,
      proxies,
      syncedAtMs: Date.now(),
    });
  }, [keys, proxies]);

  const loadSettingsData = useCallback(async () => {
    setRefreshing(true);
    try {
      const [kList, pList, pol] = await Promise.all([
        api.listAPIKeys().catch(() => null),
        api.listProxies().catch(() => null),
        api.getRouterPolicy().catch(() => null),
      ]);
      if (kList !== null || pList !== null) {
        settingsSyncedRef.current = true;
      }
      if (kList !== null) setKeys(kList);
      if (pList !== null) setProxies(pList);
      if (pol !== null) setRouterPolicy(pol);
    } finally {
      setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    loadSettingsData();
  }, [loadSettingsData]);

  useEffect(() => {
    if (typeof window === 'undefined') return;
    const onWsEvent = (ev: Event) => {
      const detail = (ev as CustomEvent<{ type?: string }>).detail;
      if (detail?.type === 'proxy_failover') {
        void loadSettingsData();
      }
    };
    window.addEventListener(WS_V11_EVENT, onWsEvent);
    return () => window.removeEventListener(WS_V11_EVENT, onWsEvent);
  }, [loadSettingsData]);

  const handleRevokeKey = async (k: AgentAPIKey) => {
    const ok = window.confirm(
      zh
        ? `确认停用访问密钥「${k.name}」(${k.key_prefix}…)？停用后，使用它的 AI 助手会立刻无法调用算力。`
        : `Revoke access key "${k.name}"? Assistants using it lose access immediately.`,
    );
    if (!ok) return;
    setBanner(null);
    try {
      await api.revokeAPIKey(k.id);
      setKeys((prev) => prev.filter((item) => item.id !== k.id));
      if (newlyCreatedKey?.id === k.id) {
        setNewlyCreatedKey(null);
      }
      setBanner({
        kind: 'ok',
        text: zh ? `已停用访问密钥「${k.name}」` : `Revoked access key "${k.name}"`,
      });
    } catch (err) {
      setBanner({
        kind: 'err',
        text:
          err instanceof Error
            ? err.message
            : zh
              ? '停用访问密钥失败，请检查网络连接或权限后重试'
              : 'Failed to revoke access key. Please check your connection and retry.',
      });
    }
  };

  const handleProbeUrl = async (targetUrl: string, idKey: string) => {
    const isSaved = idKey !== '__inline__';
    if (!isSaved && !targetUrl.trim()) return;
    setProbingId(idKey);
    try {
      const res = isSaved
        ? await api.testProxy({ id: idKey })
        : await api.testProxy({ url: targetUrl.trim() });
      if (!isSaved) {
        setInlineProbe(res);
      } else {
        setProbeMap((prev) => ({ ...prev, [idKey]: res }));
        setProxies((prev) =>
          prev.map((p) =>
            p.id === idKey
              ? {
                  ...p,
                  healthy: res.healthy,
                  latency_ms: res.latency_ms,
                  exit_ip: res.exit_ip || p.exit_ip,
                  region: res.region || p.region,
                  last_checked_at: res.checked_at,
                  last_error: res.error || undefined,
                }
              : p,
          ),
        );
      }
    } catch (err) {
      const errResult: ProxyProbeResult = {
        proxy_id: isSaved ? idKey : undefined,
        healthy: false,
        latency_ms: 0,
        error: err instanceof Error ? err.message : zh ? '测速请求失败' : 'Probe failed',
        checked_at: new Date().toISOString(),
      };
      if (!isSaved) setInlineProbe(errResult);
      else setProbeMap((prev) => ({ ...prev, [idKey]: errResult }));
    } finally {
      setProbingId(null);
    }
  };

  const handleToggleProxyGrabOnly = async (next: boolean) => {
    setSavingGrabOnly(true);
    setBanner(null);
    try {
      const base = routerPolicy ?? (await api.getRouterPolicy());
      const updated = await api.updateRouterPolicy({
        ...base,
        proxy_grab_only: next,
      });
      setRouterPolicy(updated);
      setBanner({
        kind: 'ok',
        text: next
          ? zh
            ? '已开启「仅抢卡/控制面走代理」：抢卡与登录走代理隔离多区，抢到后终端、传文件与 ComfyUI 全部直连提速'
            : 'Enabled Grab-Only Proxy mode: grabbing uses proxies, runtime data traffic goes direct at full speed'
          : zh
            ? '已切回「全程走代理」：抢卡与抢到后的终端/画面都会通过账号绑定代理传输'
            : 'Switched to Full-Tunnel Proxy mode: both control-plane and runtime traffic use the bound proxy',
      });
    } catch (err) {
      setBanner({
        kind: 'err',
        text: err instanceof Error ? err.message : zh ? '保存代理模式失败' : 'Failed to update proxy mode',
      });
    } finally {
      setSavingGrabOnly(false);
    }
  };

  const handleImportProxyFiles = async (files: FileList | File[] | null) => {
    if (!files || files.length === 0) return;
    const chunks: string[] = [];
    const names: string[] = [];
    for (let i = 0; i < files.length; i += 1) {
      const f = files[i];
      if (!f) continue;
      const txt = await f.text();
      if (txt.trim()) {
        chunks.push(txt.trim());
        names.push(f.name);
      }
    }
    if (chunks.length > 0) {
      setImportRawText((prev) => (prev.trim() ? `${prev.trim()}\n${chunks.join('\n')}` : chunks.join('\n')));
      setImportFileNames((prev) => Array.from(new Set([...prev, ...names])));
    }
  };

  const handleImportDrop = async (e: React.DragEvent<HTMLElement>) => {
    e.preventDefault();
    e.stopPropagation();
    setImportDragActive(false);
    const dt = e.dataTransfer;
    if (dt?.files && dt.files.length > 0) {
      await handleImportProxyFiles(dt.files);
      return;
    }
    const text = dt?.getData('text/plain');
    if (text && text.trim()) {
      setImportRawText((prev) => (prev.trim() ? `${prev.trim()}\n${text.trim()}` : text.trim()));
    }
  };

  const handleImportProxies = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!importRawText.trim()) return;
    setImportingProxies(true);
    setBanner(null);
    try {
      const res = await api.importProxies({
        raw_text: importRawText,
        protocol: importProtocol,
        name_prefix: importPrefix.trim() || 'Webshare',
        auto_test: importAutoTest,
      });
      setProxies(res.proxies || []);
      setImportProxyModalOpen(false);
      setImportRawText('');
      setImportFileNames([]);
      setImportDragActive(false);
      const parts: string[] = [];
      parts.push(zh ? `成功导入 ${res.imported_count} 条新代理` : `Imported ${res.imported_count} proxies`);
      if (res.duplicate_count > 0) {
        parts.push(zh ? `跳过 ${res.duplicate_count} 条重复` : `${res.duplicate_count} duplicates skipped`);
      }
      if (res.invalid_count > 0) {
        parts.push(zh ? `${res.invalid_count} 行格式无效` : `${res.invalid_count} invalid lines`);
      }
      if (importAutoTest && res.imported_count > 0) {
        parts.push(
          zh
            ? `测速结果：${res.healthy_count} 条可用 / ${res.unreachable_count} 条连不上`
            : `Probe: ${res.healthy_count} healthy / ${res.unreachable_count} unreachable`,
        );
      }
      setBanner({ kind: res.imported_count > 0 ? 'ok' : 'err', text: parts.join(' · ') });
    } catch (err) {
      setBanner({
        kind: 'err',
        text: err instanceof Error ? err.message : zh ? '批量导入代理失败' : 'Bulk proxy import failed',
      });
    } finally {
      setImportingProxies(false);
    }
  };

  const handleTestAllProxies = async () => {
    if (proxies.length === 0 || testingAllProxies) return;
    setTestingAllProxies(true);
    setBanner(null);
    try {
      const res = await api.testAllProxies();
      setProxies(res.proxies || []);
      const nextMap: Record<string, ProxyProbeResult> = {};
      for (const r of res.results || []) {
        if (r.proxy_id) nextMap[r.proxy_id] = r;
      }
      setProbeMap((prev) => ({ ...prev, ...nextMap }));
      setBanner({
        kind: res.healthy_count > 0 ? 'ok' : 'err',
        text: zh
          ? `批量测速完成（共 ${res.total} 条）：${res.healthy_count} 条可连通 Google Colab，${res.unreachable_count} 条不可用`
          : `Batch test done (${res.total}): ${res.healthy_count} reachable to Google Colab, ${res.unreachable_count} unreachable`,
      });
    } catch (err) {
      setBanner({
        kind: 'err',
        text: err instanceof Error ? err.message : zh ? '批量测速失败' : 'Batch proxy test failed',
      });
    } finally {
      setTestingAllProxies(false);
    }
  };

  const handleAutoAssignProxies = async (opts: {
    overwrite_existing?: boolean;
    clear_all?: boolean;
  }) => {
    setAssigningProxies(true);
    setBanner(null);
    try {
      const res = await api.autoAssignProxies({
        mode: 'healthy_only',
        overwrite_existing: opts.overwrite_existing,
        clear_all: opts.clear_all,
      });
      setProxies(res.proxies || []);
      setAssignModalOpen(false);
      if (opts.clear_all) {
        setBanner({
          kind: 'ok',
          text: zh
            ? `已将 ${res.cleared_count} 个 Colab 账号解绑恢复本机直连`
            : `Cleared proxies from ${res.cleared_count} Colab account(s)`,
        });
      } else {
        const regNote =
          res.regions && res.regions.length > 0
            ? zh
              ? `（覆盖 ${res.regions.join(' / ')} 共 ${res.regions.length} 个地区）`
              : ` across ${res.regions.join(', ')}`
            : '';
        setBanner({
          kind: 'ok',
          text: zh
            ? `已智能分配 ${res.assigned_count} 个 Colab 账号到 ${res.healthy_proxies} 条健康代理${regNote}`
            : `Assigned ${res.assigned_count} Colab account(s) across ${res.healthy_proxies} healthy proxies${regNote}`,
        });
      }
    } catch (err) {
      setBanner({
        kind: 'err',
        text: err instanceof Error ? err.message : zh ? '自动分配代理失败' : 'Auto-assign failed',
      });
    } finally {
      setAssigningProxies(false);
    }
  };

  const handleDeleteUnhealthyProxies = async () => {
    if (cleaningUnhealthy) return;
    setCleaningUnhealthy(true);
    setBanner(null);
    try {
      const res = await api.deleteUnhealthyProxies();
      setProxies(res.proxies || []);
      setBanner({
        kind: 'ok',
        text: zh
          ? `已清理 ${res.deleted_count} 条不可用代理并自动解绑对应账号`
          : `Removed ${res.deleted_count} unreachable proxy node(s)`,
      });
    } catch (err) {
      setBanner({
        kind: 'err',
        text: err instanceof Error ? err.message : zh ? '清理失效代理失败' : 'Failed to remove unhealthy proxies',
      });
    } finally {
      setCleaningUnhealthy(false);
    }
  };

  const resetProxyForm = () => {
    setProxyName('');
    setProxyUrl('');
    setProxyRegion('');
    setInlineProbe(null);
  };

  const closeAddProxyModal = () => {
    setAddProxyModalOpen(false);
    resetProxyForm();
  };

  const handleAddProxy = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!proxyName.trim() || !proxyUrl.trim()) return;
    setSavingProxy(true);
    setBanner(null);
    try {
      const saved = await api.saveProxy({
        name: proxyName.trim(),
        url: proxyUrl.trim(),
        region: proxyRegion.trim() || undefined,
      });
      setProxies((prev) => [saved, ...prev]);
      closeAddProxyModal();
    } catch (err) {
      if (err instanceof APIError || !isDemoSiteMode()) {
        setBanner({
          kind: 'err',
          text:
            err instanceof Error && err.message
              ? err.message
              : zh
                ? '保存代理节点失败，请检查守护进程连接后重试'
                : 'Failed to save proxy node — check daemon connection and retry',
        });
        return;
      }
      const proto = proxyUrl.startsWith('socks5')
        ? 'socks5'
        : proxyUrl.startsWith('https')
          ? 'https'
          : 'http';
      setProxies((prev) => [
        {
          id: `prx_${Math.random().toString(36).slice(2, 8)}`,
          name: proxyName.trim(),
          protocol: proto,
          url: proxyUrl.trim(),
          masked_url: proxyUrl.trim().replace(/\/\/.*@/, '//***@'),
          region: proxyRegion.trim() || inlineProbe?.region || 'Custom',
          exit_ip: inlineProbe?.exit_ip || '198.51.100.88',
          latency_ms: inlineProbe?.latency_ms || 61,
          healthy: true,
          bound_accounts: 0,
          created_at: new Date().toISOString(),
        },
        ...prev,
      ]);
      closeAddProxyModal();
    } finally {
      setSavingProxy(false);
    }
  };

  const handleDeleteProxy = async (id: string) => {
    setBanner(null);
    try {
      await api.deleteProxy(id);
      setProxies((prev) => prev.filter((p) => p.id !== id));
      setBanner({
        kind: 'ok',
        text: zh ? '已删除代理节点' : 'Proxy node deleted',
      });
    } catch (err) {
      setBanner({
        kind: 'err',
        text:
          err instanceof Error
            ? err.message
            : zh
              ? '删除代理失败，请检查网络连接后重试'
              : 'Failed to delete proxy. Please check your connection and retry.',
      });
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title={t('nav.settings')}
        subtitle={
          zh
            ? '管理不同 AI 助手的算力消费上限，以及多账号登录时的独立代理网络'
            : 'Set daily compute spending limits per AI assistant and bind dedicated outbound proxies for multi-account setups.'
        }
        actions={
          <>
            {(localAuthRequired || Boolean(getStoredAdminToken())) && (
              <ActionButton
                variant="secondary"
                icon={localAuthRequired ? <LogOut /> : <Lock />}
                onClick={handleLockConsole}
                title={
                  zh
                    ? '清除浏览器中保存的管理员口令并锁定管理控制台'
                    : 'Clear stored admin token and lock the management console'
                }
              >
                {zh ? '退出登录 / 锁定' : 'Lock / Sign Out'}
              </ActionButton>
            )}
            <ActionButton
              variant="secondary"
              icon={<RefreshCw />}
              loading={refreshing}
              onClick={loadSettingsData}
            >
              {zh ? '刷新' : 'Refresh'}
            </ActionButton>
            {activeTab === 'keys' ? (
              <ActionButton
                variant="primary"
                icon={<Plus />}
                onClick={() => setCreateKeyModalOpen(true)}
              >
                {t('cfg.create_key')}
              </ActionButton>
            ) : (
              <div className="flex flex-wrap items-center gap-2">
                <ActionButton
                  variant="secondary"
                  icon={<Plus />}
                  onClick={() => setAddProxyModalOpen(true)}
                >
                  {zh ? '添加单条' : 'Add Single'}
                </ActionButton>
                <ActionButton
                  variant="primary"
                  icon={<Upload />}
                  onClick={() => setImportProxyModalOpen(true)}
                >
                  {zh ? '批量导入 (.txt)' : 'Bulk Import'}
                </ActionButton>
              </div>
            )}
          </>
        }
      >
        <div>
          <SegmentedTabs<SettingsTab>
            aria-label={t('nav.settings')}
            value={activeTab}
            onChange={setActiveTab}
            options={[
              {
                value: 'keys',
                icon: <KeyRound />,
                label: zh ? '访问密钥' : 'Access Keys',
                count: keys.length,
              },
              {
                value: 'proxies',
                icon: <Globe />,
                label: zh ? '网络代理' : 'Proxies',
                count: proxies.length,
              },
            ]}
          />
        </div>
      </PageHeader>

      {banner && (
        <div
          data-tone={banner.kind === 'ok' ? 'emerald' : 'coral'}
          role={banner.kind === 'err' ? 'alert' : 'status'}
          className="flex items-center justify-between gap-3 rounded-xl border px-3.5 py-2.5 text-[12.5px]"
          style={{
            color: 'var(--tone-fg)',
            backgroundColor: 'var(--tone-soft)',
            borderColor: 'var(--tone-border)',
          }}
        >
          <div className="flex items-center gap-2 min-w-0">
            {banner.kind === 'ok' ? (
              <CheckCircle2 className="w-4 h-4 shrink-0" />
            ) : (
              <AlertCircle className="w-4 h-4 shrink-0" />
            )}
            <span className="min-w-0 break-words">{banner.text}</span>
          </div>
          <button
            type="button"
            onClick={() => setBanner(null)}
            aria-label={zh ? '关闭提示' : 'Dismiss'}
            className="shrink-0 inline-flex items-center justify-center w-5 h-5 rounded-md cursor-pointer opacity-70 hover:opacity-100"
          >
            <X className="w-3.5 h-3.5" />
          </button>
        </div>
      )}

      {/* ===================================================================
       * Tab 1 — Scoped agent keys (`ch_sk_...`)
       * ================================================================= */}
      {activeTab === 'keys' && (
        <div className="space-y-4">
          <WhenToUseCard
            icon={<KeyRound />}
            title={zh ? '什么时候需要新建访问密钥？' : 'When do you need an Access Key?'}
            lead={
              zh
                ? '给不同 AI 助手设置每日算力上限，防止后台无限跑空额度'
                : 'Set daily compute limits per AI assistant so background jobs never drain your quota'
            }
            body={
              zh
                ? '平时在自己电脑上直接点击「接入 AI 助手」即可自动配置；如果你想给 Claude Code、Cursor 或团队成员分别限制每天最多消耗多少 CU、允许用哪些显卡，可以在这里单独签发访问密钥。AI 助手只持有 ch_sk_... 密钥，绝不会接触你的 Google 登录凭证。'
                : 'For everyday solo use, 1-Click Connect handles everything automatically. Create separate keys here when you want per-assistant daily CU caps, GPU restrictions, or team sharing. Assistants only ever hold a ch_sk_... key — never your Google sign-in.'
            }
          />

          {/* One-time newly minted raw key */}
          {newlyCreatedKey?.raw_key && (
            <LayeredCard padding="md" staggerIndex={1} style={{ borderColor: 'var(--emerald-border)' }}>
              <div className="space-y-3">
                <div className="flex items-start justify-between gap-3">
                  <div className="flex items-start gap-2 min-w-0 text-[12.5px] font-medium text-[var(--emerald-text)]">
                    <CheckCircle2 className="w-4 h-4 shrink-0 mt-px" />
                    <span>
                      {zh
                        ? `新密钥「${newlyCreatedKey.name}」已生成——请现在就复制保存，关闭后不会再显示完整内容`
                        : `New key "${newlyCreatedKey.name}" created — copy it now, it is shown only once`}
                    </span>
                  </div>
                  <IconButton
                    label={zh ? '关闭提示' : 'Dismiss'}
                    size="sm"
                    onClick={() => setNewlyCreatedKey(null)}
                  >
                    <X className="w-3.5 h-3.5" />
                  </IconButton>
                </div>

                <div className="flex flex-wrap items-center gap-2">
                  <code className="ui-code flex-1 min-w-0 px-3 py-2 ch-num text-xs select-all overflow-x-auto whitespace-nowrap">
                    {displaySecret(newlyCreatedKey.raw_key)}
                  </code>
                  <CopyButton text={newlyCreatedKey.raw_key} />
                  {onOpenConnectWithKey && (
                    <ActionButton
                      variant="secondary"
                      size="xs"
                      icon={<Zap />}
                      onClick={() => onOpenConnectWithKey(newlyCreatedKey.raw_key!)}
                    >
                      {t('nav.connect_agent')}
                    </ActionButton>
                  )}
                </div>
              </div>
            </LayeredCard>
          )}

          {keys.length === 0 ? (
            <LayeredCard staggerIndex={1}>
              <EmptyState
                icon={<KeyRound />}
                title={zh ? '还没有单独的访问密钥' : 'No access keys yet'}
                description={
                  zh
                    ? '只有一个人用、不需要限额时可以不建。想给某个 AI 助手单独设每日上限时，再来这里新建一把。'
                    : 'You can skip this for solo use without limits. Create one when an assistant needs its own daily cap.'
                }
                action={
                  <ActionButton
                    variant="secondary"
                    icon={<Plus />}
                    onClick={() => setCreateKeyModalOpen(true)}
                  >
                    {t('cfg.create_key')}
                  </ActionButton>
                }
              />
            </LayeredCard>
          ) : (
            <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
              {keys.map((k, index) => {
                // 0 (or missing) means "unlimited" for both budgets.
                const hasDailyCap = (k.max_budget_cu_daily ?? 0) > 0;
                const hasTotalCap = (k.max_budget_cu_total ?? 0) > 0;
                const dailyPct = hasDailyCap
                  ? Math.min(100, (k.used_cu_today / k.max_budget_cu_daily) * 100)
                  : k.used_cu_today > 0
                    ? 12
                    : 0;
                const totalPct = hasTotalCap
                  ? Math.min(100, (k.used_cu_total / k.max_budget_cu_total) * 100)
                  : k.used_cu_total > 0
                    ? 12
                    : 0;
                const dailyRemainingPct = hasDailyCap ? Math.max(0, 100 - dailyPct) : 100;
                // 0 (or missing) means "follow the default idle policy".
                const hasIdleKill = (k.idle_auto_kill_min ?? 0) > 0;

                const dailyTone = dailyPct > 85 ? 'coral' : dailyPct > 60 ? 'amber' : 'emerald';
                const totalTone = totalPct > 85 ? 'coral' : totalPct > 60 ? 'amber' : 'sky';

                return (
                  <LayeredCard key={k.id} padding="md" staggerIndex={index + 1} className="rounded-[20px]">
                    <div className="space-y-4">
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex items-center gap-3 min-w-0">
                          <CircularQuotaRing
                            value={dailyRemainingPct}
                            size={38}
                            strokeWidth={3.3}
                            tone={dailyTone}
                          />
                          <div className="min-w-0 space-y-1">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="text-[14.5px] font-bold text-fg">{k.name}</span>
                              <StatusPill
                                tone={
                                  (k.default_strategy || 'waste-zero') === 'waste-zero'
                                    ? 'emerald'
                                    : 'sky'
                                }
                                size="xs"
                                mono={!zh}
                                title={
                                  zh
                                    ? `选号方式：${k.default_strategy || 'waste-zero'}`
                                    : 'Account-picking strategy'
                                }
                              >
                                {strategyLabel(k.default_strategy || 'waste-zero', zh)}
                              </StatusPill>
                            </div>
                            <div className="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 ch-num text-[11.5px] text-fg-muted leading-snug">
                              <span>
                                {displaySecret(`${(k.key_prefix || '').replace(/\.+$/, '')}••••••`)}
                              </span>
                              <span aria-hidden="true">·</span>
                              <span>
                                {zh ? `同开 ≤${k.max_concurrent_vms} 台` : `Max ${k.max_concurrent_vms} VMs`}
                              </span>
                              <span aria-hidden="true">·</span>
                              <span>
                                {hasIdleKill
                                  ? zh
                                    ? `空闲 ${k.idle_auto_kill_min}m 关停`
                                    : `Idle kill ${k.idle_auto_kill_min}m`
                                  : zh
                                    ? '默认自动关停'
                                    : 'Auto idle stop'}
                              </span>
                            </div>
                          </div>
                        </div>

                        <div className="flex items-center gap-1 shrink-0">
                          {onOpenConnectWithKey && (
                            <ActionButton
                              variant="primary"
                              size="xs"
                              icon={<Zap />}
                              onClick={() => onOpenConnectWithKey(k.raw_key || k.key_prefix)}
                            >
                              {zh ? '一键接入' : 'Connect'}
                            </ActionButton>
                          )}
                          <IconButton
                            label={zh ? '停用这把密钥' : 'Revoke key'}
                            onClick={() => handleRevokeKey(k)}
                            className="hover:text-[var(--coral-text)]"
                          >
                            <Trash2 className="w-3.5 h-3.5" />
                          </IconButton>
                        </div>
                      </div>

                      {/* Recessed Stardust Segmented CU budget bars */}
                      <InsetWell padding="sm">
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                          <div className="space-y-2">
                            <div className="flex items-center justify-between gap-2 text-[11.5px]">
                              <span className="text-fg-secondary">
                                {zh ? '今天已用 / 每日上限' : 'Used today / daily cap'}
                              </span>
                              <span className="ch-num font-bold text-fg">
                                {hasDailyCap ? (
                                  <>
                                    <AnimatedNumber value={k.used_cu_today} format={fmtCU1} /> /{' '}
                                    {formatCU(k.max_budget_cu_daily, 0)} CU
                                  </>
                                ) : (
                                  <>
                                    <AnimatedNumber value={k.used_cu_today} format={fmtCU1} /> CU ·{' '}
                                    {zh ? '不限' : 'Unlimited'}
                                  </>
                                )}
                              </span>
                            </div>
                            <SegmentedQuotaBar
                              value={dailyPct}
                              segments={18}
                              tone={dailyTone}
                            />
                          </div>

                          <div className="space-y-2">
                            <div className="flex items-center justify-between gap-2 text-[11.5px]">
                              <span className="text-fg-secondary">
                                {zh ? '累计已用 / 总上限' : 'Used in total / total cap'}
                              </span>
                              <span className="ch-num font-bold text-fg">
                                {hasTotalCap ? (
                                  <>
                                    <AnimatedNumber value={k.used_cu_total} format={fmtCU1} /> /{' '}
                                    {formatCU(k.max_budget_cu_total, 0)} CU
                                  </>
                                ) : (
                                  <>
                                    <AnimatedNumber value={k.used_cu_total} format={fmtCU1} /> CU ·{' '}
                                    {zh ? '不限' : 'Unlimited'}
                                  </>
                                )}
                              </span>
                            </div>
                            <SegmentedQuotaBar
                              value={totalPct}
                              segments={18}
                              tone={totalTone}
                            />
                          </div>
                        </div>
                      </InsetWell>

                      <div className="flex flex-wrap items-center justify-between gap-2 pt-3 border-t border-line-faint">
                        <div className="flex flex-wrap gap-1">
                          {(k.allowed_gpus || []).map((g) => (
                            <HardwareTierBadge key={g} accelerator={g} size="xs" />
                          ))}
                        </div>
                        <div className="ch-num text-[11px] text-fg-muted">
                          {(k.allowed_groups || []).length > 0
                            ? k.allowed_groups.map((g) => `#${g}`).join(' ')
                            : zh
                              ? '可用全部账号分组'
                              : 'All account groups'}
                        </div>
                      </div>
                    </div>
                  </LayeredCard>
                );
              })}
            </div>
          )}
        </div>
      )}

      {/* ===================================================================
       * Tab 2 — Outbound proxy pool (Webshare bulk import + test + auto-assign + grab-only mode)
       * ================================================================= */}
      {activeTab === 'proxies' && (
        <div className="space-y-4">
          {/* Grab-Only Proxy Mode Card — solves slow Webshare bandwidth & latency! */}
          <LayeredCard
            padding="md"
            staggerIndex={0}
            style={{
              borderColor:
                (routerPolicy?.proxy_grab_only ?? true)
                  ? 'var(--emerald-border)'
                  : 'var(--border-subtle)',
            }}
          >
            <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-4">
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <Zap
                    className="w-4 h-4 shrink-0"
                    style={{
                      color:
                        (routerPolicy?.proxy_grab_only ?? true)
                          ? 'var(--emerald-text)'
                          : 'var(--text-muted)',
                    }}
                  />
                  <span className="text-[14px] font-semibold text-fg">
                    {zh
                      ? '仅抢卡与控制面走代理，抢到后数据面直连（推荐）'
                      : 'Grab-Only Proxy Mode — Fast Direct Runtime Data Plane (Recommended)'}
                  </span>
                  <StatusPill
                    size="xs"
                    tone={(routerPolicy?.proxy_grab_only ?? true) ? 'emerald' : 'neutral'}
                  >
                    {(routerPolicy?.proxy_grab_only ?? true)
                      ? zh
                        ? '抢到卡后自动直连提速'
                        : 'Direct after grab'
                      : zh
                        ? '全程走代理'
                        : 'Full tunnel'}
                  </StatusPill>
                </div>
                <p className="text-[12px] leading-relaxed text-fg-secondary">
                  {zh
                    ? '开启后：只有抢卡 (/tun/m/assign)、登录刷新和查额度走 Webshare 代理（每次仅几 KB，实现多区扫库存与 IP 隔离、几乎不耗流量）；抢到显卡后，Jupyter 终端、文件传输、ComfyUI 与大模型推理界面全部直连本机高速网络，不卡顿不烧代理带宽。'
                    : 'Only lightweight OAuth, quota, and GPU-grab calls use the bound proxy for multi-region discovery and IP isolation; once acquired, Jupyter, file transfers, and ComfyUI/LLM traffic bypass slow proxies directly.'}
                </p>
              </div>
              <div className="shrink-0">
                <Switch
                  checked={routerPolicy?.proxy_grab_only ?? true}
                  disabled={savingGrabOnly}
                  onChange={(checked) => void handleToggleProxyGrabOnly(checked)}
                  label={zh ? '仅抢卡走代理' : 'Grab-only proxy'}
                />
              </div>
            </div>
          </LayeredCard>

          <LayeredCard
            padding="none"
            staggerIndex={1}
            title={t('cfg.proxies')}
            subtitle={
              proxies.length > 0
                ? zh
                  ? `共 ${proxyStats.total} 条代理 · ${proxyStats.healthy} 条可用${proxyStats.unreachable > 0 ? ` · ${proxyStats.unreachable} 条连不上` : ''} · 覆盖 ${proxyStats.regionCount} 个地区 · 已绑定 ${proxyStats.totalBound} 个账号`
                  : `${proxyStats.total} proxies · ${proxyStats.healthy} healthy${proxyStats.unreachable > 0 ? ` · ${proxyStats.unreachable} unreachable` : ''} · ${proxyStats.regionCount} regions · ${proxyStats.totalBound} bound`
                : zh
                  ? '支持一键导入 Webshare 导出的 .txt（ip:port:user:pass）、并发测试 Google Colab 连通性，并按地区均衡分配给所有账号。'
                  : 'Bulk-import Webshare .txt lists (ip:port:user:pass), batch-test Google Colab reachability, and auto-assign evenly across regions.'
            }
            headerRight={
              <div className="flex flex-wrap items-center gap-1.5">
                <ActionButton
                  variant="secondary"
                  size="xs"
                  icon={<Upload />}
                  onClick={() => setImportProxyModalOpen(true)}
                >
                  {zh ? '批量导入' : 'Import .txt'}
                </ActionButton>
                {proxies.length > 0 && (
                  <>
                    <ActionButton
                      variant="secondary"
                      size="xs"
                      icon={<Wifi />}
                      loading={testingAllProxies}
                      disabled={testingAllProxies || assigningProxies}
                      onClick={() => void handleTestAllProxies()}
                    >
                      {zh ? '一键测速全部' : 'Test All'}
                    </ActionButton>
                    <ActionButton
                      variant="primary"
                      size="xs"
                      icon={<Shuffle />}
                      loading={assigningProxies}
                      disabled={testingAllProxies || assigningProxies}
                      onClick={() => setAssignModalOpen(true)}
                    >
                      {zh ? '分配给账号池' : 'Auto-Assign'}
                    </ActionButton>
                  </>
                )}
                {proxyStats.unreachable > 0 && (
                  <ActionButton
                    variant="danger"
                    size="xs"
                    icon={<Trash2 />}
                    loading={cleaningUnhealthy}
                    disabled={cleaningUnhealthy}
                    onClick={() => void handleDeleteUnhealthyProxies()}
                  >
                    {zh ? `清理失效 (${proxyStats.unreachable})` : `Prune Dead (${proxyStats.unreachable})`}
                  </ActionButton>
                )}
              </div>
            }
          >
            {proxies.length === 0 ? (
              <EmptyState
                icon={<Globe />}
                title={zh ? '还没有导入代理池（默认本机直连）' : 'No proxies imported yet (Direct by default)'}
                description={
                  zh
                    ? '直接导入 Webshare 导出的 .txt 文件（每行 ip:port:user:pass），系统会自动去重、并发测速并识别出口地区，再一键按美/欧/亚地区均衡分配给所有账号。'
                    : 'Import Webshare .txt files (ip:port:user:pass per line) to auto-deduplicate, test Google Colab reachability, detect exit regions, and distribute across your accounts.'
                }
                action={
                  <div className="flex flex-wrap items-center justify-center gap-2">
                    <ActionButton
                      variant="primary"
                      icon={<Upload />}
                      onClick={() => setImportProxyModalOpen(true)}
                    >
                      {zh ? '批量导入 Webshare .txt' : 'Bulk Import .txt'}
                    </ActionButton>
                    <ActionButton
                      variant="secondary"
                      icon={<Plus />}
                      onClick={() => setAddProxyModalOpen(true)}
                    >
                      {zh ? '手动添加单条' : 'Add Single'}
                    </ActionButton>
                  </div>
                }
              />
            ) : (
              <ul className="ui-stagger divide-y divide-line-faint">
                {proxies.map((p) => {
                  const probe = probeMap[p.id];
                  const latency = probe?.latency_ms ?? p.latency_ms;
                  const healthy = probe ? probe.healthy : p.healthy;
                  const checked = Boolean(probe || p.last_checked_at);
                  const errText = probe?.error ?? p.last_error;
                  const regionLabel = probe?.region || p.region;
                  const exitIpLabel = probe?.exit_ip || p.exit_ip;
                  return (
                    <li
                      key={p.id}
                      className="px-5 sm:px-6 py-3.5 flex flex-col lg:flex-row lg:items-center gap-x-6 gap-y-2.5 transition-colors hover:bg-[var(--hover-fill)] last:rounded-b-[15px]"
                    >
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-[13.5px] font-semibold text-fg">{p.name}</span>
                          <StatusPill size="xs" mono>
                            {p.protocol.toUpperCase()}
                          </StatusPill>
                          {probe?.colab_ok && (
                            <StatusPill size="xs" tone="emerald">
                              Colab ✓
                            </StatusPill>
                          )}
                        </div>
                        <div className="ch-num text-[12px] text-fg-secondary truncate">
                          {displayProxy(p.masked_url || p.url).replace(/%2A/gi, '*')}
                        </div>
                        {!healthy && errText && (
                          <div className="text-[11px] text-[var(--coral-text)] truncate" title={errText}>
                            {errText}
                          </div>
                        )}
                      </div>

                      <div className="lg:w-48 shrink-0 text-[12px]">
                        <div className="ch-num text-fg">
                          {exitIpLabel ? displayIP(exitIpLabel) : zh ? '待测速识别' : 'Not probed'}
                        </div>
                        {regionLabel && (
                          <div className="text-[11.5px] font-medium text-fg-muted">{regionLabel}</div>
                        )}
                      </div>

                      <div className="flex flex-wrap items-center gap-2 lg:justify-end shrink-0">
                        <StatusPill
                          size="xs"
                          mono
                          dot
                          tone={
                            !checked
                              ? 'neutral'
                              : !healthy
                                ? 'rose'
                                : latency > 0 && latency < 220
                                  ? 'emerald'
                                  : 'amber'
                          }
                        >
                          {!checked ? (
                            zh ? '未测速' : 'Untested'
                          ) : healthy ? (
                            <>
                              <AnimatedNumber value={latency} decimals={0} /> ms
                            </>
                          ) : zh ? (
                            '连不上'
                          ) : (
                            'Unreachable'
                          )}
                        </StatusPill>
                        <StatusPill
                          size="xs"
                          mono
                          tone={p.bound_accounts > 0 ? 'sky' : 'neutral'}
                        >
                          {zh ? `已绑 ${p.bound_accounts} 号` : `${p.bound_accounts} bound`}
                        </StatusPill>
                        <ActionButton
                          variant="secondary"
                          size="xs"
                          icon={<Wifi />}
                          loading={probingId === p.id}
                          disabled={testingAllProxies || probingId === p.id}
                          onClick={() => void handleProbeUrl('', p.id)}
                        >
                          {zh ? '测速' : 'Test'}
                        </ActionButton>
                        <IconButton
                          label={zh ? '删除这个代理' : 'Delete this proxy'}
                          onClick={() => handleDeleteProxy(p.id)}
                          className="hover:text-[var(--rose-text)]"
                        >
                          <Trash2 className="w-3.5 h-3.5" />
                        </IconButton>
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
          </LayeredCard>
        </div>
      )}

      {/* Bulk import proxy pool modal (Webshare .txt / multi-line paste) */}
      <DialogModal
        open={importProxyModalOpen}
        onClose={() => {
          if (!importingProxies) setImportProxyModalOpen(false);
        }}
        size="lg"
        icon={<Upload />}
        title={zh ? '批量导入代理池（支持 Webshare .txt）' : 'Bulk Import Proxy Pool'}
        subtitle={
          zh
            ? '可直接选择多个 Webshare 导出的 .txt 文件或粘贴文本；支持 ip:port:user:pass、user:pass@ip:port 与完整 URL，自动按 IP:端口去重。'
            : 'Select one or more Webshare .txt files or paste lines (ip:port:user:pass, user:pass@ip:port, or full URL). Auto-deduplicates by host:port.'
        }
        footer={
          <div className="flex items-center justify-between gap-3 w-full">
            <span className="ch-num text-[12px] text-fg-muted">
              {importPreviewCount > 0
                ? zh
                  ? `已识别 ${importPreviewCount} 行代理`
                  : `${importPreviewCount} proxy line(s) detected`
                : zh
                  ? '请选择 .txt 文件或粘贴代理列表'
                  : 'Select .txt file(s) or paste lines'}
            </span>
            <div className="flex items-center gap-2">
              <ActionButton
                variant="ghost"
                disabled={importingProxies}
                onClick={() => setImportProxyModalOpen(false)}
              >
                {t('common.cancel')}
              </ActionButton>
              <ActionButton
                variant="primary"
                type="submit"
                form={IMPORT_PROXY_FORM_ID}
                loading={importingProxies}
                disabled={importPreviewCount === 0 || importingProxies}
                icon={<Upload />}
              >
                {importingProxies
                  ? zh
                    ? importAutoTest
                      ? '导入并并发测速中…'
                      : '导入中…'
                    : 'Importing…'
                  : zh
                    ? `导入 ${importPreviewCount > 0 ? importPreviewCount : ''} 条代理`
                    : `Import ${importPreviewCount || ''}`}
              </ActionButton>
            </div>
          </div>
        }
      >
        <form
          id={IMPORT_PROXY_FORM_ID}
          onSubmit={handleImportProxies}
          onDragEnter={(e) => {
            e.preventDefault();
            e.stopPropagation();
            setImportDragActive(true);
          }}
          onDragOver={(e) => {
            e.preventDefault();
            e.stopPropagation();
            if (!importDragActive) setImportDragActive(true);
          }}
          onDragLeave={(e) => {
            e.preventDefault();
            if (e.currentTarget.contains(e.relatedTarget as Node | null)) return;
            setImportDragActive(false);
          }}
          onDrop={(e) => {
            void handleImportDrop(e);
          }}
          className="space-y-4"
        >
          <input
            ref={importFileInputRef}
            type="file"
            accept=".txt,.csv,.list,text/plain"
            multiple
            className="hidden"
            onChange={(e) => {
              void handleImportProxyFiles(e.target.files);
              e.target.value = '';
            }}
          />

          <div
            role="button"
            tabIndex={0}
            onClick={() => importFileInputRef.current?.click()}
            onKeyDown={(e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault();
                importFileInputRef.current?.click();
              }
            }}
            className={cn(
              'rounded-xl border border-dashed px-4 py-4 text-center transition-all cursor-pointer select-none',
              importDragActive
                ? 'border-[var(--accent)] bg-[var(--accent-soft)]/50'
                : 'border-line-strong bg-surface-1/70 hover:border-[var(--accent)] hover:bg-surface-2/80',
            )}
          >
            <div className="flex flex-col items-center gap-1.5">
              <div className="flex items-center justify-center w-8 h-8 rounded-lg bg-surface-2 border border-line-faint text-fg-secondary">
                <Upload className="w-4 h-4" />
              </div>
              <div className="text-[12.5px] font-medium text-fg">
                {importDragActive
                  ? zh
                    ? '松开鼠标即可导入 .txt 代理文件'
                    : 'Drop .txt proxy file(s) here'
                  : zh
                    ? '把 Webshare .txt 文件直接拖到这里，或点击选择（支持多选）'
                    : 'Drag & drop Webshare .txt file(s) here, or click to browse (multi-select)'}
              </div>
              <div className="text-[11px] text-fg-muted">
                {importFileNames.length > 0
                  ? zh
                    ? `已载入：${importFileNames.join('、')}`
                    : `Loaded: ${importFileNames.join(', ')}`
                  : zh
                    ? '自动跳过空行、按 IP:端口 去重，支持把 10 条和 20 条两份文件一起拖进来'
                    : 'Skips blank lines and deduplicates by host:port across multiple files'}
              </div>
            </div>
          </div>

          <div className="flex items-center justify-between gap-2">
            <span className="text-[11.5px] text-fg-muted">
              {zh ? '或直接在下方粘贴（每行一条，支持 ip:port:user:pass）' : 'Or paste lines directly below'}
            </span>
            {importRawText.trim() && (
              <ActionButton
                variant="ghost"
                size="xs"
                onClick={() => {
                  setImportRawText('');
                  setImportFileNames([]);
                }}
              >
                {zh ? '清空' : 'Clear'}
              </ActionButton>
            )}
          </div>

          <Field
            label={zh ? '代理列表' : 'Proxy lines (one per line)'}
            htmlFor="bulk-proxy-textarea"
          >
            <textarea
              id="bulk-proxy-textarea"
              rows={6}
              value={importRawText}
              onChange={(e) => setImportRawText(e.target.value)}
              placeholder={`150.241.x.x:5681:username:password\n46.203.x.x:7517:username:password\nsocks5://user:pass@host:1080`}
              spellCheck={false}
              className="ui-input ch-num font-mono text-[12px] leading-relaxed min-h-[132px]"
            />
          </Field>

          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <Field label={zh ? '默认协议（无前缀行使用）' : 'Default protocol'} htmlFor="bulk-proxy-proto">
              <select
                id="bulk-proxy-proto"
                value={importProtocol}
                onChange={(e) => setImportProtocol(e.target.value as 'http' | 'socks5' | 'https')}
                className="ui-input cursor-pointer"
              >
                <option value="socks5">
                  {zh ? 'SOCKS5（默认推荐 · Webshare 原生支持，避免 HTTP CONNECT 被拦截）' : 'SOCKS5 (Recommended · avoids plaintext HTTP CONNECT resets)'}
                </option>
                <option value="http">{zh ? 'HTTP（仅海外直连网络使用）' : 'HTTP'}</option>
                <option value="https">HTTPS</option>
              </select>
            </Field>
            <Field label={zh ? '命名前缀' : 'Name prefix'} htmlFor="bulk-proxy-prefix">
              <input
                id="bulk-proxy-prefix"
                type="text"
                value={importPrefix}
                onChange={(e) => setImportPrefix(e.target.value)}
                placeholder="Webshare"
                className="ui-input"
              />
            </Field>
          </div>

          <InsetWell padding="sm">
            <div className="flex items-center justify-between gap-3">
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-fg">
                  {zh ? '导入后立即并发测试连通性与 Google Colab 延迟' : 'Auto-test connectivity & regions after import'}
                </div>
                <div className="text-[11px] text-fg-muted">
                  {zh
                    ? '并发检测出口 IP、国家地区和访问 colab.research.google.com 的真实延迟（每批约 3～8 秒）。'
                    : 'Detects exit IP, region, and real latency to Google Colab concurrently.'}
                </div>
              </div>
              <Switch
                checked={importAutoTest}
                onChange={setImportAutoTest}
                label={zh ? '自动测速' : 'Auto test'}
              />
            </div>
          </InsetWell>
        </form>
      </DialogModal>

      {/* Auto-assign proxy pool to Colab accounts modal */}
      <DialogModal
        open={assignModalOpen}
        onClose={() => {
          if (!assigningProxies) setAssignModalOpen(false);
        }}
        size="md"
        icon={<Shuffle />}
        title={zh ? '一键分配代理池给账号' : 'Auto-Assign Proxies to Accounts'}
        subtitle={
          zh
            ? '仅对 Google Colab 账号生效（不会动 SSH 租卡节点）。系统会按不同国家/地区交错分配健康代理，让多账号抢卡同时覆盖多个 Google 机房大区。'
            : 'Applies to Google Colab accounts only (SSH nodes untouched). Distributes healthy proxies evenly across regions for maximum grab hit rate.'
        }
        footer={
          <div className="flex justify-end">
            <ActionButton
              variant="ghost"
              disabled={assigningProxies}
              onClick={() => setAssignModalOpen(false)}
            >
              {t('common.cancel')}
            </ActionButton>
          </div>
        }
      >
        <div className="space-y-2.5">
          <button
            type="button"
            disabled={assigningProxies || proxyStats.healthy === 0}
            onClick={() => void handleAutoAssignProxies({ overwrite_existing: true })}
            className="w-full text-left rounded-2xl border p-3.5 cursor-pointer transition-all bg-surface-2 hover:border-[var(--emerald)] disabled:opacity-50"
            style={{ borderColor: 'var(--emerald-border)' }}
          >
            <div className="flex items-center justify-between gap-2">
              <span className="text-[13px] font-semibold text-fg">
                {zh ? '🔀 全池按地区重新均衡分配（推荐）' : 'Rebalance all Colab accounts across regions (Recommended)'}
              </span>
              <StatusPill size="xs" tone="emerald">
                {zh ? `${proxyStats.healthy} 条可用` : `${proxyStats.healthy} healthy`}
              </StatusPill>
            </div>
            <p className="mt-1 text-[11.5px] leading-relaxed text-fg-secondary">
              {zh
                ? '把所有 Colab 账号均匀摊到不同地区的健康代理上（优先低延迟），最大化多区抢卡命中率，并自动避开测速失败的代理。'
                : 'Evenly redistributes every Colab account across healthy multi-region proxies (fastest first).'}
            </p>
          </button>

          <button
            type="button"
            disabled={assigningProxies || proxyStats.healthy === 0}
            onClick={() => void handleAutoAssignProxies({ overwrite_existing: false })}
            className="w-full text-left rounded-2xl border border-line-faint p-3.5 cursor-pointer transition-all bg-surface-1 hover:bg-surface-2 hover:border-line-strong disabled:opacity-50"
          >
            <div className="text-[13px] font-semibold text-fg">
              {zh ? '✨ 仅补齐未绑定或代理失效的账号' : 'Assign only unbound or broken-proxy accounts'}
            </div>
            <p className="mt-1 text-[11.5px] leading-relaxed text-fg-secondary">
              {zh
                ? '保留已绑定健康代理的账号不动，只把还在直连或绑定了失效代理的账号分配到负载最低的健康代理。'
                : 'Keeps existing healthy bindings intact and assigns only unbound or unreachable accounts.'}
            </p>
          </button>

          <button
            type="button"
            disabled={assigningProxies}
            onClick={() => void handleAutoAssignProxies({ clear_all: true })}
            className="w-full text-left rounded-2xl border border-line-faint p-3.5 cursor-pointer transition-all bg-surface-1 hover:bg-surface-2 hover:border-[var(--coral-border)] disabled:opacity-50"
          >
            <div className="text-[13px] font-semibold text-[var(--coral-text)]">
              {zh ? '🔌 全部解绑，恢复本机直连' : 'Unbind all accounts (back to Direct)'}
            </div>
            <p className="mt-1 text-[11.5px] leading-relaxed text-fg-secondary">
              {zh
                ? '保留代理列表，但将所有 Colab 账号改回直连（方便随时对比挂代理前后的抢卡效果）。'
                : 'Keeps saved proxies in the list while returning all Colab accounts to Direct connection.'}
            </p>
          </button>
        </div>
      </DialogModal>

      {/* Add proxy node */}
      <DialogModal
        open={addProxyModalOpen}
        onClose={closeAddProxyModal}
        size="md"
        icon={<Globe />}
        title={t('cfg.add_proxy')}
        subtitle={
          zh
            ? '支持 HTTP / HTTPS / SOCKS5，代理的账号密码会加密保存在本机'
            : 'HTTP / HTTPS / SOCKS5 — proxy credentials are stored encrypted on this machine'
        }
        footer={
          <div className="flex justify-end gap-2">
            <ActionButton variant="ghost" onClick={closeAddProxyModal}>
              {t('common.cancel')}
            </ActionButton>
            <ActionButton
              variant="primary"
              type="submit"
              form={ADD_PROXY_FORM_ID}
              loading={savingProxy}
              icon={<Plus />}
            >
              {t('cfg.add_proxy')}
            </ActionButton>
          </div>
        }
      >
        <form id={ADD_PROXY_FORM_ID} onSubmit={handleAddProxy} className="space-y-4">
          <Field label={zh ? '给代理起个名字' : 'Proxy name'} htmlFor="proxy-name">
            <input
              id="proxy-name"
              type="text"
              required
              value={proxyName}
              onChange={(e) => setProxyName(e.target.value)}
              placeholder={zh ? '如 US-LAX-01' : 'e.g. US-LAX-01'}
              className="ui-input"
            />
          </Field>

          <Field label={zh ? '代理地址（支持 ip:port:user:pass 或完整 URL）' : 'Proxy URL (or ip:port:user:pass)'} htmlFor="proxy-url">
            <input
              id="proxy-url"
              type="text"
              required
              value={proxyUrl}
              onChange={(e) => {
                setProxyUrl(e.target.value);
                setInlineProbe(null);
              }}
              placeholder="ip:port:user:pass or socks5://user:pass@host:1080"
              className="ui-input ch-num"
            />
          </Field>

          <Field label={zh ? '所在地区（可选）' : 'Region (optional)'} htmlFor="proxy-region">
            <input
              id="proxy-region"
              type="text"
              value={proxyRegion}
              onChange={(e) => setProxyRegion(e.target.value)}
              placeholder={zh ? '如 US-California' : 'e.g. US-California'}
              className="ui-input"
            />
          </Field>

          <InsetWell padding="sm">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="min-w-0 text-[12px]">
                {inlineProbe ? (
                  inlineProbe.healthy ? (
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusPill tone="emerald" size="xs" dot mono>
                        {inlineProbe.latency_ms} ms
                      </StatusPill>
                      <span className="ch-num text-fg-secondary">
                        {zh ? '出口 IP' : 'Exit IP'} {displayIP(inlineProbe.exit_ip)} ·{' '}
                        {inlineProbe.region || (zh ? '已连通' : 'OK')}
                      </span>
                    </div>
                  ) : (
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusPill tone="rose" size="xs" dot>
                        {zh ? '连不上' : 'Unreachable'}
                      </StatusPill>
                      <span className="text-fg-secondary">
                        {inlineProbe.error || (zh ? '连接超时，请检查代理地址' : 'Timeout')}
                      </span>
                    </div>
                  )
                ) : (
                  <span className="text-fg-muted">
                    {zh
                      ? '保存前可以先测一下能不能连通'
                      : 'Test the connection before saving'}
                  </span>
                )}
              </div>
              <ActionButton
                variant="secondary"
                size="xs"
                icon={<Wifi />}
                loading={probingId === '__inline__'}
                disabled={!proxyUrl.trim()}
                onClick={() => handleProbeUrl(proxyUrl, '__inline__')}
              >
                {zh ? '测试连通' : 'Test connection'}
              </ActionButton>
            </div>
          </InsetWell>
        </form>
      </DialogModal>

      {/* Mint scoped agent key */}
      {createKeyModalOpen && (
        <CreateAPIKeyModal
          onClose={() => setCreateKeyModalOpen(false)}
          onCreated={(created) => {
            setKeys((prev) => [created, ...prev]);
            setNewlyCreatedKey(created);
            setCreateKeyModalOpen(false);
          }}
        />
      )}
    </div>
  );
}

function CreateAPIKeyModal({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (k: AgentAPIKey) => void;
}) {
  const { locale, t } = useI18n();
  const zh = locale === 'zh-CN';

  const [name, setName] = useState('');
  const [strategy, setStrategy] = useState<RoutingStrategy>('waste-zero');
  const [groupsCsv, setGroupsCsv] = useState('research-core, high-vram');
  const [allowedGpus, setAllowedGpus] = useState<AcceleratorType[]>([
    'G4',
    'H100',
    'A100',
    'L4',
    'T4',
    'V6E1',
  ]);
  const [dailyCap, setDailyCap] = useState(50);
  const [totalCap, setTotalCap] = useState(250);
  const [maxVms, setMaxVms] = useState(4);
  const [idleKillMin, setIdleKillMin] = useState(20);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setSubmitting(true);
    setSubmitError(null);
    const groups = groupsCsv
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean);
    try {
      const created = await api.createAPIKey({
        name: name.trim(),
        default_strategy: strategy,
        allowed_groups: groups,
        allowed_gpus: allowedGpus,
        max_budget_cu_daily: dailyCap,
        max_budget_cu_total: totalCap,
        max_concurrent_vms: maxVms,
        idle_auto_kill_min: idleKillMin,
      });
      onCreated(created);
    } catch (err) {
      if (err instanceof APIError || !isDemoSiteMode()) {
        setSubmitError(
          err instanceof Error && err.message
            ? err.message
            : zh
              ? '创建密钥失败，请检查网络连接或管理员权限后重试'
              : 'Failed to create API key — check daemon connection and retry',
        );
        return;
      }
      const rand = Math.random().toString(36).slice(2, 18);
      const rawKey = `ch_sk_live_${rand}`;
      onCreated({
        id: `key_${rand.slice(0, 6)}`,
        name: name.trim(),
        key_prefix: rawKey.slice(0, 15),
        raw_key: rawKey,
        allowed_groups: groups,
        allowed_gpus: allowedGpus,
        default_strategy: strategy,
        max_budget_cu_daily: dailyCap,
        max_budget_cu_total: totalCap,
        used_cu_today: 0,
        used_cu_total: 0,
        max_concurrent_vms: maxVms,
        idle_auto_kill_min: idleKillMin,
        enabled: true,
        created_at: new Date().toISOString(),
      });
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <DialogModal
      open
      onClose={onClose}
      size="lg"
      icon={<KeyRound />}
      title={t('cfg.create_key')}
      subtitle={
        zh
          ? '密钥只在创建后完整显示一次；这里设的上限会被严格执行，用到上限就自动停'
          : 'The key is shown in full only once; the limits below are strictly enforced'
      }
      footer={
        <div className="flex justify-end gap-2">
          <ActionButton variant="ghost" onClick={onClose}>
            {t('common.cancel')}
          </ActionButton>
          <ActionButton variant="primary" type="submit" form={CREATE_KEY_FORM_ID} loading={submitting}>
            {t('cfg.create_key')}
          </ActionButton>
        </div>
      }
    >
      <form id={CREATE_KEY_FORM_ID} onSubmit={handleSubmit} className="space-y-4">
        {submitError && (
          <div
            data-tone="coral"
            role="alert"
            className="flex items-center gap-2 rounded-xl border px-3 py-2 text-[12px]"
            style={{
              color: 'var(--tone-fg)',
              backgroundColor: 'var(--tone-soft)',
              borderColor: 'var(--tone-border)',
            }}
          >
            <AlertCircle className="w-3.5 h-3.5 shrink-0" />
            <span>{submitError}</span>
          </div>
        )}
        <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <Field label={zh ? '给谁用（起个名字）' : 'Key label'} htmlFor="key-name">
            <input
              id="key-name"
              type="text"
              required
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="e.g. Antigravity-Swarm"
              className="ui-input"
            />
          </Field>

          <Field label={zh ? '默认怎么挑账号' : 'Default Routing Strategy'} htmlFor="key-strategy">
            <select
              id="key-strategy"
              value={strategy}
              onChange={(e) => setStrategy(e.target.value as RoutingStrategy)}
              className={cn('ui-input', !zh && 'ch-num')}
            >
              {ALL_ROUTING_STRATEGIES.map((s) => (
                <option key={s} value={s}>
                  {strategyLabel(s, zh)}
                </option>
              ))}
            </select>
          </Field>
        </div>

        <InsetWell label={zh ? '用量上限' : 'Budgets & Limits'}>
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
            <Field label={zh ? '每日 CU 上限' : 'Daily CU Cap'} htmlFor="key-daily">
              <input
                id="key-daily"
                type="number"
                min={1}
                value={dailyCap}
                onChange={(e) => setDailyCap(Number(e.target.value))}
                className="ui-input ch-num"
              />
            </Field>
            <Field label={zh ? '累计 CU 上限' : 'Total CU Cap'} htmlFor="key-total">
              <input
                id="key-total"
                type="number"
                min={1}
                value={totalCap}
                onChange={(e) => setTotalCap(Number(e.target.value))}
                className="ui-input ch-num"
              />
            </Field>
            <Field label={zh ? '最多同时开几台' : 'Max VMs'} htmlFor="key-vms">
              <input
                id="key-vms"
                type="number"
                min={1}
                max={16}
                value={maxVms}
                onChange={(e) => setMaxVms(Number(e.target.value))}
                className="ui-input ch-num"
              />
            </Field>
            <Field label={zh ? '空闲几分钟自动关停' : 'Idle Kill (m)'} htmlFor="key-idle">
              <input
                id="key-idle"
                type="number"
                min={5}
                value={idleKillMin}
                onChange={(e) => setIdleKillMin(Number(e.target.value))}
                className="ui-input ch-num"
              />
            </Field>
          </div>
        </InsetWell>

        <Field
          label={zh ? '可以用哪些分组的账号（逗号分隔）' : 'Allowed Account Groups'}
          htmlFor="key-groups"
        >
          <input
            id="key-groups"
            type="text"
            value={groupsCsv}
            onChange={(e) => setGroupsCsv(e.target.value)}
            className="ui-input ch-num"
          />
        </Field>

        <Field label={zh ? '可以用哪些显卡' : 'Allowed GPU / TPU Tiers'}>
          <div className="flex flex-wrap gap-1.5">
            {ALL_ACCELERATORS.map((g) => {
              const on = allowedGpus.includes(g);
              return (
                <button
                  key={g}
                  type="button"
                  aria-pressed={on}
                  onClick={() =>
                    setAllowedGpus((prev) =>
                      prev.includes(g) ? prev.filter((x) => x !== g) : [...prev, g],
                    )
                  }
                  className={cn(
                    'rounded-full px-3 py-1 text-xs ch-num font-semibold border transition-colors cursor-pointer',
                    on
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                      : 'bg-surface-1 text-fg-muted border-line hover:border-line-strong hover:text-fg-secondary',
                  )}
                >
                  {g}
                </button>
              );
            })}
          </div>
        </Field>
      </form>
    </DialogModal>
  );
}

export default SettingsPage;
