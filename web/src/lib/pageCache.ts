import type {
  Account,
  AgentAPIKey,
  Experiment,
  GPUGrabTicket,
  HardwareSpec,
  LLMGatewayStatus,
  ProxyConfig,
  RouteBinding,
  RouterPolicy,
  RuntimeSession,
  SavingsReceiptStats,
  ToolTraceEvent,
} from '../types';
import {
  ADMIN_TOKEN_CHANGED_EVENT,
  api,
  UNAUTHORIZED_EVENT,
} from './api';
import { v11Api } from './apiV11';
import { isDemoSiteMode } from './demoSiteAdapter';

export interface RouterPageCacheEntry {
  policy: RouterPolicy;
  bindings: RouteBinding[];
  traces: ToolTraceEvent[];
  sessions?: RuntimeSession[];
  accounts?: Account[];
  syncedAtMs: number;
}

export interface SettingsPageCacheEntry {
  keys: AgentAPIKey[];
  proxies: ProxyConfig[];
  syncedAtMs: number;
}

export interface WorkbenchPageCacheEntry {
  sessions: RuntimeSession[];
  experiments: Experiment[];
  grabTickets: GPUGrabTicket[];
  accounts: Account[];
  hardwareCatalog: HardwareSpec[];
  llmStatus: LLMGatewayStatus | null;
  syncedAtMs: number;
  lastUpstreamSyncAtMs?: number;
}

export interface SavingsPageCacheEntry {
  stats: SavingsReceiptStats;
  syncedAtMs: number;
}

export interface PageCacheMap {
  router: RouterPageCacheEntry;
  settings: SettingsPageCacheEntry;
  workbench: WorkbenchPageCacheEntry;
  savings: SavingsPageCacheEntry;
}

type PageCacheKey = keyof PageCacheMap;

const store: Partial<PageCacheMap> = {};
const inFlightPrefetch = new Map<PageCacheKey, Promise<void>>();

let listenersBound = false;
function ensureAuthResetListeners(): void {
  if (listenersBound || typeof window === 'undefined') return;
  listenersBound = true;
  const reset = () => clearAllPageCaches();
  window.addEventListener(UNAUTHORIZED_EVENT, reset);
  window.addEventListener(ADMIN_TOKEN_CHANGED_EVENT, reset);
}

export function getPageCache<K extends PageCacheKey>(key: K): PageCacheMap[K] | undefined {
  ensureAuthResetListeners();
  return store[key];
}

export function setPageCache<K extends PageCacheKey>(key: K, value: PageCacheMap[K]): void {
  ensureAuthResetListeners();
  store[key] = value;
}

export function patchPageCache<K extends PageCacheKey>(
  key: K,
  patch: Partial<PageCacheMap[K]>,
): void {
  ensureAuthResetListeners();
  const prev = store[key];
  if (!prev) return;
  store[key] = { ...prev, ...patch } as PageCacheMap[K];
}

export function clearAllPageCaches(): void {
  delete store.router;
  delete store.settings;
  delete store.workbench;
  delete store.savings;
  inFlightPrefetch.clear();
}

function canPrefetchNow(): boolean {
  if (typeof window === 'undefined' || isDemoSiteMode()) return false;
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return false;
  return true;
}

function runDedupedPrefetch(key: PageCacheKey, fn: () => Promise<void>): Promise<void> {
  const existing = inFlightPrefetch.get(key);
  if (existing) return existing;
  const p = fn()
    .catch(() => {})
    .finally(() => {
      inFlightPrefetch.delete(key);
    });
  inFlightPrefetch.set(key, p);
  return p;
}

/**
 * Lightweight background warmup for Developer Tools -> MCP Router (`/router`).
 * Fetches only fast (<5ms) control-plane endpoints (`policy`, `sticky`, `traces`)
 * so opening `/router` renders real data immediately with zero skeleton delay.
 */
export function prefetchRouterPageData(maxAgeMs = 15_000): Promise<void> {
  if (!canPrefetchNow()) return Promise.resolve();
  const cached = getPageCache('router');
  if (cached && Date.now() - cached.syncedAtMs < maxAgeMs) {
    return Promise.resolve();
  }
  return runDedupedPrefetch('router', async () => {
    const [policy, bindings, traces] = await Promise.all([
      api.getRouterPolicy(),
      api.listStickyBindings(),
      api.listTraces(100),
    ]);
    if (!policy) return;
    const prev = getPageCache('router');
    setPageCache('router', {
      policy,
      bindings: Array.isArray(bindings) ? bindings : [],
      traces: Array.isArray(traces) ? traces : [],
      sessions: prev?.sessions,
      accounts: prev?.accounts,
      syncedAtMs: Date.now(),
    });
  });
}

/**
 * Lightweight background warmup for Developer Tools -> Keys & Proxies (`/cfg`).
 * Takes ~1-3ms against the local daemon and prevents demo-data flash or waiting.
 */
export function prefetchSettingsPageData(maxAgeMs = 15_000): Promise<void> {
  if (!canPrefetchNow()) return Promise.resolve();
  const cached = getPageCache('settings');
  if (cached && Date.now() - cached.syncedAtMs < maxAgeMs) {
    return Promise.resolve();
  }
  return runDedupedPrefetch('settings', async () => {
    const [keys, proxies] = await Promise.all([
      api.listAPIKeys().catch(() => null),
      api.listProxies().catch(() => null),
    ]);
    if (keys === null && proxies === null) return;
    const prev = getPageCache('settings');
    setPageCache('settings', {
      keys: keys ?? prev?.keys ?? [],
      proxies: proxies ?? prev?.proxies ?? [],
      syncedAtMs: Date.now(),
    });
  });
}

/**
 * Lightweight background warmup for Developer Tools -> Workbench (`/exp`).
 * Warms grab queue + experiments + LLM status (<5ms) without triggering heavy upstream sync.
 */
export function prefetchWorkbenchPageData(maxAgeMs = 15_000): Promise<void> {
  if (!canPrefetchNow()) return Promise.resolve();
  const cached = getPageCache('workbench');
  if (cached && Date.now() - cached.syncedAtMs < maxAgeMs) {
    return Promise.resolve();
  }
  return runDedupedPrefetch('workbench', async () => {
    const [grabRes, exps, gwStatus] = await Promise.all([
      api.listGrabTickets(false).catch(() => null),
      api.listExperiments().catch(() => null),
      v11Api.getLLMStatus().catch(() => null),
    ]);
    const prev = getPageCache('workbench');
    setPageCache('workbench', {
      sessions: prev?.sessions ?? [],
      experiments: Array.isArray(exps) ? exps : prev?.experiments ?? [],
      grabTickets: Array.isArray(grabRes?.tickets) ? grabRes.tickets : prev?.grabTickets ?? [],
      accounts: prev?.accounts ?? [],
      hardwareCatalog: prev?.hardwareCatalog ?? [],
      llmStatus: gwStatus ?? prev?.llmStatus ?? null,
      syncedAtMs: Date.now(),
      lastUpstreamSyncAtMs: prev?.lastUpstreamSyncAtMs,
    });
  });
}

export function prefetchSavingsPageData(maxAgeMs = 30_000): Promise<void> {
  if (!canPrefetchNow()) return Promise.resolve();
  const cached = getPageCache('savings');
  if (cached && Date.now() - cached.syncedAtMs < maxAgeMs) {
    return Promise.resolve();
  }
  return runDedupedPrefetch('savings', async () => {
    const stats = await v11Api.getSavingsReceipt();
    if (!stats) return;
    setPageCache('savings', {
      stats,
      syncedAtMs: Date.now(),
    });
  });
}
