import type { ComponentType } from 'react';
import type { AppSection } from '../components/layout/navigation';
import { lazyWithRetry } from '../components/ui/ErrorBoundary';
import {
  prefetchRouterPageData,
  prefetchSavingsPageData,
  prefetchSettingsPageData,
  prefetchWorkbenchPageData,
} from './pageCache';

type ModuleLoader<T extends ComponentType<any>> = () => Promise<{ default: T }>;

function memoizedLoader<T extends ComponentType<any>>(loader: ModuleLoader<T>): ModuleLoader<T> {
  let promise: Promise<{ default: T }> | null = null;
  return () => {
    if (!promise) {
      promise = loader().catch((err) => {
        promise = null;
        throw err;
      });
    }
    return promise;
  };
}

const loadAccountPool = memoizedLoader(() => import('../pages/AccountPoolPage'));
const loadSettings = memoizedLoader(() => import('../pages/SettingsPage'));
const loadWorkbench = memoizedLoader(() => import('../pages/WorkbenchPage'));
const loadAgentRouter = memoizedLoader(() => import('../pages/AgentRouterPage'));
const loadLLMDeploy = memoizedLoader(() => import('../pages/LLMDeployPage'));
const loadMediaStudio = memoizedLoader(() => import('../pages/MediaStudioPage'));
const loadAppStore = memoizedLoader(() => import('../pages/AppStorePage'));
const loadSavings = memoizedLoader(() => import('../pages/SavingsPage'));

export const AccountPoolPage = lazyWithRetry(loadAccountPool);
export const SettingsPage = lazyWithRetry(loadSettings);
export const WorkbenchPage = lazyWithRetry(loadWorkbench);
export const AgentRouterPage = lazyWithRetry(loadAgentRouter);
export const LLMDeployPage = lazyWithRetry(loadLLMDeploy);
export const MediaStudioPage = lazyWithRetry(loadMediaStudio);
export const AppStorePage = lazyWithRetry(loadAppStore);
export const SavingsPage = lazyWithRetry(loadSavings);

const SECTION_CHUNK_LOADERS: Partial<Record<AppSection, () => Promise<unknown>>> = {
  pool: loadAccountPool,
  settings: loadSettings,
  workbench: loadWorkbench,
  router: loadAgentRouter,
  chat: loadLLMDeploy,
  studio: loadMediaStudio,
  apps: loadAppStore,
  savings: loadSavings,
};

/**
 * Preloads the lazy JS chunk (and optionally lightweight SWR page data) for a route section.
 * Safe to invoke repeatedly on hover/focus/accordion expand — all work is deduplicated.
 */
export function preloadRouteSection(section?: AppSection, withData = true): void {
  if (!section) return;
  const loader = SECTION_CHUNK_LOADERS[section];
  if (loader) {
    void loader().catch(() => {});
  }
  if (!withData) return;
  switch (section) {
    case 'router':
      void prefetchRouterPageData();
      break;
    case 'settings':
      void prefetchSettingsPageData();
      break;
    case 'workbench':
      void prefetchWorkbenchPageData();
      break;
    case 'savings':
      void prefetchSavingsPageData();
      break;
    default:
      break;
  }
}

/**
 * Warms all three Developer & Advanced Tools chunks and lightweight data when the user
 * hovers or expands the DevTools sidebar accordion.
 */
export function preloadDevToolsGroup(withData = true): void {
  preloadRouteSection('workbench', withData);
  preloadRouteSection('router', withData);
  preloadRouteSection('settings', withData);
}

let idlePreloadScheduled = false;

/**
 * Quietly preloads secondary route JS chunks during browser idle time after initial paint
 * so clicking any sidebar item (especially Developer Tools) never blocks on `<RouteSkeleton />`.
 */
export function scheduleIdleRoutePreload(): void {
  if (idlePreloadScheduled || typeof window === 'undefined') return;
  idlePreloadScheduled = true;

  // Prioritize Developer Tools first (user-reported latency hotspot), then remaining workspace tabs.
  const orderedSections: AppSection[] = [
    'workbench',
    'router',
    'settings',
    'pool',
    'apps',
    'savings',
    'chat',
    'studio',
  ];

  const runNext = (idx: number) => {
    if (idx >= orderedSections.length) return;
    const step = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        // Retry once visible instead of burning hidden-tab CPU.
        const onVis = () => {
          if (document.visibilityState === 'visible') {
            document.removeEventListener('visibilitychange', onVis);
            runNext(idx);
          }
        };
        document.addEventListener('visibilitychange', onVis);
        return;
      }
      const sec = orderedSections[idx];
      const loader = SECTION_CHUNK_LOADERS[sec];
      if (loader) {
        void loader().catch(() => {});
      }
      // Also warm the ultra-lightweight (~1-3ms) Developer Tools caches once during idle.
      if (sec === 'router') void prefetchRouterPageData();
      if (sec === 'settings') void prefetchSettingsPageData();
      window.setTimeout(() => runNext(idx + 1), 120);
    };

    const ric = (window as Window & {
      requestIdleCallback?: (cb: () => void, opts?: { timeout: number }) => number;
    }).requestIdleCallback;
    if (typeof ric === 'function') {
      ric(step, { timeout: 1500 });
    } else {
      window.setTimeout(step, 180);
    }
  };

  window.setTimeout(() => runNext(0), 700);
}
