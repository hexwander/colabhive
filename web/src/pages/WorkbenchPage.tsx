import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertOctagon,
  Check,
  ChevronDown,
  Clock,
  Copy,
  Cpu,
  ExternalLink,
  Flame,
  FolderOpen,
  Image as ImageIcon,
  Lock,
  NotebookPen,
  Pin,
  Plus,
  RefreshCw,
  RotateCcw,
  ShieldCheck,
  Square,
  Terminal as TerminalIcon,
  Unlock,
  X,
} from 'lucide-react';
import {
  DEFAULT_HARDWARE_CATALOG,
  type Account,
  type Experiment,
  type ExperimentShard,
  type GPUGrabTicket,
  type HardwareSpec,
  type KernelRichOutput,
  type LLMGatewayStatus,
  type RuntimeSession,
  type SessionStreamChunk,
  type WSEvent,
} from '../types';
import { api, formatBytes, useColabHiveEvents } from '../lib/api';
import { isDemoSiteMode } from '../lib/demoSiteAdapter';
import { getPageCache, patchPageCache, setPageCache } from '../lib/pageCache';
import { v11Api, WS_V11_EVENT } from '../lib/apiV11';
import {
  formatHourlyRate,
  formatSessionLifetimeLabel,
  formatTerminationReasonLabel,
  isScarceColabWarmPoolEligible,
} from '../lib/providers';
import { usePolling } from '../lib/usePolling';
import {
  ElapsedClock,
  KeepaliveAgoText,
  WarmPoolCountdownLabel,
} from '../components/terminal/ElapsedClock';
import { getFriendlySessionDisplay, isLLMGatewaySession } from '../lib/sessionLabels';
import {
  buildSmartColabWebUrl,
  canOpenColabWebForSession,
  findSessionAccount,
} from '../lib/colabUrl';
import { useI18n } from '../i18n';
import {
  ActionButton,
  AnimatedNumber,
  CircularQuotaRing,
  EmptyState,
  InsetWell,
  LayeredCard,
  PageHeader,
  SegmentedQuotaBar,
  SegmentedTabs,
  Skeleton,
  StatusPill,
  cn,
  resolveTone,
  type QuotaRingTone,
} from '../components/ui';
import { LiveTerminalConsole } from '../components/terminal/LiveTerminalConsole';
import {
  CodeWaterfallPanel,
  collectRichOutputs,
  type ExecutedCellEntry,
} from '../components/terminal/CodeWaterfallPanel';
import { RemoteFileExplorer } from '../components/terminal/RemoteFileExplorer';
import {
  LaunchShardedModal,
  ProvisionSessionModal,
} from '../components/terminal/WorkbenchModals';
import {
  CollapsibleEmptyExperimentsRow,
  GrabQueueRail,
  SubmitGrabModal,
} from '../components/terminal/GrabQueueRail';
import { GrabTicketDetailView } from '../components/terminal/GrabTicketDetailView';
import { isGrabTicketActive } from '../components/terminal/grabQueueHelpers';
import { setPendingReuseSessionId } from '../lib/reusableSessions';
import {
  DEMO_ACCOUNTS,
  DEMO_EXEC_HISTORY,
  DEMO_EXPERIMENTS,
  DEMO_SESSIONS,
  DEMO_STREAM_CHUNKS,
  formatElapsedSec,
  normalizeUtilPct,
} from '../components/terminal/workbenchMockData';

export interface WorkbenchPageProps {
  experimentId?: string;
  sessionId?: string;
  initialSessions?: RuntimeSession[];
  initialAccounts?: Account[];
  initialExperiments?: Experiment[];
  initialHardwareCatalog?: HardwareSpec[];
  onOpenConnect?: () => void;
  onNavigate?: (path: string) => void;
  onSessionsSynced?: () => void;
}

type CenterViewTab = 'terminal' | 'cells' | 'plots' | 'files';

const WORKBENCH_UPSTREAM_SYNC_COOLDOWN_MS = 60_000;

export function WorkbenchPage({
  experimentId: propExperimentId,
  sessionId: propSessionId,
  initialSessions,
  initialAccounts,
  initialExperiments,
  initialHardwareCatalog,
  onNavigate,
  onSessionsSynced,
}: WorkbenchPageProps = {}) {
  const { locale, t, displayEmail, displaySecret } = useI18n();
  const isZh = locale === 'zh-CN';

  const initialCache = getPageCache('workbench');
  const bootSessions =
    initialCache && initialCache.sessions.length > 0
      ? initialCache.sessions
      : initialSessions && initialSessions.length > 0
        ? initialSessions
        : [];
  const bootExperiments =
    initialCache && initialCache.experiments.length > 0
      ? initialCache.experiments
      : initialExperiments && initialExperiments.length > 0
        ? initialExperiments
        : [];
  const bootAccounts =
    initialCache && initialCache.accounts.length > 0
      ? initialCache.accounts
      : initialAccounts && initialAccounts.length > 0
        ? initialAccounts
        : [];
  const bootHardware =
    initialCache && initialCache.hardwareCatalog.length > 0
      ? initialCache.hardwareCatalog
      : initialHardwareCatalog && initialHardwareCatalog.length > 0
        ? initialHardwareCatalog
        : DEFAULT_HARDWARE_CATALOG;
  const hasWarmBootData = Boolean(
    initialCache || bootSessions.length > 0 || bootExperiments.length > 0,
  );

  // Data state (hydrated immediately from SWR cache / App state for 0ms route switches)
  const [sessions, setSessions] = useState<RuntimeSession[]>(() => bootSessions);
  const [grabTickets, setGrabTickets] = useState<GPUGrabTicket[]>(
    () => initialCache?.grabTickets ?? [],
  );
  const [cancellingGrabId, setCancellingGrabId] = useState<string | null>(null);
  const [unpinningGrabId, setUnpinningGrabId] = useState<string | null>(null);
  const [unpinningAllGrabs, setUnpinningAllGrabs] = useState<boolean>(false);
  const [unlockingFallbackGrabId, setUnlockingFallbackGrabId] = useState<string | null>(null);
  const [unlockingAllFallbackGrabs, setUnlockingAllFallbackGrabs] = useState<boolean>(false);
  const [requeueingGrabId, setRequeueingGrabId] = useState<string | null>(null);
  const [selectedGrabTicketId, setSelectedGrabTicketId] = useState<string | null>(null);
  const [showGrabModal, setShowGrabModal] = useState(false);
  const prevActiveGrabIdsRef = useRef<Set<string>>(
    new Set((initialCache?.grabTickets ?? []).filter(isGrabTicketActive).map((tk) => tk.id)),
  );
  const notifiedReadyGrabIdsRef = useRef<Set<string>>(new Set());
  const [llmStatus, setLlmStatus] = useState<LLMGatewayStatus | null>(
    () => initialCache?.llmStatus ?? null,
  );
  const [experiments, setExperiments] = useState<Experiment[]>(() => bootExperiments);
  const [accounts, setAccounts] = useState<Account[]>(() => bootAccounts);
  const [hardwareCatalog, setHardwareCatalog] = useState<HardwareSpec[]>(() => bootHardware);
  const [streamChunks, setStreamChunks] = useState<SessionStreamChunk[]>([]);
  const [execBySession, setExecBySession] = useState<Record<string, ExecutedCellEntry[]>>({});
  const seededLogsBySessionRef = useRef<Record<string, string>>({});
  const seededShardsRef = useRef<Set<string>>(new Set());

  const ingestSeededLogs = useCallback(
    (nextSessions: RuntimeSession[], nextExps: Experiment[] = []) => {
      const additions: SessionStreamChunk[] = [];
      const replaceSessionIds = new Set<string>();

      for (const exp of nextExps) {
        for (const sh of exp.shards ?? []) {
          const shardKey = `${exp.id}#${sh.shard_id}`;
          if (sh.log_tail && !seededShardsRef.current.has(shardKey)) {
            seededShardsRef.current.add(shardKey);
            additions.push({
              session_id: sh.session_id,
              experiment_id: exp.id,
              shard_index: sh.shard_id,
              stream: 'stdout',
              text: sh.log_tail,
              timestamp: sh.started_at || exp.updated_at,
            });
          }
        }
      }

      for (const s of nextSessions) {
        if (s.status === 'STOPPED' || s.status === 'LOST') continue;
        const lines = Array.isArray(s.recent_logs)
          ? s.recent_logs.filter((line) => typeof line === 'string' && line.length > 0)
          : [];

        if (lines.length > 0) {
          const joined = lines.join('\n');
          const prevJoined = seededLogsBySessionRef.current[s.id];
          if (prevJoined === undefined || prevJoined === '__status__') {
            if (prevJoined === '__status__') {
              replaceSessionIds.add(s.id);
            }
            seededLogsBySessionRef.current[s.id] = joined;
            if (s.adopted_external) {
              additions.push({
                session_id: s.id,
                experiment_id: s.experiment_id,
                shard_index: s.shard_index,
                stream: 'colab',
                text: `\x1b[32m[cloud-sync]\x1b[0m ${
                  isZh
                    ? `已自动同步云端在跑实例 ${s.notebook_name || s.name} (${s.accelerator}) · 实时日志尾部：`
                    : `Synced live Cloud VM ${s.notebook_name || s.name} (${s.accelerator}) · Live log tail:`
                }`,
                timestamp: s.updated_at || s.created_at,
              });
            }
            additions.push({
              session_id: s.id,
              experiment_id: s.experiment_id,
              shard_index: s.shard_index,
              stream: 'stdout',
              text: joined,
              timestamp: s.updated_at || s.created_at,
            });
          } else if (joined !== prevJoined) {
            seededLogsBySessionRef.current[s.id] = joined;
            if (joined.startsWith(prevJoined)) {
              const delta = joined.slice(prevJoined.length).replace(/^\n+/, '');
              if (delta) {
                additions.push({
                  session_id: s.id,
                  experiment_id: s.experiment_id,
                  shard_index: s.shard_index,
                  stream: 'stdout',
                  text: delta,
                  timestamp: s.updated_at || new Date().toISOString(),
                });
              }
            } else {
              replaceSessionIds.add(s.id);
              if (s.adopted_external) {
                additions.push({
                  session_id: s.id,
                  experiment_id: s.experiment_id,
                  shard_index: s.shard_index,
                  stream: 'colab',
                  text: `\x1b[32m[cloud-sync]\x1b[0m ${
                    isZh
                      ? `已同步云端在跑实例 ${s.notebook_name || s.name} (${s.accelerator}) 最新日志尾部：`
                      : `Updated live log tail for Cloud VM ${s.notebook_name || s.name} (${s.accelerator}):`
                  }`,
                  timestamp: s.updated_at || new Date().toISOString(),
                });
              }
              additions.push({
                session_id: s.id,
                experiment_id: s.experiment_id,
                shard_index: s.shard_index,
                stream: 'stdout',
                text: joined,
                timestamp: s.updated_at || new Date().toISOString(),
              });
            }
          }
        } else if (!seededLogsBySessionRef.current[s.id] && s.status_message) {
          seededLogsBySessionRef.current[s.id] = '__status__';
          additions.push({
            session_id: s.id,
            experiment_id: s.experiment_id,
            shard_index: s.shard_index,
            stream: 'colab',
            text: `[session ${s.notebook_name || s.name}] ${s.status_message} (${s.accelerator} · ${s.backend})`,
            timestamp: s.updated_at,
          });
        }
      }

      if (additions.length === 0 && replaceSessionIds.size === 0) return;

      setStreamChunks((prev) => {
        const base =
          replaceSessionIds.size > 0
            ? prev.filter((c) => !replaceSessionIds.has(c.session_id))
            : prev;
        const next = [...base, ...additions];
        return next.length > 800 ? next.slice(next.length - 800) : next;
      });
    },
    [isZh],
  );

  // Loading & preview mode
  const [initialLoading, setInitialLoading] = useState(() => !hasWarmBootData);
  const [isOfflineDemo, setIsOfflineDemo] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const retryTimerRef = useRef<number | null>(null);
  const retryAttemptRef = useRef(0);
  const userSelectedStandaloneRef = useRef(Boolean(propSessionId && !propExperimentId));
  const selectedSessionIdRef = useRef<string | null>(propSessionId || null);
  const [actionBusy, setActionBusy] = useState<string | null>(null);
  const [toastBanner, setToastBanner] = useState<{
    tone: 'emerald' | 'amber' | 'danger';
    text: string;
  } | null>(null);

  // Selection state: focus either an Experiment (+ optional shard) or a Standalone Session
  const [selectedExperimentId, setSelectedExperimentId] = useState<string | null>(() => {
    if (propExperimentId) return propExperimentId;
    const runningExp = bootExperiments.find(
      (e) =>
        (e.running_shards ?? 0) > 0 || e.status === 'RUNNING' || e.status === 'PROVISIONING',
    );
    if (runningExp) return runningExp.id;
    const hasLiveSess = bootSessions.some((s) => s.status !== 'STOPPED' && s.status !== 'LOST');
    if (hasLiveSess) return null;
    return bootExperiments[0]?.id ?? null;
  });
  const [selectedShardFilter, setSelectedShardFilter] = useState<number | 'all'>('all');
  const [selectedSessionId, setSelectedSessionId] = useState<string | null>(() => {
    if (propSessionId) return propSessionId;
    const activeBoot = bootSessions.filter((s) => s.status !== 'STOPPED' && s.status !== 'LOST');
    return activeBoot[0]?.id ?? bootSessions[0]?.id ?? null;
  });
  useEffect(() => {
    selectedSessionIdRef.current = selectedSessionId;
  }, [selectedSessionId]);

  // Workspace tab (one full-width panel at a time)
  const [activeTab, setActiveTab] = useState<CenterViewTab>('terminal');
  const [colabMenuOpen, setColabMenuOpen] = useState(false);
  const [copiedColabUrl, setCopiedColabUrl] = useState(false);

  // Modals
  const [showProvisionModal, setShowProvisionModal] = useState(false);
  const [showShardedModal, setShowShardedModal] = useState(false);

  useEffect(() => {
    if (!colabMenuOpen) return;
    const handlePointer = (e: PointerEvent) => {
      const target = e.target instanceof Element ? e.target : null;
      if (!target?.closest('[data-dismiss-scope="colab-web-menu"]')) {
        setColabMenuOpen(false);
      }
    };
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setColabMenuOpen(false);
    };
    document.addEventListener('pointerdown', handlePointer);
    document.addEventListener('keydown', handleKey);
    return () => {
      document.removeEventListener('pointerdown', handlePointer);
      document.removeEventListener('keydown', handleKey);
    };
  }, [colabMenuOpen]);

  // Elapsed clocks and keepalive tickers live in leaf components (`ElapsedClock.tsx`, P2-8)
  // so the root WorkbenchPage tree never re-renders every second.

  // Extract `/exp/:id` from pathname or `colabhive:navigate` events if not passed as prop
  useEffect(() => {
    if (propExperimentId) {
      if (propExperimentId.startsWith('sess_')) {
        setSelectedExperimentId(null);
        setSelectedSessionId(propExperimentId);
      } else {
        setSelectedExperimentId(propExperimentId);
      }
      return;
    }
    if (typeof window === 'undefined') return;

    const syncFromPath = () => {
      const m = window.location.pathname.match(/^\/exp\/([^/]+)/);
      if (m?.[1]) {
        const target = decodeURIComponent(m[1]);
        if (target.startsWith('sess_')) {
          setSelectedExperimentId(null);
          setSelectedSessionId(target);
        } else {
          setSelectedExperimentId(target);
        }
      }
    };

    syncFromPath();
    window.addEventListener('popstate', syncFromPath);
    window.addEventListener('colabhive:navigate', syncFromPath);
    return () => {
      window.removeEventListener('popstate', syncFromPath);
      window.removeEventListener('colabhive:navigate', syncFromPath);
    };
  }, [propExperimentId]);

  const activateDemoPreview = useCallback(() => {
    setIsOfflineDemo(true);
    setExperiments(DEMO_EXPERIMENTS);
    setSessions(DEMO_SESSIONS);
    setAccounts(DEMO_ACCOUNTS);
    setStreamChunks(DEMO_STREAM_CHUNKS);
    setExecBySession({
      sess_g4_shard0: DEMO_EXEC_HISTORY.map((res, i) => ({
        id: res.executionId,
        code:
          i === 0
            ? '!nvidia-smi --query-gpu=name,memory.used,memory.total,utilization.gpu,temperature.gpu --format=csv'
            : 'import torch\nprint("CUDA Device:", torch.cuda.get_device_name(0))\nprint({"shard": 0, "synced_records": 93, "mmlu_pro_acc": 0.8172})',
        submittedAt: new Date(Date.now() - (2 - i) * 60_000).toISOString(),
        result: res,
      })),
    });
    setSelectedExperimentId((prev) => prev || DEMO_EXPERIMENTS[0].id);
    setSelectedSessionId((prev) => prev || DEMO_SESSIONS[0].id);
  }, []);

  const mountedRef = useRef(true);
  const sessionsSeqRef = useRef(0);
  const grabSeqRef = useRef(0);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // Listen to WS v1.1 LLM gateway updates so Stop routing always knows authoritative llmStatus.session_id
  useEffect(() => {
    const onWsV11 = (e: Event) => {
      const detail = (e as CustomEvent<WSEvent>).detail;
      if (detail?.type === 'llm_gateway_updated' && detail.payload && typeof detail.payload === 'object') {
        setLlmStatus(detail.payload as LLMGatewayStatus);
      }
    };
    window.addEventListener(WS_V11_EVENT, onWsV11);
    return () => window.removeEventListener(WS_V11_EVENT, onWsV11);
  }, []);

  const applySessionsSnapshotIfFresh = useCallback(
    (nextSessions: RuntimeSession[], reqSeq: number, nextExps: Experiment[] = []): boolean => {
      if (!mountedRef.current || reqSeq < sessionsSeqRef.current) {
        return false;
      }
      setSessions(nextSessions);
      const active = nextSessions.filter((s) => s.status !== 'STOPPED' && s.status !== 'LOST');
      ingestSeededLogs(active, nextExps);
      return true;
    },
    [ingestSeededLogs],
  );

  const handleReadyGrabTickets = useCallback(
    (readyTickets: GPUGrabTicket[]) => {
      const freshReady = readyTickets.filter((tk) => !notifiedReadyGrabIdsRef.current.has(tk.id));
      if (freshReady.length === 0) return;
      for (const tk of freshReady) {
        notifiedReadyGrabIdsRef.current.add(tk.id);
      }
      const first = freshReady[0];
      setToastBanner({
        tone: 'emerald',
        text: first.shared_pool
          ? isZh
            ? `后台抢卡成功：${first.name || first.id} 已获取 ${first.assigned_gpu || first.accelerator} 并放入共享热池（任意 Agent 可 0ms 领用）`
            : `Background grab ready: ${first.name || first.id} added ${first.assigned_gpu || first.accelerator} to the shared warm pool for all Agents`
          : isZh
            ? `后台抢卡成功：${first.name || first.id} 已获取 ${first.assigned_gpu || first.accelerator} 实例`
            : `Background grab ready: ${first.name || first.id} acquired ${first.assigned_gpu || first.accelerator}`,
      });
      const readySeq = ++sessionsSeqRef.current;
      void api
        .listSessions()
        .then((sessList) => {
          if (Array.isArray(sessList)) {
            applySessionsSnapshotIfFresh(sessList, readySeq);
            onSessionsSynced?.();
          }
        })
        .catch(() => {});
    },
    [applySessionsSnapshotIfFresh, isZh, onSessionsSynced],
  );

  const fetchGrabTicketsFast = useCallback(async () => {
    if (isOfflineDemo) return;
    const mySeq = ++grabSeqRef.current;
    try {
      const res = await api.listGrabTickets(false);
      if (!mountedRef.current || mySeq !== grabSeqRef.current) return;
      const nextTickets = Array.isArray(res?.tickets) ? res.tickets : [];
      setGrabTickets(nextTickets);
      patchPageCache('workbench', { grabTickets: nextTickets });

      // Detect newly READY tickets that were active (or locally submitted/requeued) so sessions refresh immediately
      const prevActive = prevActiveGrabIdsRef.current;
      const newlyReady = nextTickets.filter(
        (tk) => tk.status === 'READY' && prevActive.has(tk.id),
      );
      prevActiveGrabIdsRef.current = new Set(
        nextTickets.filter(isGrabTicketActive).map((tk) => tk.id),
      );

      if (newlyReady.length > 0) {
        handleReadyGrabTickets(newlyReady);
      }
    } catch {
      // Ignore transient poll errors
    }
  }, [handleReadyGrabTickets, isOfflineDemo]);

  const fetchWorkbenchState = useCallback(
    async (withSync = false) => {
      // Load Grab Queue & fast local SQLite state immediately (<10ms) BEFORE slow upstream Google sync!
      void fetchGrabTicketsFast();
      const fastSeq = ++sessionsSeqRef.current;
      try {
        const [sessList, expList, accList, hwList, gwStatus] = await Promise.all([
          api.listSessions(),
          api.listExperiments(),
          api.listAccounts().catch(() => [] as Account[]),
          api.getHardwareCatalog().catch(() => DEFAULT_HARDWARE_CATALOG),
          v11Api.getLLMStatus().catch(() => null),
        ]);
        if (!mountedRef.current) return;

        const safeSessions = Array.isArray(sessList) ? sessList : [];
        const activeInitialSessions = safeSessions.filter(
          (s) => s.status !== 'STOPPED' && s.status !== 'LOST',
        );
        const safeExps = Array.isArray(expList) ? expList : [];
        const safeAccounts = Array.isArray(accList) ? accList : [];
        const safeHardware =
          Array.isArray(hwList) && hwList.length > 0 ? hwList : DEFAULT_HARDWARE_CATALOG;
        applySessionsSnapshotIfFresh(safeSessions, fastSeq, safeExps);
        setExperiments(safeExps);
        setAccounts(safeAccounts);
        if (gwStatus) {
          setLlmStatus(gwStatus);
        }
        if (Array.isArray(hwList) && hwList.length > 0) {
          setHardwareCatalog(hwList);
        }
        const prevWbCache = getPageCache('workbench');
        setPageCache('workbench', {
          sessions: safeSessions,
          experiments: safeExps,
          grabTickets: prevWbCache?.grabTickets ?? [],
          accounts: safeAccounts,
          hardwareCatalog: safeHardware,
          llmStatus: gwStatus ?? prevWbCache?.llmStatus ?? null,
          syncedAtMs: Date.now(),
          lastUpstreamSyncAtMs: prevWbCache?.lastUpstreamSyncAtMs,
        });
        setIsOfflineDemo(false);
        setLoadError(null);
        retryAttemptRef.current = 0;

        // Smart default selection:
        // 1. Keep user's explicit standalone session selection if it is still live
        // 2. Keep user's existing valid experiment selection if already set
        // 3. Otherwise prefer actively RUNNING sharded experiments
        // 4. Otherwise prefer active live GPU sessions (never auto-focus stale failed/completed historical experiments!)
        // 5. Only fall back to historical experiments when nothing live is running
        const runningExps = safeExps.filter(
          (e) =>
            (e.running_shards ?? 0) > 0 ||
            e.status === 'RUNNING' ||
            e.status === 'PROVISIONING',
        );
        const preferredExp = runningExps[0] ?? null;
        const explicitStandaloneStillLive =
          userSelectedStandaloneRef.current &&
          Boolean(
            selectedSessionIdRef.current &&
              activeInitialSessions.some((s) => s.id === selectedSessionIdRef.current),
          );
        if (userSelectedStandaloneRef.current && !explicitStandaloneStillLive) {
          userSelectedStandaloneRef.current = false;
        }

        setSelectedExperimentId((prevExp) => {
          if (explicitStandaloneStillLive && prevExp === null) {
            return null;
          }
          if (prevExp && safeExps.some((e) => e.id === prevExp)) {
            return prevExp;
          }
          if (preferredExp) {
            return preferredExp.id;
          }
          if (activeInitialSessions.length > 0) {
            return null;
          }
          return safeExps[0]?.id ?? null;
        });

        setSelectedSessionId((prevSess) => {
          if (prevSess && activeInitialSessions.some((s) => s.id === prevSess)) {
            return prevSess;
          }
          if (preferredExp?.shards?.[0]?.session_id) {
            return preferredExp.shards[0].session_id;
          }
          if (activeInitialSessions.length > 0) {
            return activeInitialSessions[0].id;
          }
          return prevSess && safeSessions.some((s) => s.id === prevSess) ? prevSess : null;
        });

        // Kick off slow upstream Google sync asynchronously in background with monotonic snapshot guard!
        // Throttle automatic mount sync to once per 60s so rapid sidebar switching doesn't hammer Google APIs.
        const lastSyncAt = getPageCache('workbench')?.lastUpstreamSyncAtMs ?? 0;
        if (withSync && Date.now() - lastSyncAt >= WORKBENCH_UPSTREAM_SYNC_COOLDOWN_MS) {
          patchPageCache('workbench', { lastUpstreamSyncAtMs: Date.now() });
          const syncSeq = ++sessionsSeqRef.current;
          void api
            .listSessions({ sync: true })
            .then((syncedList) => {
              if (Array.isArray(syncedList)) {
                if (applySessionsSnapshotIfFresh(syncedList, syncSeq)) {
                  patchPageCache('workbench', { sessions: syncedList, syncedAtMs: Date.now() });
                  onSessionsSynced?.();
                }
              }
            })
            .catch(() => {});
        }
      } catch (err) {
        if (!mountedRef.current) return;
        if (isDemoSiteMode()) {
          activateDemoPreview();
        } else {
          setIsOfflineDemo(false);
          setLoadError(
            err instanceof Error && err.message
              ? err.message
              : isZh
                ? '无法连接到 ColabHive 本地服务，请稍后重试'
                : 'Failed to reach ColabHive daemon — retrying automatically',
          );
          if (retryTimerRef.current !== null) {
            window.clearTimeout(retryTimerRef.current);
          }
          const delayMs = Math.min(24_000, 3_000 * Math.pow(2, retryAttemptRef.current));
          retryAttemptRef.current = Math.min(retryAttemptRef.current + 1, 4);
          retryTimerRef.current = window.setTimeout(() => {
            retryTimerRef.current = null;
            void fetchWorkbenchState(false);
          }, delayMs);
        }
      } finally {
        if (mountedRef.current) setInitialLoading(false);
      }
    },
    [activateDemoPreview, applySessionsSnapshotIfFresh, fetchGrabTicketsFast, isZh, onSessionsSynced],
  );

  useEffect(() => {
    void fetchWorkbenchState(true);
    return () => {
      if (retryTimerRef.current !== null) {
        window.clearTimeout(retryTimerRef.current);
        retryTimerRef.current = null;
      }
    };
  }, [fetchWorkbenchState]);

  // Visibility-aware, in-flight guarded 3-second poll for background GPU grab queue (P2-5)
  usePolling(() => fetchGrabTicketsFast(), {
    intervalMs: 3000,
    enabled: !isOfflineDemo,
    visibleOnly: true,
    immediate: false,
    refreshOnVisible: true,
  });

  // Resolve `/exp/:id` when `:id` belongs to a RuntimeSession regardless of ID prefix
  useEffect(() => {
    if (!selectedExperimentId) return;
    const isExp = experiments.some((e) => e.id === selectedExperimentId);
    if (!isExp && sessions.some((s) => s.id === selectedExperimentId)) {
      setSelectedSessionId(selectedExperimentId);
      setSelectedExperimentId(null);
    }
  }, [experiments, sessions, selectedExperimentId]);

  // Real-time WebSocket event subscription
  const handleWSEvent = useCallback(
    (evt: WSEvent) => {
      if (!evt || !evt.type) return;

      if (evt.type === 'session_output' && evt.payload) {
        const chunk = evt.payload as SessionStreamChunk;
        setStreamChunks((prev) => {
          const next = [...prev, chunk];
          return next.length > 800 ? next.slice(next.length - 800) : next;
        });
        return;
      }

      if (evt.type === 'session_updated' && evt.payload) {
        const updated = evt.payload as RuntimeSession;
        sessionsSeqRef.current += 1;
        setSessions((prev) => {
          const idx = prev.findIndex((s) => s.id === updated.id);
          if (idx === -1) return [updated, ...prev];
          const copy = [...prev];
          copy[idx] = updated;
          return copy;
        });
        ingestSeededLogs([updated]);
        return;
      }

      if (evt.type === 'experiment_updated' && evt.payload) {
        const updated = evt.payload as Experiment;
        setExperiments((prev) => {
          const idx = prev.findIndex((e) => e.id === updated.id);
          if (idx === -1) return [updated, ...prev];
          const copy = [...prev];
          copy[idx] = updated;
          return copy;
        });
        return;
      }

      if (evt.type === 'zombie_alert' && evt.payload) {
        const alertData = evt.payload as { session_id?: string; message?: string };
        const target = alertData.session_id || (isZh ? '云端实例' : 'the worker');
        setToastBanner({
          tone: 'danger',
          text:
            alertData.message ||
            (isZh
              ? `检测到 ${target} 上的 Python 进程已卡死无响应，请重启任务或释放显卡，避免空转扣费`
              : `The Python process on ${target} is hung. Restart the task or release the GPU to stop idle billing.`),
        });
      }
    },
    [ingestSeededLogs, isZh],
  );

  const wsState = useColabHiveEvents(handleWSEvent, !isOfflineDemo);

  // Derived active Experiment & active Session
  const activeExperiment = useMemo(
    () => experiments.find((e) => e.id === selectedExperimentId) || null,
    [experiments, selectedExperimentId],
  );

  // Active (non-stopped, non-lost) sessions & standalone kernel sessions
  const liveSessions = useMemo(
    () => sessions.filter((s) => s.status !== 'STOPPED' && s.status !== 'LOST'),
    [sessions],
  );

  const standaloneSessions = useMemo(
    () => liveSessions.filter((s) => !s.experiment_id),
    [liveSessions],
  );

  const displayedKernelSessions = useMemo(
    () => (experiments.length === 0 ? liveSessions : standaloneSessions),
    [experiments.length, liveSessions, standaloneSessions],
  );
  const displayedLLMSessions = useMemo(
    () => displayedKernelSessions.filter(isLLMGatewaySession),
    [displayedKernelSessions],
  );
  const displayedRegularSessions = useMemo(
    () => displayedKernelSessions.filter((s) => !isLLMGatewaySession(s)),
    [displayedKernelSessions],
  );
  const workbenchLockedSessions = useMemo(
    () =>
      displayedRegularSessions.filter(
        (s) =>
          s.lease_state === 'LOCKED' &&
          s.lease_holder?.trim().toLowerCase() === 'workbench-ui',
      ),
    [displayedRegularSessions],
  );
  const [unlockingAllWorkbench, setUnlockingAllWorkbench] = useState(false);

  const activeSession = useMemo<RuntimeSession | null>(() => {
    if (activeExperiment) {
      if (selectedShardFilter !== 'all') {
        const shard = activeExperiment.shards.find((sh) => sh.shard_id === selectedShardFilter);
        if (shard) {
          const found = sessions.find((s) => s.id === shard.session_id);
          if (found) return found;
        }
      }
      // Fallback to first running shard session of the selected experiment
      const firstShard =
        activeExperiment.shards.find((sh) => sh.status === 'RUNNING') ||
        activeExperiment.shards[0];
      if (firstShard) {
        const found = sessions.find((s) => s.id === firstShard.session_id);
        if (found) return found;
      }
    }
    if (selectedSessionId) {
      const match =
        liveSessions.find((s) => s.id === selectedSessionId) ||
        sessions.find((s) => s.id === selectedSessionId);
      if (match) return match;
    }
    return liveSessions[0] || sessions[0] || null;
  }, [activeExperiment, selectedShardFilter, selectedSessionId, liveSessions, sessions]);

  // Filtered stream chunks for current focus
  const visibleStreamChunks = useMemo(() => {
    if (activeExperiment) {
      const shardSessionIds = new Set(activeExperiment.shards.map((s) => s.session_id));
      return streamChunks.filter(
        (c) => c.experiment_id === activeExperiment.id || shardSessionIds.has(c.session_id),
      );
    }
    if (activeSession) {
      return streamChunks.filter((c) => c.session_id === activeSession.id);
    }
    return streamChunks;
  }, [streamChunks, activeExperiment, activeSession]);

  const currentExecEntries = useMemo(() => {
    const sid = activeSession?.id || 'default';
    return execBySession[sid] || [];
  }, [execBySession, activeSession?.id]);

  const pushLocalStreamChunk = useCallback(
    (stream: 'stdout' | 'stderr' | 'colab', text: string, rich?: KernelRichOutput) => {
      const chunk: SessionStreamChunk = {
        session_id: activeSession?.id || 'local',
        experiment_id: activeExperiment?.id,
        shard_index:
          selectedShardFilter !== 'all'
            ? selectedShardFilter
            : activeSession?.shard_index,
        stream,
        text,
        rich_output: rich,
        timestamp: new Date().toISOString(),
      };
      setStreamChunks((prev) => {
        const next = [...prev, chunk];
        return next.length > 800 ? next.slice(next.length - 800) : next;
      });
    },
    [activeSession, activeExperiment, selectedShardFilter],
  );

  const activeSessionAccount = useMemo(
    () => findSessionAccount(activeSession, accounts),
    [activeSession, accounts],
  );
  const colabWebAccess = useMemo(
    () => canOpenColabWebForSession(activeSession, activeSessionAccount),
    [activeSession, activeSessionAccount],
  );

  // Operational Safety Actions
  const resolveSessionColabUrl = async (): Promise<string | null> => {
    if (!activeSession) return null;
    let targetUrl = activeSession.colab_web_url;
    if (!isOfflineDemo) {
      const res = await api.getSessionWebUrl(activeSession.id).catch(() => null);
      if (res?.url) targetUrl = res.url;
    }
    return buildSmartColabWebUrl(targetUrl, activeSession.account_email);
  };

  const handleOpenInColabWeb = async () => {
    if (!activeSession || !colabWebAccess.allowed) return;
    setColabMenuOpen(false);
    setActionBusy('open-web');
    try {
      const targetUrl = await resolveSessionColabUrl();
      window.open(targetUrl || 'https://colab.research.google.com', '_blank', 'noopener,noreferrer');
      setToastBanner({
        tone: 'emerald',
        text: isZh
          ? `已附带 authuser 打开 Colab 网页（需本机浏览器已登录 ${displayEmail(activeSession.account_email)}；若未登录请直接在下方免登录终端/文件区操作）`
          : `Opened Colab with authuser=${displayEmail(activeSession.account_email)} (requires that Google account signed in locally; otherwise use the cookie-free Workbench below)`,
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleCopyColabWebUrl = async () => {
    if (!activeSession || !colabWebAccess.allowed) return;
    setActionBusy('copy-web');
    try {
      const targetUrl = await resolveSessionColabUrl();
      if (targetUrl && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(targetUrl);
        setCopiedColabUrl(true);
        window.setTimeout(() => setCopiedColabUrl(false), 1800);
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已复制 Colab 实例链接（可粘贴到已登录 ${displayEmail(activeSession.account_email)} 的浏览器窗口中打开）`
            : `Copied Colab runtime URL — paste it into a browser profile signed into ${displayEmail(activeSession.account_email)}`,
        });
      } else {
        setToastBanner({
          tone: 'danger',
          text: isZh ? '当前浏览器环境不支持一键复制，请手动打开链接' : 'Clipboard unavailable in this browser context',
        });
      }
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text:
          err instanceof Error && err.message
            ? err.message
            : isZh
              ? '复制 Colab 链接失败，请重试'
              : 'Failed to copy Colab runtime URL',
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleHotRestartWorker = async () => {
    if (!activeSession) return;
    setActionBusy('hot-restart');
    try {
      if (!isOfflineDemo) {
        await api.hotRestartWorker(activeSession.id);
      } else {
        await new Promise((r) => window.setTimeout(r, 380));
      }
      const rawHfBytes = activeSession.resources?.hf_cache_bytes ?? 0;
      const hfSize = rawHfBytes > 0 ? formatBytes(rawHfBytes) : null;
      pushLocalStreamChunk(
        'colab',
        hfSize
          ? `\x1b[33m[hot-restart]\x1b[0m Killed stale worker PID ${activeSession.worker?.pid || '—'} -> Respawned clean worker while keeping /root/.cache/huggingface (${hfSize}) HOT in RAM/NVMe!`
          : `\x1b[33m[hot-restart]\x1b[0m Killed stale worker PID ${activeSession.worker?.pid || '—'} -> Respawned clean worker while preserving local model cache.`,
      );
      setToastBanner({
        tone: 'amber',
        text: hfSize
          ? isZh
            ? `已重启 Python 脚本，${hfSize} 模型权重完整保留，无需重新下载`
            : `Restarted the Python script and kept ${hfSize} of downloaded model weights — nothing to re-download`
          : isZh
            ? '已重启 Python 脚本，本地缓存的模型权重保持不变，无需重新下载'
            : 'Restarted the Python script while keeping local cached model weights intact',
      });
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleStopAndRelease = async (opts?: { force?: boolean }) => {
    const forceDestroy = Boolean(opts?.force);
    const isAuthoritativeLLMTarget = Boolean(
      !(activeExperiment && selectedShardFilter === 'all') &&
        activeSession &&
        llmStatus?.session_id === activeSession.id,
    );
    const isSingleLLM =
      !(activeExperiment && selectedShardFilter === 'all') &&
      (isAuthoritativeLLMTarget || isLLMGatewaySession(activeSession));
    if (isSingleLLM && activeSession && !activeSession.warm_pool_held) {
      const llmDisp = getFriendlySessionDisplay(activeSession, isZh);
      const confirmed = window.confirm(
        isZh
          ? `【防误释放确认】\n\n「${llmDisp.title}」正在为【无审查大模型一键部署】提供本机 /v1 推理接口（供 Cherry Studio、酒馆与 Cursor 调用）。\n\n确认立即停止并释放该 ${activeSession.accelerator} 显卡吗？停止后外部客户端对话会立刻中断。`
          : `[Confirm LLM GPU Release]\n\n"${llmDisp.title}" is actively serving your local /v1 LLM endpoint (Cherry Studio, SillyTavern, Cursor).\n\nStop and release this ${activeSession.accelerator} GPU now? Connected clients will disconnect immediately.`,
      );
      if (!confirmed) return;
    } else if (
      !(activeExperiment && selectedShardFilter === 'all') &&
      activeSession?.adopted_external &&
      !forceDestroy
    ) {
      const confirmed = window.confirm(
        isZh
          ? '该实例是你在外部启动并同步进来的任务，确定要远程停止并释放显卡吗？'
          : 'This runtime was started externally and synced into ColabHive. Are you sure you want to remotely stop it and release the GPU?',
      );
      if (!confirmed) return;
    }

    setActionBusy('stop');
    try {
      if (activeExperiment && selectedShardFilter === 'all') {
        sessionsSeqRef.current += 1;
        if (!isOfflineDemo) {
          await api.teardownExperiment(activeExperiment.id, true);
          await fetchWorkbenchState();
          onSessionsSynced?.();
        } else {
          setExperiments((prev) =>
            prev.map((e) =>
              e.id === activeExperiment.id
                ? {
                    ...e,
                    status: 'CANCELLED',
                    running_shards: 0,
                    aggregate_burn_rate_cu_hr: 0,
                  }
                : e,
            ),
          );
        }
        pushLocalStreamChunk(
          'colab',
          `\x1b[31m[teardown]\x1b[0m Synced JSONL outputs & unassigned all ${activeExperiment.num_shards} shard VMs -> 0.00 CU/hr`,
        );
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已结束实验「${activeExperiment.title}」并释放全部显卡，算力扣费已归零 (0.00 CU/h)`
            : `Stopped ${activeExperiment.title} and released every GPU · billing is now 0.00 CU/h`,
        });
      } else if (activeSession) {
        sessionsSeqRef.current += 1;
        if (!isOfflineDemo) {
          if (isSingleLLM && !forceDestroy && !activeSession.warm_pool_held) {
            // CRITICAL C3 CAVEAT: Route Stop to v11Api.stopLLM() ONLY when authoritative
            // llmStatus.session_id === activeSession.id, and NEVER silently fall through to
            // api.stopSession() if stopLLM() throws an error — surface the error cleanly!
            const gwSt = await v11Api.getLLMStatus();
            if (mountedRef.current) setLlmStatus(gwSt);
            if (gwSt.session_id === activeSession.id) {
              const stoppedGw = await v11Api.stopLLM({
                sessionId: activeSession.id,
                releaseGpu: true,
              });
              if (mountedRef.current) setLlmStatus(stoppedGw);
            } else {
              await api.stopSession(activeSession.id, opts);
            }
          } else {
            await api.stopSession(
              activeSession.id,
              forceDestroy || activeSession.warm_pool_held ? { force: true } : undefined,
            );
          }
          await fetchWorkbenchState();
          onSessionsSynced?.();
          const postStop =
            !forceDestroy && !activeSession.warm_pool_held && isScarceColabWarmPoolEligible(activeSession)
              ? await api.getSession(activeSession.id).catch(() => null)
              : null;
          if (postStop?.warm_pool_held) {
            pushLocalStreamChunk(
              'colab',
              `\x1b[33m[warm-pool]\x1b[0m Parked ${activeSession.accelerator} runtime ${activeSession.endpoint} in Scarce GPU Warm Pool`,
            );
            setToastBanner({
              tone: 'amber',
              text: isZh
                ? `已按热池策略将 ${activeSession.accelerator} 放回热池保活（可随时点「立即毁机停表」彻底停止计费）`
                : `Parked ${activeSession.accelerator} in Warm Pool per policy (click Force Destroy anytime to stop billing)`,
            });
            return;
          }
        } else {
          setSessions((prev) =>
            prev.map((s) =>
              s.id === activeSession.id
                ? {
                    ...s,
                    status: 'STOPPED',
                    burn_rate_cu_hr: 0,
                    warm_pool_held: false,
                    warm_pool_until: undefined,
                  }
                : s,
            ),
          );
        }
        pushLocalStreamChunk(
          'colab',
          `\x1b[31m[unassign]\x1b[0m Released runtime ${activeSession.endpoint} -> Burn rate now 0.00 CU/hr`,
        );
        setToastBanner({
          tone: 'emerald',
          text: forceDestroy
            ? isZh
              ? `已立即毁机停表 ${activeSession.name}，算力扣费已归零 (0.00 CU/h)`
              : `Force destroyed ${activeSession.name} · billing is now 0.00 CU/h`
            : isZh
              ? `已结束 ${activeSession.name} 并释放显卡，算力扣费已归零`
              : `Stopped ${activeSession.name} and released the GPU · billing is now 0.00 CU/h`,
        });
      }
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleReleaseToWarmPool = async () => {
    if (!activeSession) return;
    setActionBusy('warm-park');
    try {
      if (!isOfflineDemo) {
        const updated = await api.releaseSessionToWarmPool(activeSession.id);
        setSessions((prev) =>
          prev.map((s) => (s.id === activeSession.id ? { ...s, ...updated } : s)),
        );
        await fetchWorkbenchState();
        onSessionsSynced?.();
      } else {
        const warmUntil = new Date(Date.now() + 20 * 60_000).toISOString();
        setSessions((prev) =>
          prev.map((s) =>
            s.id === activeSession.id
              ? {
                  ...s,
                  status: 'IDLE',
                  warm_pool_held: true,
                  warm_pool_until: warmUntil,
                }
              : s,
          ),
        );
      }
      pushLocalStreamChunk(
        'colab',
        `\x1b[33m[warm-pool]\x1b[0m Parked ${activeSession.accelerator} runtime ${activeSession.endpoint} in Scarce GPU Warm Pool (weights preserved for 0ms handoff)`,
      );
      setToastBanner({
        tone: 'amber',
        text: isZh
          ? `已将 ${activeSession.accelerator} 放回热池保活：保留已下载模型权重，下次调用 0ms 零等待接力`
          : `Parked ${activeSession.accelerator} in Warm Pool · cached weights preserved for 0ms handoff`,
      });
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleExtendWarmPool = async (target: RuntimeSession, addMin = 30) => {
    if (!target?.id || !target.warm_pool_held) return;
    const busyKey = `warm-extend:${target.id}`;
    setActionBusy(busyKey);
    try {
      let updatedUntil: string | undefined;
      if (!isOfflineDemo) {
        const updated = await api.extendSessionWarmPool(target.id, addMin);
        updatedUntil = updated.warm_pool_until;
        setSessions((prev) =>
          prev.map((s) => (s.id === target.id ? { ...s, ...updated } : s)),
        );
        await fetchWorkbenchState();
        onSessionsSynced?.();
      } else {
        const now = Date.now();
        const curMs = target.warm_pool_until ? Date.parse(target.warm_pool_until) : NaN;
        const baseMs = !Number.isNaN(curMs) && curMs > now ? curMs : now;
        const nextMs = Math.min(now + 360 * 60_000, baseMs + addMin * 60_000);
        updatedUntil = new Date(nextMs).toISOString();
        setSessions((prev) =>
          prev.map((s) =>
            s.id === target.id
              ? {
                  ...s,
                  warm_pool_held: true,
                  warm_pool_until: updatedUntil,
                }
              : s,
          ),
        );
      }
      const remMin = updatedUntil
        ? Math.max(1, Math.ceil((Date.parse(updatedUntil) - Date.now()) / 60_000))
        : addMin;
      const remText =
        remMin >= 60
          ? `${Math.floor(remMin / 60)}h${remMin % 60 > 0 ? ` ${remMin % 60}m` : ''}`
          : `${remMin}m`;
      setToastBanner({
        tone: 'emerald',
        text: isZh
          ? `已为 ${target.name} 热池保活续期 +${addMin} 分钟（当前剩余 ${remText}，上限 6h）`
          : `Extended Warm Pool protection for ${target.name} by +${addMin}m (${remText} left, max 6h)`,
      });
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleAdoptExternalSession = async (target: RuntimeSession, holdWarmMin = 60) => {
    if (!target?.id || !target.adopted_external) return;
    const busyKey = `adopt-managed:${target.id}`;
    setActionBusy(busyKey);
    try {
      let updated: RuntimeSession | undefined;
      if (!isOfflineDemo) {
        updated = await api.adoptSessionToManaged(target.id, holdWarmMin);
        setSessions((prev) =>
          prev.map((s) => (s.id === target.id ? { ...s, ...updated } : s)),
        );
        await fetchWorkbenchState();
        onSessionsSynced?.();
      } else {
        setSessions((prev) =>
          prev.map((s) =>
            s.id === target.id ? { ...s, adopted_external: false } : s,
          ),
        );
      }
      const inWarm = Boolean(updated?.warm_pool_held);
      setToastBanner({
        tone: 'emerald',
        text: isZh
          ? inWarm
            ? `已接管 ${target.name} 并纳入热池保活（+${holdWarmMin}m，支持手动续期与 0ms 接力，关掉浏览器也不会掉卡）`
            : `已将 ${target.name} 转为 ColabHive 托管（已开启防掉线自动保活，当前任务/租约不受影响，关掉浏览器也不会掉卡）`
          : inWarm
            ? `Adopted ${target.name} into ColabHive Warm Pool (+${holdWarmMin}m, extendable & safe to close browser)`
            : `Adopted ${target.name} into ColabHive management (full auto keep-alive active, safe to close browser)`,
      });
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setActionBusy(null);
    }
  };

  const handleUnlockAllWorkbenchSessions = async () => {
    const targets = workbenchLockedSessions;
    if (targets.length === 0 || unlockingAllWorkbench) return;
    setUnlockingAllWorkbench(true);
    try {
      if (isOfflineDemo) {
        const ids = new Set(targets.map((s) => s.id));
        setSessions((prev) =>
          prev.map((s) =>
            ids.has(s.id)
              ? {
                  ...s,
                  lease_id: undefined,
                  lease_holder: undefined,
                  lease_task: undefined,
                  lease_state: s.warm_pool_held ? 'WARM_AVAILABLE' : 'FREE',
                }
              : s,
          ),
        );
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已将 ${targets.length} 张工作台锁定卡释放给所有 Agent 共享使用`
            : `Opened ${targets.length} workbench-locked GPU(s) to all Agents`,
        });
        return;
      }

      const settled = await Promise.allSettled(
        targets.map((s) => api.unlockSessionLease(s.id)),
      );
      const updatedById = new Map<string, RuntimeSession>();
      let handedCount = 0;
      let sharedCount = 0;
      let failedCount = 0;
      for (const res of settled) {
        if (res.status === 'fulfilled' && res.value) {
          const u = res.value;
          updatedById.set(u.id, u);
          if (u.lease_holder && u.lease_holder.toLowerCase() !== 'workbench-ui') {
            handedCount += 1;
          } else {
            sharedCount += 1;
          }
        } else {
          failedCount += 1;
        }
      }
      if (updatedById.size > 0) {
        setSessions((prev) =>
          prev.map((s) => (updatedById.has(s.id) ? { ...s, ...updatedById.get(s.id)! } : s)),
        );
      }
      void fetchGrabTicketsFast();
      onSessionsSynced?.();

      if (failedCount > 0 && updatedById.size === 0) {
        setToastBanner({
          tone: 'danger',
          text: isZh ? '批量释放失败，请稍后重试' : 'Failed to unlock workbench GPUs',
        });
      } else if (handedCount > 0 && sharedCount > 0) {
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已释放 ${updatedById.size} 张卡：${handedCount} 张已 0ms 移交给排队中的 Agent，${sharedCount} 张留在公共热池供所有 Agent 领用`
            : `Released ${updatedById.size} GPUs: ${handedCount} handed off to queued Agents, ${sharedCount} open in shared warm pool`,
        });
      } else if (handedCount > 0) {
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已解锁并 0ms 移交 ${handedCount} 张卡给排队中的 Agent`
            : `Unlocked and handed off ${handedCount} GPU(s) in 0ms to queued Agents`,
        });
      } else {
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已将 ${sharedCount} 张工作台锁定卡释放给所有 Agent（保留热池保活，任意 Agent 可 0ms 直接领用）`
            : `Opened ${sharedCount} GPU(s) to all Agents (warm-held for 0ms claim)`,
        });
      }
    } finally {
      setUnlockingAllWorkbench(false);
    }
  };

  // Telemetry metrics from `/api/colab/resources` — aggregates ALL assigned GPUs for multi-GPU SSH sessions (P2-9)
  const sessionGpus = activeSession?.resources?.gpus ?? [];
  const primaryGpu = sessionGpus[0];
  const gpuCountTelemetry = sessionGpus.length;
  const vramUsedBytes =
    gpuCountTelemetry > 1
      ? sessionGpus.reduce((sum, g) => sum + (g.memory_used_bytes ?? 0), 0)
      : primaryGpu?.memory_used_bytes ?? 0;
  const vramTotalBytes =
    gpuCountTelemetry > 1
      ? sessionGpus.reduce((sum, g) => sum + (g.memory_total_bytes ?? 0), 0)
      : primaryGpu?.memory_total_bytes ||
        (hardwareCatalog.find((h) => h.accelerator === activeSession?.accelerator)?.vram_gb || 0) *
          1024 ** 3;
  const vramPct =
    vramTotalBytes > 0 ? Math.min(100, Math.round((vramUsedBytes / vramTotalBytes) * 100)) : 0;
  const smPct =
    gpuCountTelemetry > 1
      ? Math.round(
          sessionGpus.reduce((sum, g) => sum + normalizeUtilPct(g.gpu_utilization), 0) /
            gpuCountTelemetry,
        )
      : normalizeUtilPct(primaryGpu?.gpu_utilization);
  const validTemps = sessionGpus
    .map((g) => g.temperature_c)
    .filter((t): t is number => typeof t === 'number' && t > 0);
  const gpuTempC: number | null = validTemps.length > 0 ? Math.max(...validTemps) : null;
  const gpuPowerW =
    gpuCountTelemetry > 1
      ? sessionGpus.reduce((sum, g) => sum + (g.power_watts ?? 0), 0) || undefined
      : primaryGpu?.power_watts;
  const vramUsedGb = vramUsedBytes / 1024 ** 3;
  const vramTotalGb = vramTotalBytes / 1024 ** 3;

  const ramUsedBytes = activeSession?.resources?.memory_used_bytes ?? 0;
  const ramTotalBytes = activeSession?.resources?.memory_total_bytes ?? 0;
  const ramPct =
    ramTotalBytes > 0 ? Math.min(100, Math.round((ramUsedBytes / ramTotalBytes) * 100)) : 0;
  const ramUsedGb = ramUsedBytes / 1024 ** 3;
  const ramTotalGb = ramTotalBytes / 1024 ** 3;

  const diskUsedBytes = activeSession?.resources?.disk_used_bytes ?? 0;
  const diskTotalBytes = activeSession?.resources?.disk_total_bytes ?? 0;
  const diskFreeBytes =
    activeSession?.resources?.disk_free_bytes ??
    Math.max(0, diskTotalBytes - diskUsedBytes);
  const cpuCores = activeSession?.resources?.cpu_cores ?? 0;
  const cpuLoad1m = activeSession?.resources?.load_avg_1m ?? 0;
  const isSSHSession = activeSession?.provider === 'ssh';
  const hfCacheBytes = activeSession?.resources?.hf_cache_bytes ?? 0;

  const zombieDetected =
    Boolean(activeSession?.worker?.zombie_detected) ||
    activeSession?.status === 'ZOMBIE_ALERT' ||
    activeSession?.worker?.proc_state === 'Z';

  const activeGrabTickets = useMemo(
    () => grabTickets.filter(isGrabTicketActive),
    [grabTickets],
  );

  const selectedGrabTicket = useMemo(
    () =>
      selectedGrabTicketId
        ? grabTickets.find((tk) => tk.id === selectedGrabTicketId) ?? null
        : null,
    [grabTickets, selectedGrabTicketId],
  );

  // If no live session/experiment is open but an active grab ticket exists, focus it automatically
  useEffect(() => {
    if (
      !selectedGrabTicketId &&
      liveSessions.length === 0 &&
      experiments.length === 0 &&
      activeGrabTickets.length > 0
    ) {
      setSelectedGrabTicketId(activeGrabTickets[0].id);
    }
  }, [selectedGrabTicketId, liveSessions.length, experiments.length, activeGrabTickets]);

  const handleCancelGrabTicket = useCallback(
    async (ticketId: string) => {
      setCancellingGrabId(ticketId);
      try {
        if (isOfflineDemo) {
          const nowIso = new Date().toISOString();
          setGrabTickets((prev) =>
            prev.map((item) =>
              item.id === ticketId
                ? {
                    ...item,
                    status: 'CANCELLED',
                    status_message: 'Cancelled by caller (0 CU burned)',
                    next_probe_at: undefined,
                    next_probe_in_sec: 0,
                    updated_at: nowIso,
                    completed_at: nowIso,
                  }
                : item,
            ),
          );
        } else {
          const res = await api.cancelGrabTicket(ticketId);
          // AGY-04: Bump grabSeqRef on cancel mutation so any older in-flight 3s poll cannot resurrect the ticket
          grabSeqRef.current += 1;
          prevActiveGrabIdsRef.current.delete(ticketId);
          const returnedTicket = res?.ticket;
          setGrabTickets((prev) =>
            prev.map((item) =>
              item.id === ticketId
                ? (returnedTicket ?? {
                    ...item,
                    status: 'CANCELLED',
                    status_message: 'Cancelled by caller (0 CU burned)',
                    next_probe_at: undefined,
                    next_probe_in_sec: 0,
                  })
                : item,
            ),
          );
          if (returnedTicket?.status === 'READY') {
            handleReadyGrabTickets([returnedTicket]);
            setToastBanner({
              tone: 'amber',
              text: isZh
                ? '取消前已成功分配到 GPU 并上线运行；如不再需要，请在左侧列表手动释放显卡'
                : 'GPU was already allocated right before cancel and is now running — release it manually if no longer needed',
            });
            return;
          }
        }
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? '已取消后台抢卡排队（全程 0 CU 消耗）'
            : 'Cancelled background grab ticket (0 CU burned)',
        });
      } catch (err) {
        setToastBanner({
          tone: 'danger',
          text:
            err instanceof Error && err.message
              ? err.message
              : isZh
                ? '取消抢卡队列失败，请稍后重试'
                : 'Failed to cancel grab ticket',
        });
      } finally {
        setCancellingGrabId(null);
      }
    },
    [isOfflineDemo, isZh],
  );

  const handleUnpinGrabTicket = useCallback(
    async (ticketId: string) => {
      setUnpinningGrabId(ticketId);
      try {
        if (isOfflineDemo) {
          setGrabTickets((prev) =>
            prev.map((item) =>
              item.id === ticketId
                ? { ...item, preferred_account: item.preferred_account || item.account_selector, account_selector: undefined, strict_account: false }
                : item,
            ),
          );
        } else {
          const res = await api.unpinGrabTicket(ticketId);
          grabSeqRef.current += 1;
          setGrabTickets((prev) =>
            prev.map((item) => (item.id === ticketId && res?.ticket ? res.ticket : item)),
          );
        }
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? '已解除单号锁定，现已切为全池扫卡（保留原排队单号）'
            : 'Unpinned ticket — now sweeping all eligible accounts in-place',
        });
      } catch (err) {
        setToastBanner({
          tone: 'danger',
          text:
            err instanceof Error && err.message
              ? err.message
              : isZh
                ? '解除锁号失败，请稍后重试'
                : 'Failed to unpin grab ticket',
        });
      } finally {
        setUnpinningGrabId(null);
      }
    },
    [isOfflineDemo, isZh],
  );

  const handleUnpinAllGrabTickets = useCallback(async () => {
    setUnpinningAllGrabs(true);
    try {
      if (isOfflineDemo) {
        setGrabTickets((prev) =>
          prev.map((item) =>
            item.provider !== 'ssh' && item.account_selector
              ? { ...item, preferred_account: item.preferred_account || item.account_selector, account_selector: undefined, strict_account: false }
              : item,
          ),
        );
      } else {
        const res = await api.unpinAllGrabTickets();
        grabSeqRef.current += 1;
        const byId = new Map((res?.tickets || []).map((t) => [t.id, t]));
        if (byId.size > 0) {
          setGrabTickets((prev) => prev.map((item) => byId.get(item.id) ?? item));
        }
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已将 ${res?.unpinned_count ?? byId.size} 张锁死单号的排队单切为全池扫卡（保留所有 ticket_id）`
            : `Unpinned ${res?.unpinned_count ?? byId.size} ticket(s) to full-pool sweep`,
        });
      }
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text:
          err instanceof Error && err.message
            ? err.message
            : isZh
              ? '批量解除锁号失败，请稍后重试'
              : 'Failed to unpin grab tickets',
      });
    } finally {
      setUnpinningAllGrabs(false);
    }
  }, [isOfflineDemo, isZh]);

  const handleEnableFallbackGrabTicket = useCallback(
    async (ticketId: string) => {
      setUnlockingFallbackGrabId(ticketId);
      try {
        if (isOfflineDemo) {
          setGrabTickets((prev) =>
            prev.map((item) =>
              item.id === ticketId
                ? { ...item, strict_gpu: false, auto_fallback: true, min_vram_gb: 40 }
                : item,
            ),
          );
        } else {
          const res = await api.enableGrabTicketFallback(ticketId);
          grabSeqRef.current += 1;
          setGrabTickets((prev) =>
            prev.map((item) => (item.id === ticketId && res?.ticket ? res.ticket : item)),
          );
        }
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? '已开启大显存互降级（G4/H100 ↔ A100 ≥40GB，绝不降到 L4/T4，保留原排队单号）'
            : 'Large-VRAM fallback enabled (G4/H100 ↔ A100 ≥40GB, never drops to L4/T4)',
        });
      } catch (err) {
        setToastBanner({
          tone: 'danger',
          text:
            err instanceof Error && err.message
              ? err.message
              : isZh
                ? '开启大显存互降级失败，请稍后重试'
                : 'Failed to enable large-VRAM fallback',
        });
      } finally {
        setUnlockingFallbackGrabId(null);
      }
    },
    [isOfflineDemo, isZh],
  );

  const handleEnableFallbackAllGrabTickets = useCallback(async () => {
    setUnlockingAllFallbackGrabs(true);
    try {
      if (isOfflineDemo) {
        setGrabTickets((prev) =>
          prev.map((item) =>
            item.provider !== 'ssh' &&
            (item.accelerator === 'G4' || item.accelerator === 'H100' || item.accelerator === 'A100')
              ? { ...item, strict_gpu: false, auto_fallback: true, min_vram_gb: 40 }
              : item,
          ),
        );
      } else {
        const res = await api.enableAllGrabTicketsFallback();
        grabSeqRef.current += 1;
        const byId = new Map((res?.tickets || []).map((t) => [t.id, t]));
        if (byId.size > 0) {
          setGrabTickets((prev) => prev.map((item) => byId.get(item.id) ?? item));
        }
        setToastBanner({
          tone: 'emerald',
          text: isZh
            ? `已为 ${res?.unlocked_count ?? byId.size} 张锁死大卡开启互降级（G4/H100 ↔ A100 ≥40GB，不降 L4/T4）`
            : `Enabled ≥40GB flagship fallback on ${res?.unlocked_count ?? byId.size} ticket(s)`,
        });
      }
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text:
          err instanceof Error && err.message
            ? err.message
            : isZh
              ? '批量开启大显存互降级失败，请稍后重试'
              : 'Failed to enable large-VRAM fallback on tickets',
      });
    } finally {
      setUnlockingAllFallbackGrabs(false);
    }
  }, [isOfflineDemo, isZh]);

  const handleRequeueGrabTicket = useCallback(
    async (tk: GPUGrabTicket) => {
      setRequeueingGrabId(tk.id);
      try {
        if (isOfflineDemo) {
          const now = new Date();
          const cloned: GPUGrabTicket = {
            ...tk,
            id: `grab_${Date.now().toString(36)}`,
            status: 'QUEUED',
            status_message: `Queued for polite single-flight ${tk.accelerator} acquisition (up to ${tk.max_wait_min}m)`,
            last_error: undefined,
            attempts: 0,
            queue_position: 1,
            session_id: undefined,
            assigned_gpu: undefined,
            completed_at: undefined,
            next_probe_at: new Date(now.getTime() + 15_000).toISOString(),
            next_probe_in_sec: 15,
            created_at: now.toISOString(),
            updated_at: now.toISOString(),
            expires_at: new Date(now.getTime() + (tk.max_wait_min || 30) * 60_000).toISOString(),
          };
          setGrabTickets((prev) => [cloned, ...prev]);
          setSelectedGrabTicketId(cloned.id);
          return;
        }
        const res = await api.submitGrabTicket({
          accelerator: tk.accelerator,
          name: tk.name,
          max_wait_min: tk.max_wait_min,
          hold_warm_min: tk.hold_warm_min,
          high_mem: tk.high_mem,
          min_vram_gb: tk.min_vram_gb,
          strict_gpu: tk.strict_gpu,
          auto_fallback: tk.auto_fallback,
          provider: tk.provider,
          allow_external_fallback: tk.allow_external_fallback,
          max_price_usd_hr: tk.max_price_usd_hr,
          strategy: tk.strategy,
          account_selector: tk.account_selector,
          preferred_account: tk.preferred_account,
          strict_account: tk.strict_account,
          priority: tk.priority,
          caller_group: tk.caller_group || 'workbench-ui',
          lease_holder: tk.shared_pool ? undefined : tk.lease_holder,
          lease_task: tk.lease_task,
          shared_pool: tk.shared_pool,
          caller_name: 'workbench-ui',
        });
        if (res?.ticket) {
          // AGY-04: Invalidate older in-flight polls & seed prevActiveGrabIdsRef for fast <3s READY detection
          grabSeqRef.current += 1;
          if (isGrabTicketActive(res.ticket)) {
            prevActiveGrabIdsRef.current.add(res.ticket.id);
          }
          setGrabTickets((prev) => [
            res.ticket,
            ...prev.filter((item) => item.id !== res.ticket.id),
          ]);
          setSelectedGrabTicketId(res.ticket.id);
          if (res.ticket.status === 'READY') {
            handleReadyGrabTickets([res.ticket]);
          } else {
            setToastBanner({
              tone: 'emerald',
              text: res.deduplicated
                ? isZh
                  ? `已复用相同配置的进行中排队任务 (${res.ticket.accelerator})`
                  : `Reused active matching grab ticket (${res.ticket.accelerator})`
                : isZh
                  ? `已重新加入 ${res.ticket.accelerator} 后台抢卡队列（排队 0 CU 消耗）`
                  : `Requeued ${res.ticket.accelerator} background grab (0 CU while waiting)`,
            });
          }
        }
      } catch (err) {
        setToastBanner({
          tone: 'danger',
          text:
            err instanceof Error && err.message
              ? err.message
              : isZh
                ? '重新加入排队失败，请重试'
                : 'Failed to requeue grab ticket',
        });
      } finally {
        setRequeueingGrabId(null);
      }
    },
    [handleReadyGrabTickets, isOfflineDemo, isZh],
  );

  const handleJumpToSessionFromGrab = useCallback(
    (sessionId: string) => {
      setSelectedGrabTicketId(null);
      userSelectedStandaloneRef.current = true;
      // AGY-07: Synchronously update selectedSessionIdRef before any fast fetch resolves
      selectedSessionIdRef.current = sessionId;
      setSelectedExperimentId(null);
      setSelectedShardFilter('all');
      setSelectedSessionId(sessionId);
      if (!sessions.some((s) => s.id === sessionId)) {
        void fetchWorkbenchState(false);
      }
    },
    [fetchWorkbenchState, sessions],
  );

  const emptyWorkspace =
    !initialLoading &&
    experiments.length === 0 &&
    liveSessions.length === 0 &&
    activeGrabTickets.length === 0 &&
    !selectedGrabTicket;
  const showSkeleton = initialLoading && experiments.length === 0 && sessions.length === 0;

  // Cloud assignment sync feedback for the header control
  const [syncingCloud, setSyncingCloud] = useState(false);

  const handleSyncCloudSessions = async () => {
    setSyncingCloud(true);
    try {
      if (!isOfflineDemo) {
        const res = await api.syncRemoteSessions();
        const syncedSessions = Array.isArray(res?.sessions) ? res.sessions : [];
        if (syncedSessions.length > 0) {
          ingestSeededLogs(syncedSessions);
        }
        await fetchWorkbenchState(false);
        onSessionsSynced?.();

        const liveSynced = syncedSessions.filter(
          (s) => s.status !== 'STOPPED' && s.status !== 'LOST',
        );
        if (liveSynced.length > 0 && !selectedExperimentId && !selectedSessionId) {
          setSelectedSessionId(liveSynced[0].id);
        }

        const adoptedCount = res?.adopted_count ?? 0;
        const activeCount = res?.active_count ?? liveSynced.length;
        if (adoptedCount > 0) {
          setToastBanner({
            tone: 'emerald',
            text: isZh
              ? `已同步云端实例：新纳管 ${adoptedCount} 台外部在跑实例（当前共 ${activeCount} 台在线）`
              : `Synced Cloud VMs: adopted ${adoptedCount} external running runtime(s) (${activeCount} active total)`,
          });
        } else if (activeCount > 0) {
          setToastBanner({
            tone: 'emerald',
            text: isZh
              ? `云端实例同步完成：当前共 ${activeCount} 台云端实例在线，显存与日志已刷新`
              : `Cloud VMs synced: ${activeCount} active runtime(s) up to date`,
          });
        } else {
          setToastBanner({
            tone: 'amber',
            text: isZh
              ? '已完成云端扫描：各已接入账号下当前暂无正在运行的 Colab 实例'
              : 'Cloud scan complete: no active Colab runtimes found across pooled accounts',
          });
        }
      } else {
        await new Promise((r) => window.setTimeout(r, 320));
        setToastBanner({
          tone: 'amber',
          text: isZh
            ? '当前处于演示模式，连接本地 ColabHive 服务后即可同步真实 Google Colab 云端实例'
            : 'Running in preview mode — connect the local service to sync live Google Colab VMs',
        });
      }
    } catch (err) {
      setToastBanner({
        tone: 'danger',
        text: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setSyncingCloud(false);
    }
  };

  // Workspace header derivations
  const viewingAllShards = Boolean(activeExperiment) && selectedShardFilter === 'all';
  const activeSessionDisplay = useMemo(
    () => getFriendlySessionDisplay(activeSession, isZh),
    [activeSession, isZh],
  );
  const workspaceTitle =
    activeExperiment && selectedShardFilter === 'all'
      ? activeExperiment.title
      : activeSessionDisplay.isLLM
        ? activeSessionDisplay.prefixedTitle
        : activeSession?.name || 'Colab Runtime';
  const acceleratorLabel = activeSession?.accelerator || activeExperiment?.accelerator || 'G4';
  const hardwareLabel =
    activeExperiment && selectedShardFilter === 'all'
      ? `${activeExperiment.num_shards}× ${activeExperiment.accelerator}`
      : `${acceleratorLabel}${
          activeSession?.shape === 'HIGH_RAM' ? (isZh ? ' · 大内存' : ' · High-RAM') : ''
        }`;
  // Numeric so the telemetry numerals can glide between samples
  const burnRateNum = viewingAllShards
    ? (activeExperiment?.aggregate_burn_rate_cu_hr ?? 0)
    : (activeSession?.burn_rate_cu_hr ?? 0);
  const spentCuNum = viewingAllShards
    ? (activeExperiment?.cu_burned_so_far ?? 0)
    : (activeSession?.accumulated_cu ?? 0);
  // Shimmer and live meters only while the GPU is genuinely allocated
  const isSessionLive =
    activeSession != null &&
    activeSession.status !== 'STOPPED' &&
    activeSession.status !== 'LOST' &&
    activeSession.status !== 'ERROR';
  const gpuShortName =
    primaryGpu?.name
      ?.replace(/^NVIDIA\s+/i, '')
      .replace(/\s+Server Edition$/i, '')
      .trim() ||
    activeSession?.accelerator ||
    'GPU';
  const workerPid = activeSession?.worker?.pid;
  const runningShardCount = activeExperiment
    ? activeExperiment.shards.filter((sh) => sh.status === 'RUNNING').length
    : 0;

  // CU meter: share of the estimated total for a parallel run, otherwise the
  // live burn rate against the fastest GPU tier in the catalog.
  const estimatedTotalCu = viewingAllShards ? (activeExperiment?.estimated_total_cu ?? 0) : 0;
  const maxTierBurnRate = Math.max(
    1,
    ...hardwareCatalog.map((h) => h.default_burn_rate_cu_hr || 0),
  );
  const burnRateCeiling =
    maxTierBurnRate * (viewingAllShards ? Math.max(1, activeExperiment?.num_shards ?? 1) : 1);
  const burnMeterPct = Math.max(
    0,
    Math.min(
      100,
      Math.round(
        estimatedTotalCu > 0
          ? (spentCuNum / estimatedTotalCu) * 100
          : (burnRateNum / burnRateCeiling) * 100,
      ),
    ),
  );
  const burnMeterLabel =
    estimatedTotalCu > 0
      ? isZh
        ? '已用算力占预计总消耗的比例'
        : 'Share of the estimated total CU'
      : isZh
        ? '当前每小时消耗速度'
        : 'Current hourly burn rate';

  const hotRestartTitle = isZh
    ? '只重启 Python 脚本，保留云端已下载的几十 GB 模型权重！'
    : 'Restarts only the Python script while keeping tens of GBs of downloaded model weights!';
  const stopReleaseTitle = isZh
    ? '立即停止任务并归还云端显卡，算力扣费马上归零'
    : 'Stop immediately and release the GPU so CU billing drops to zero';

  const richOutputCount = useMemo(
    () =>
      collectRichOutputs(activeExperiment?.artifacts, activeSession?.cells, currentExecEntries)
        .length,
    [activeExperiment?.artifacts, activeSession?.cells, currentExecEntries],
  );

  // Shared panel wiring
  const handleSelectShardFilter = (sh: number | 'all') => {
    setSelectedShardFilter(sh);
    if (sh !== 'all' && activeExperiment) {
      const target = activeExperiment.shards.find((x) => x.shard_id === sh);
      if (target) setSelectedSessionId(target.session_id);
    }
  };

  const appendExecEntry = (entry: ExecutedCellEntry) => {
    const sid = activeSession?.id || 'default';
    setExecBySession((prev) => ({
      ...prev,
      [sid]: [...(prev[sid] || []), entry],
    }));
  };

  const updateExecEntry = (id: string, patch: Partial<ExecutedCellEntry>) => {
    const sid = activeSession?.id || 'default';
    setExecBySession((prev) => ({
      ...prev,
      [sid]: (prev[sid] || []).map((e) => (e.id === id ? { ...e, ...patch } : e)),
    }));
  };

  const metaItems: React.ReactNode[] = [
    <span key="acct" className="text-fg">
      {displayEmail(activeSession?.account_email)}
    </span>,
    <span key="elapsed">
      {isZh ? '已运行 ' : 'Elapsed '}
      <ElapsedClock
        createdAt={activeSession?.created_at}
        uptimeSec={activeSession?.uptime_sec ?? 0}
        stopped={!activeSession || activeSession.status === 'STOPPED' || activeSession.status === 'LOST'}
      />
    </span>,
    <span key="burn">
      {isZh ? '每小时消耗 ' : 'Burn '}
      <AnimatedNumber value={burnRateNum} decimals={2} /> CU{isZh ? '（本次已用 ' : '/h ('}
      <AnimatedNumber value={spentCuNum} decimals={2} /> CU{isZh ? '）' : ' total)'}
    </span>,
  ];
  if (activeSession?.sticky_key) {
    metaItems.push(
      <span
        key="sticky"
        className="inline-flex items-center gap-1"
        title={isZh ? '固定环境标识：同一 AI 助手会一直复用这个实例' : 'Pinned environment key'}
      >
        <Pin className="w-3 h-3 shrink-0" />
        {displaySecret(activeSession.sticky_key)}
      </span>,
    );
  }
  if (activeSession?.endpoint) {
    metaItems.push(
      <span
        key="endpoint"
        className="text-fg-muted"
        title={isZh ? '云端实例地址' : 'Runtime endpoint'}
      >
        {displaySecret(activeSession.endpoint)}
      </span>,
    );
  }

  return (
    <div className="space-y-6 ch-reveal">
      <PageHeader
        title={t('exp.title')}
        subtitle={
          isZh
            ? '实时查看云端显卡负载与温度、追踪代码输出日志，随时保留模型权重一键重启任务'
            : 'Monitor live GPU VRAM and temperature, stream console logs, and hot-restart scripts while keeping cached models.'
        }
        badge={
          <StatusPill
            size="sm"
            dot
            pulse={wsState.connected && !isOfflineDemo}
            mono
            tone={isOfflineDemo ? 'amber' : wsState.connected ? 'emerald' : 'neutral'}
          >
            {isOfflineDemo
              ? isZh
                ? '演示快照'
                : 'Preview Snapshot'
              : wsState.connected
                ? `${isZh ? '实时' : 'Live'} · ${wsState.latencyMs ?? 12}ms`
                : isZh
                  ? '已同步'
                  : 'Synced'}
          </StatusPill>
        }
        actions={
          <>
            <ActionButton
              variant="secondary"
              size="md"
              icon={<RefreshCw className={cn(syncingCloud && 'animate-spin')} />}
              loading={syncingCloud}
              disabled={syncingCloud}
              title={
                isZh
                  ? '扫描所有已接入账号下正在运行的 Colab 云端实例，自动纳管显存、温度、文件与实时日志'
                  : 'Scan pooled accounts for live Colab runtimes and sync VRAM, temperature, files & logs'
              }
              onClick={() => void handleSyncCloudSessions()}
            >
              {isZh ? '同步云端实例' : 'Sync Cloud VMs'}
            </ActionButton>
            <ActionButton
              variant="secondary"
              size="md"
              icon={<Cpu />}
              title={
                isZh
                  ? '从算力池自动挑选账号，分配一台云端显卡'
                  : 'Allocate one cloud GPU from your account pool'
              }
              onClick={() => setShowProvisionModal(true)}
            >
              {isZh ? '启动新 GPU 实例' : 'New GPU Session'}
            </ActionButton>
            <ActionButton
              variant="primary"
              size="md"
              icon={<Plus />}
              title={
                isZh
                  ? '把任务自动拆到多张云端显卡同时运行，等待时间成倍缩短'
                  : 'Split one job across several cloud GPUs to finish much sooner'
              }
              onClick={() => setShowShardedModal(true)}
            >
              {isZh ? '多卡并行跑实验' : 'Run Parallel Shards'}
            </ActionButton>
          </>
        }
      />

      {/* Live daemon connection error banner (production — never masks errors with fake demo data) */}
      {loadError && !isOfflineDemo && (
        <div
          data-tone="coral"
          role="alert"
          className="flex items-center justify-between gap-3 rounded-xl border px-4 py-2.5 text-[12.5px]"
          style={{
            backgroundColor: 'var(--coral-soft)',
            borderColor: 'var(--coral-border)',
            color: 'var(--coral-text)',
          }}
        >
          <span className="min-w-0 break-words">
            {isZh ? `无法获取实时工作台数据：${loadError}` : `Workbench sync failed: ${loadError}`}
          </span>
          <ActionButton
            variant="secondary"
            size="sm"
            onClick={() => void fetchWorkbenchState(false)}
          >
            {isZh ? '立即重试' : 'Retry'}
          </ActionButton>
        </div>
      )}

      {/* Dismissible feedback banner */}
      {toastBanner && (
        <div
          data-tone={resolveTone(toastBanner.tone)}
          role="status"
          className="flex items-center justify-between gap-3 rounded-xl border px-4 py-2.5 text-[12.5px]"
          style={{
            backgroundColor: 'var(--tone-soft)',
            borderColor: 'var(--tone-border)',
            color: 'var(--tone-fg)',
          }}
        >
          <span className="min-w-0 break-words">{toastBanner.text}</span>
          <button
            type="button"
            onClick={() => setToastBanner(null)}
            aria-label={isZh ? '关闭提示' : 'Dismiss'}
            title={isZh ? '关闭提示' : 'Dismiss'}
            className="shrink-0 inline-flex items-center justify-center w-6 h-6 rounded-md cursor-pointer opacity-70 transition-opacity hover:opacity-100"
          >
            <X className="w-3.5 h-3.5" />
          </button>
        </div>
      )}

      {showSkeleton ? (
        <div className="grid grid-cols-1 lg:grid-cols-[280px_minmax(0,1fr)] gap-6 items-start">
          <LayeredCard padding="none" className="p-3" staggerIndex={0}>
            <div className="space-y-2.5">
              <Skeleton className="h-4 w-28" />
              <Skeleton className="h-[72px] w-full rounded-xl" />
              <Skeleton className="h-[72px] w-full rounded-xl" />
              <Skeleton className="h-12 w-full rounded-xl" />
            </div>
          </LayeredCard>
          <LayeredCard padding="none" className="p-5 sm:p-6" staggerIndex={1}>
            <div className="space-y-5">
              <Skeleton className="h-6 w-2/5" />
              <Skeleton className="h-4 w-3/5" />
              <Skeleton className="h-20 w-full rounded-xl" />
              <Skeleton className="h-[420px] w-full rounded-xl" />
            </div>
          </LayeredCard>
        </div>
      ) : emptyWorkspace ? (
        <LayeredCard padding="lg" staggerIndex={0}>
          <EmptyState
            icon={<Cpu />}
            title={isZh ? '当前暂无正在运行的实验' : 'No running experiments right now'}
            description={
              isZh
                ? '启动一台云端 GPU 实例开始交互式跑代码，或把任务自动拆到多张显卡同时运行；空闲未分配时零算力消耗。'
                : 'Start a cloud GPU session to run code interactively, or split a job across several GPUs at once — zero CU burn while idle.'
            }
            action={
              <div className="flex flex-wrap items-center justify-center gap-2">
                <ActionButton
                  variant="primary"
                  size="md"
                  icon={<Plus />}
                  onClick={() => setShowProvisionModal(true)}
                >
                  {isZh ? '+ 启动新 GPU 实例' : '+ New GPU Session'}
                </ActionButton>
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<RefreshCw className={cn(syncingCloud && 'animate-spin')} />}
                  loading={syncingCloud}
                  onClick={() => void handleSyncCloudSessions()}
                >
                  {isZh ? '同步云端实例' : 'Sync Cloud VMs'}
                </ActionButton>
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<Cpu />}
                  onClick={() => setShowShardedModal(true)}
                >
                  {isZh ? '多卡并行跑实验' : 'Run Parallel Shards'}
                </ActionButton>
                <ActionButton
                  variant="secondary"
                  size="md"
                  icon={<Clock />}
                  onClick={() => setShowGrabModal(true)}
                >
                  {isZh ? '后台排队抢稀缺卡 (0 CU)' : 'Queue Scarce GPU Grab (0 CU)'}
                </ActionButton>
              </div>
            }
          />
        </LayeredCard>
      ) : (
        <div className="grid grid-cols-1 lg:grid-cols-[288px_minmax(0,1fr)] gap-6 items-start">
          {/* ================================================================
           * LEFT RAIL: active grab queue + sharded runs + active sessions
           * ================================================================ */}
          <aside aria-label={isZh ? '实验与 GPU 实例' : 'Runs and sessions'} className="min-w-0">
            <LayeredCard padding="none" className="p-3" staggerIndex={0}>
              <div className="space-y-4">
                {/* Group 1 — Active Parallel Sharded Runs (shown prominently only when present) */}
                {experiments.length > 0 && (
                  <>
                    <section>
                      <RailHeading
                        label={isZh ? '并发分片实验' : 'Parallel Sharded Runs'}
                        count={experiments.length}
                      />

                      <div className="space-y-2 ui-stagger">
                        {experiments.map((exp) => {
                          const isSelected = !selectedGrabTicket && selectedExperimentId === exp.id;
                          const progressPct =
                            exp.target_records_total && exp.target_records_total > 0
                              ? Math.min(
                                  100,
                                  Math.round(
                                    (exp.synced_records_total / exp.target_records_total) * 100,
                                  ),
                                )
                              : exp.shards.length > 0
                                ? Math.round(
                                    exp.shards.reduce((acc, s) => acc + s.progress_pct, 0) /
                                      exp.shards.length,
                                  )
                                : 0;
                          const expBarTone: 'emerald' | 'coral' | 'amber' =
                            exp.status === 'FAILED'
                              ? 'coral'
                              : exp.status === 'CANCELLED'
                                ? 'amber'
                                : 'emerald';

                          return (
                            <div
                              key={exp.id}
                              className={cn(
                                'rounded-2xl p-3 transition-all',
                                isSelected
                                  ? 'bg-surface-2 border-[1.5px] border-[var(--accent)] shadow-[var(--shadow-card)]'
                                  : 'bg-surface-1/75 border border-line-faint hover:bg-surface-2 hover:border-line-strong',
                              )}
                            >
                              <button
                                type="button"
                                aria-current={isSelected ? 'true' : undefined}
                                onClick={() => {
                                  setSelectedGrabTicketId(null);
                                  userSelectedStandaloneRef.current = false;
                                  setSelectedExperimentId(exp.id);
                                  setSelectedShardFilter('all');
                                  if (exp.shards[0]?.session_id) {
                                    setSelectedSessionId(exp.shards[0].session_id);
                                  }
                                }}
                                className="block w-full text-left cursor-pointer space-y-2.5"
                              >
                                <div className="flex items-start justify-between gap-2">
                                  <span
                                    className="text-[12.5px] font-semibold text-fg line-clamp-1"
                                    title={exp.title}
                                  >
                                    {exp.title}
                                  </span>
                                  <StatusPill
                                    size="xs"
                                    tone={
                                      exp.status === 'RUNNING'
                                        ? 'emerald'
                                        : exp.status === 'FAILED'
                                          ? 'coral'
                                          : 'neutral'
                                    }
                                    dot={exp.status === 'RUNNING'}
                                    mono
                                    className="shrink-0"
                                  >
                                    {exp.num_shards}× {exp.accelerator}
                                  </StatusPill>
                                </div>

                                <SegmentedQuotaBar
                                  value={progressPct}
                                  segments={16}
                                  tone={expBarTone}
                                />

                                <div className="ch-num flex items-center justify-between gap-2 text-[11px] text-fg-muted">
                                  <span>
                                    <span className="font-semibold text-fg">
                                      <AnimatedNumber value={progressPct} suffix="%" />
                                    </span>{' '}
                                    · {exp.synced_records_total}
                                    {exp.target_records_total ? `/${exp.target_records_total}` : ''}
                                    {isZh ? ' 条' : ''}
                                  </span>
                                  <span className="shrink-0">
                                    <AnimatedNumber
                                      value={exp.cu_burned_so_far}
                                      decimals={2}
                                      suffix=" CU"
                                    />
                                  </span>
                                </div>
                              </button>

                              {/* Shard filter pills */}
                              <div className="mt-2.5 flex flex-wrap items-center justify-between gap-1.5">
                                <div className="flex flex-wrap items-center gap-1">
                                  <ShardPill
                                    active={isSelected && selectedShardFilter === 'all'}
                                    title={isZh ? '查看全部并行卡' : 'Show all shards'}
                                    onClick={() => {
                                      setSelectedGrabTicketId(null);
                                      userSelectedStandaloneRef.current = false;
                                      setSelectedExperimentId(exp.id);
                                      setSelectedShardFilter('all');
                                    }}
                                  >
                                    {isZh ? '全部' : 'All'}
                                  </ShardPill>

                                  {exp.shards.map((sh) => (
                                    <ShardPill
                                      key={sh.shard_id}
                                      active={isSelected && selectedShardFilter === sh.shard_id}
                                      dotColor={shardStatusColor(sh)}
                                      title={`${isZh ? '并行卡' : 'Shard'} #${sh.shard_id} · ${displayEmail(sh.account_email)} · ${shardStatusLabel(sh, isZh)}`}
                                      onClick={() => {
                                        setSelectedGrabTicketId(null);
                                        userSelectedStandaloneRef.current = false;
                                        setSelectedExperimentId(exp.id);
                                        setSelectedShardFilter(sh.shard_id);
                                        setSelectedSessionId(sh.session_id);
                                      }}
                                    >
                                      #{sh.shard_id}
                                    </ShardPill>
                                  ))}
                                </div>

                                {(exp.running_shards ?? 0) === 0 &&
                                  exp.status !== 'RUNNING' &&
                                  exp.status !== 'PROVISIONING' && (
                                    <button
                                      type="button"
                                      onClick={async (e) => {
                                        e.stopPropagation();
                                        try {
                                          await api.deleteExperiment(exp.id);
                                          setExperiments((prev) =>
                                            prev.filter((item) => item.id !== exp.id),
                                          );
                                          if (selectedExperimentId === exp.id) {
                                            setSelectedExperimentId(null);
                                            const firstLive = sessions.find(
                                              (s) => s.status !== 'STOPPED' && s.status !== 'LOST',
                                            );
                                            if (firstLive) {
                                              setSelectedSessionId(firstLive.id);
                                            }
                                          }
                                        } catch {
                                          // Ignore if backend version does not yet expose DELETE /experiments/{id}
                                        }
                                      }}
                                      className="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded-md text-[10.5px] font-medium text-fg-muted hover:text-fg bg-surface-1 border border-line-faint cursor-pointer"
                                      title={
                                        isZh
                                          ? '清除这条已结束/失败的历史实验记录'
                                          : 'Remove finished/failed historical experiment card'
                                      }
                                    >
                                      <X className="w-3 h-3" />
                                      <span>{isZh ? '清除' : 'Clear'}</span>
                                    </button>
                                  )}
                              </div>
                            </div>
                          );
                        })}
                      </div>
                    </section>
                    <div className="border-t border-line-faint" />
                  </>
                )}

                {/* Group 2 — Background GPU Grab Queue (elevated to top when no sharded runs exist) */}
                <GrabQueueRail
                  tickets={grabTickets}
                  selectedTicketId={selectedGrabTicket?.id ?? null}
                  cancellingId={cancellingGrabId}
                  unpinningId={unpinningGrabId}
                  unpinningAll={unpinningAllGrabs}
                  unlockingFallbackId={unlockingFallbackGrabId}
                  unlockingFallbackAll={unlockingAllFallbackGrabs}
                  isZh={isZh}
                  onSelectTicket={(tid) => setSelectedGrabTicketId(tid)}
                  onCancelTicket={(tid) => void handleCancelGrabTicket(tid)}
                  onUnpinTicket={(tid) => void handleUnpinGrabTicket(tid)}
                  onUnpinAllTickets={() => void handleUnpinAllGrabTickets()}
                  onEnableFallbackTicket={(tid) => void handleEnableFallbackGrabTicket(tid)}
                  onEnableFallbackAllTickets={() => void handleEnableFallbackAllGrabTickets()}
                  onJumpToSession={handleJumpToSessionFromGrab}
                  onOpenSubmitModal={() => setShowGrabModal(true)}
                />

                {displayedLLMSessions.length > 0 && (
                  <>
                    <div className="border-t border-line-faint" />

                    {/* Group 2.5 — Dedicated AI LLM Inference Services (clearly separated to prevent accidental release) */}
                    <section data-testid="workbench-llm-section">
                      <RailHeading
                        label={isZh ? '大模型推理服务' : 'LLM Inference Nodes'}
                        count={displayedLLMSessions.length}
                      />

                      <div className="space-y-2 ui-stagger">
                        {displayedLLMSessions.map((sess) => {
                          const isFocused =
                            !selectedGrabTicket &&
                            !selectedExperimentId &&
                            selectedSessionId === sess.id;
                          const disp = getFriendlySessionDisplay(sess, isZh);

                          return (
                            <button
                              key={sess.id}
                              type="button"
                              aria-current={isFocused ? 'true' : undefined}
                              onClick={() => {
                                setSelectedGrabTicketId(null);
                                userSelectedStandaloneRef.current = true;
                                setSelectedExperimentId(null);
                                setSelectedShardFilter('all');
                                setSelectedSessionId(sess.id);
                              }}
                              className={cn(
                                'block w-full text-left rounded-2xl p-3 transition-all cursor-pointer border',
                                isFocused
                                  ? 'border-[1.5px] shadow-[var(--shadow-card)]'
                                  : 'hover:border-[var(--amber-border)]',
                              )}
                              style={{
                                backgroundColor: isFocused
                                  ? 'var(--amber-soft)'
                                  : 'color-mix(in srgb, var(--amber-soft) 55%, var(--surface-1))',
                                borderColor: isFocused
                                  ? 'var(--amber)'
                                  : 'var(--amber-border)',
                              }}
                            >
                              <div className="flex items-center justify-between gap-2">
                                <div className="flex items-center gap-2 min-w-0">
                                  <span data-tone="amber" className="ui-dot" />
                                  <span
                                    className="text-[12.5px] font-semibold text-fg truncate"
                                    title={`${disp.title} (${sess.name})`}
                                  >
                                    {disp.title}
                                  </span>
                                </div>
                                <StatusPill
                                  size="xs"
                                  tone="amber"
                                  mono
                                  className="shrink-0"
                                >
                                  {sess.accelerator}
                                </StatusPill>
                              </div>

                              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                                <StatusPill tone="amber" size="xs" dot>
                                  {disp.badge}
                                </StatusPill>
                              </div>

                              <div className="ch-num mt-1.5 flex items-center justify-between gap-2 text-[11px] text-fg-muted">
                                <span className="truncate">{displayEmail(sess.account_email)}</span>
                                <span className="inline-flex items-center gap-1.5 shrink-0">
                                  <AnimatedNumber
                                    value={sess.burn_rate_cu_hr}
                                    decimals={2}
                                    suffix=" CU/h"
                                  />
                                </span>
                              </div>
                            </button>
                          );
                        })}
                      </div>
                    </section>
                  </>
                )}

                <div className="border-t border-line-faint" />

                {/* Group 3 — Standalone GPU sessions */}
                <section>
                  <div className="flex items-center justify-between gap-2 px-1.5 pb-2">
                    <div className="flex items-center gap-1.5 text-[11.5px] font-medium text-fg-muted min-w-0">
                      <span className="truncate">{isZh ? '独立 GPU 实例' : 'GPU Sessions'}</span>
                      <span className="ch-num">{displayedRegularSessions.length}</span>
                    </div>
                    {workbenchLockedSessions.length > 0 && (
                      <button
                        type="button"
                        disabled={unlockingAllWorkbench}
                        onClick={() => void handleUnlockAllWorkbenchSessions()}
                        className="inline-flex items-center gap-1 h-[22px] px-2 rounded-full text-[10.5px] font-semibold whitespace-nowrap shrink-0 cursor-pointer transition-colors border disabled:opacity-60"
                        style={{
                          backgroundColor: 'var(--emerald-soft)',
                          borderColor: 'var(--emerald-border)',
                          color: 'var(--emerald-text)',
                        }}
                        title={
                          isZh
                            ? `一键解除全部 ${workbenchLockedSessions.length} 张 workbench-ui 锁定卡，保留热池并开放给所有 Agent 0ms 领用`
                            : `Unlock all ${workbenchLockedSessions.length} workbench-ui GPU(s) so any Agent can claim them in 0ms`
                        }
                      >
                        <Unlock className="w-3 h-3 shrink-0" />
                        <span>
                          {unlockingAllWorkbench
                            ? isZh
                              ? '释放中…'
                              : 'Sharing…'
                            : workbenchLockedSessions.length > 1
                              ? isZh
                                ? `全部放给 Agent (${workbenchLockedSessions.length})`
                                : `Share All (${workbenchLockedSessions.length})`
                              : isZh
                                ? '放给 Agent 用'
                                : 'Share to Agents'}
                        </span>
                      </button>
                    )}
                  </div>

                  {displayedRegularSessions.length === 0 ? (
                    <RailNote>
                      {isZh ? '暂无独立运行的 GPU 实例' : 'No standalone GPU sessions'}
                    </RailNote>
                  ) : (
                    <div className="space-y-2 ui-stagger">
                      {displayedRegularSessions.map((sess) => {
                        const isFocused =
                          !selectedGrabTicket &&
                          !selectedExperimentId &&
                          selectedSessionId === sess.id;
                        const isZombie =
                          sess.status === 'ZOMBIE_ALERT' || Boolean(sess.worker?.zombie_detected);

                        return (
                          <button
                            key={sess.id}
                            type="button"
                            aria-current={isFocused ? 'true' : undefined}
                            onClick={() => {
                              setSelectedGrabTicketId(null);
                              userSelectedStandaloneRef.current = true;
                              setSelectedExperimentId(null);
                              setSelectedShardFilter('all');
                              setSelectedSessionId(sess.id);
                            }}
                            className={cn(
                              'block w-full text-left rounded-2xl p-3 transition-all cursor-pointer overflow-hidden',
                              isFocused
                                ? isZombie
                                  ? 'bg-[var(--coral-soft)] border-[1.5px] border-[var(--coral)] shadow-[var(--shadow-card)]'
                                  : 'bg-surface-2 border-[1.5px] border-[var(--accent)] shadow-[var(--shadow-card)]'
                                : isZombie
                                  ? 'bg-[var(--coral-soft)]/60 border border-[var(--coral-border)] hover:bg-[var(--coral-soft)]'
                                  : 'bg-surface-1/75 border border-line-faint hover:bg-surface-2 hover:border-line-strong',
                            )}
                          >
                            <div className="flex items-center justify-between gap-2">
                              <div className="flex items-center gap-2 min-w-0">
                                <span
                                  data-tone={isZombie ? 'coral' : 'emerald'}
                                  className="ui-dot"
                                />
                                <span className="text-[12.5px] font-semibold text-fg truncate">
                                  {sess.name}
                                </span>
                              </div>
                              <StatusPill
                                size="xs"
                                tone={isZombie ? 'coral' : isFocused ? 'accent' : 'neutral'}
                                mono
                                className="shrink-0"
                              >
                                {sess.accelerator}
                              </StatusPill>
                            </div>

                            {(sess.adopted_external ||
                              sess.notebook_name ||
                              sess.warm_pool_held ||
                              Boolean(sess.lease_holder) ||
                              (sess.warm_pool_reused_count ?? 0) > 0 ||
                              Boolean(formatSessionLifetimeLabel(sess, isZh)) ||
                              Boolean(formatTerminationReasonLabel(sess.termination_reason, isZh))) && (
                              <div className="mt-1.5 flex flex-wrap items-center gap-1.5 min-w-0 w-full">
                                {sess.lease_state === 'LOCKED' && sess.lease_holder && (
                                  <StatusPill
                                    tone="sky"
                                    size="xs"
                                    icon={<Lock />}
                                    mono
                                    className="max-w-full"
                                    title={
                                      sess.lease_task
                                        ? `${sess.lease_holder} · ${sess.lease_task}`
                                        : sess.lease_holder
                                    }
                                  >
                                    {isZh ? `占用 ${sess.lease_holder}` : `Lock ${sess.lease_holder}`}
                                  </StatusPill>
                                )}
                                {sess.warm_pool_held && !sess.lease_holder && (
                                  <StatusPill
                                    tone="emerald"
                                    size="xs"
                                    icon={<Unlock />}
                                    title={
                                      isZh
                                        ? '未上独占锁：任意 Agent（Antigravity / Claude / Codex / Orca）、终端与应用商店均可 0ms 领用'
                                        : 'Unlocked public warm pool — any Agent can claim in 0ms'
                                    }
                                  >
                                    {isZh ? '共享 · Agent 可领用' : 'Shared · Open'}
                                  </StatusPill>
                                )}
                                {sess.warm_pool_held && (
                                  <>
                                    <StatusPill tone="amber" size="xs" icon={<Flame />} mono>
                                      <WarmPoolCountdownLabel untilIso={sess.warm_pool_until} zh={isZh} />
                                    </StatusPill>
                                    <span
                                      role="button"
                                      tabIndex={0}
                                      aria-disabled={actionBusy !== null}
                                      onClick={(e) => {
                                        e.stopPropagation();
                                        if (actionBusy !== null) return;
                                        void handleExtendWarmPool(sess, 30);
                                      }}
                                      onKeyDown={(e) => {
                                        if (e.key === 'Enter' || e.key === ' ') {
                                          e.preventDefault();
                                          e.stopPropagation();
                                          if (actionBusy !== null) return;
                                          void handleExtendWarmPool(sess, 30);
                                        }
                                      }}
                                      title={
                                        isZh
                                          ? '立即为该热池卡续期 +30 分钟（不重启内核、可连续叠加至最长 6 小时）'
                                          : 'Extend Warm Pool protection by +30m (no kernel restart, stackable up to 6h)'
                                      }
                                      className={cn(
                                        'inline-flex items-center gap-0.5 rounded-full border px-2 py-0.5 text-[10.5px] font-medium font-mono transition-colors select-none',
                                        actionBusy === `warm-extend:${sess.id}`
                                          ? 'border-[var(--amber-border)] bg-[var(--amber-soft)] text-[var(--amber)] opacity-70 cursor-wait'
                                          : 'border-[var(--amber-border)] bg-surface-2 text-[var(--amber)] hover:bg-[var(--amber-soft)] cursor-pointer',
                                      )}
                                    >
                                      {actionBusy === `warm-extend:${sess.id}`
                                        ? isZh
                                          ? '续期中…'
                                          : 'Extending…'
                                        : isZh
                                          ? '+30m 续期'
                                          : '+30m'}
                                    </span>
                                  </>
                                )}
                                {(() => {
                                  const lifeLbl = formatSessionLifetimeLabel(sess, isZh);
                                  if (!lifeLbl || sess.status === 'STOPPED' || sess.status === 'LOST') {
                                    return null;
                                  }
                                  return (
                                    <StatusPill
                                      tone={
                                        sess.lifetime_stage === 'CRITICAL'
                                          ? 'coral'
                                          : sess.lifetime_stage === 'EXPIRING_SOON'
                                            ? 'amber'
                                            : 'neutral'
                                      }
                                      size="xs"
                                      icon={<Clock />}
                                      mono
                                    >
                                      {lifeLbl}
                                    </StatusPill>
                                  );
                                })()}
                                {(() => {
                                  const termLbl = formatTerminationReasonLabel(sess.termination_reason, isZh);
                                  if (!termLbl || (sess.status !== 'STOPPED' && sess.status !== 'LOST')) {
                                    return null;
                                  }
                                  return (
                                    <StatusPill tone="coral" size="xs">
                                      {termLbl}
                                    </StatusPill>
                                  );
                                })()}
                                {(sess.warm_pool_reused_count ?? 0) > 0 && (
                                  <StatusPill tone="emerald" size="xs" mono>
                                    {isZh
                                      ? `已接力 ×${sess.warm_pool_reused_count}`
                                      : `Reused ×${sess.warm_pool_reused_count}`}
                                  </StatusPill>
                                )}
                                {sess.adopted_external && (
                                  <>
                                    <StatusPill tone="sky" size="xs" dot>
                                      {isZh ? '云端在跑实例（已自动同步）' : 'Synced Cloud VM'}
                                    </StatusPill>
                                    {sess.status !== 'STOPPED' && sess.status !== 'LOST' && (
                                      <span
                                        role="button"
                                        tabIndex={0}
                                        onClick={(e) => {
                                          e.stopPropagation();
                                          if (actionBusy !== null) return;
                                          void handleAdoptExternalSession(sess, 60);
                                        }}
                                        onKeyDown={(e) => {
                                          if (e.key === 'Enter' || e.key === ' ') {
                                            e.preventDefault();
                                            e.stopPropagation();
                                            if (actionBusy !== null) return;
                                            void handleAdoptExternalSession(sess, 60);
                                          }
                                        }}
                                        title={
                                          isZh
                                            ? '一键接管到 ColabHive 托管：不中断当前任务与租约，开启防掉线保活、支持热池续期与 Agent 0ms 接力'
                                            : 'Adopt browser VM into ColabHive management without restarting kernel (enables auto keep-alive & warm-pool extension)'
                                        }
                                        className="inline-flex items-center gap-0.5 rounded-full border border-[var(--emerald-border)] bg-[var(--emerald-bg)] px-1.5 py-0.5 text-[10px] font-semibold text-[var(--emerald-text)] hover:brightness-95 transition-all cursor-pointer"
                                      >
                                        <ShieldCheck className="w-2.5 h-2.5 shrink-0" />
                                        {actionBusy === `adopt-managed:${sess.id}`
                                          ? isZh
                                            ? '接管中…'
                                            : 'Adopting…'
                                          : isZh
                                            ? '接管托管'
                                            : 'Adopt'}
                                      </span>
                                    )}
                                  </>
                                )}
                                {sess.notebook_name && (
                                  <span
                                    className="inline-flex items-center gap-1 max-w-full truncate text-[11px] font-medium text-[var(--emerald-text)]"
                                    title={sess.notebook_name}
                                  >
                                    <NotebookPen className="w-3 h-3 shrink-0" />
                                    <span className="truncate">{sess.notebook_name}</span>
                                  </span>
                                )}
                              </div>
                            )}

                            <div className="ch-num mt-1.5 flex items-center justify-between gap-2 text-[11px] text-fg-muted">
                              <span className="truncate">{displayEmail(sess.account_email)}</span>
                              <span className="inline-flex items-center gap-1.5 shrink-0">
                                <AnimatedNumber
                                  value={sess.burn_rate_cu_hr}
                                  decimals={2}
                                  suffix=" CU/h"
                                />
                                {sess.sticky_key && (
                                  <Pin
                                    className="w-3 h-3"
                                    aria-label={isZh ? '固定环境' : 'Pinned environment'}
                                  />
                                )}
                              </span>
                            </div>
                          </button>
                        );
                      })}
                    </div>
                  )}
                </section>

                {/* Collapsible Parallel Sharded Runs info row tucked neatly at bottom when empty */}
                {experiments.length === 0 && (
                  <>
                    <div className="border-t border-line-faint" />
                    <CollapsibleEmptyExperimentsRow
                      isZh={isZh}
                      onLaunchSharded={() => setShowShardedModal(true)}
                    />
                  </>
                )}
              </div>
            </LayeredCard>
          </aside>

          {/* ================================================================
           * RIGHT WORKSPACE
           * ================================================================ */}
          <LayeredCard padding="none" className="p-5 sm:p-6 min-w-0" staggerIndex={1}>
            {selectedGrabTicket ? (
              <GrabTicketDetailView
                ticket={selectedGrabTicket}
                accounts={accounts}
                liveSessions={liveSessions}
                cancelling={cancellingGrabId === selectedGrabTicket.id}
                requeueing={requeueingGrabId === selectedGrabTicket.id}
                unlockingFallback={unlockingFallbackGrabId === selectedGrabTicket.id}
                isZh={isZh}
                onCancel={() => void handleCancelGrabTicket(selectedGrabTicket.id)}
                onRequeue={() => void handleRequeueGrabTicket(selectedGrabTicket)}
                onEnableFallback={() => void handleEnableFallbackGrabTicket(selectedGrabTicket.id)}
                onJumpToSession={handleJumpToSessionFromGrab}
                onDeployApp={(sid) => {
                  setPendingReuseSessionId(sid);
                  const target = `/apps?session_id=${encodeURIComponent(sid)}`;
                  if (onNavigate) onNavigate(target);
                  else if (typeof window !== 'undefined') window.location.assign(target);
                }}
                onDeployLLM={(sid) => {
                  setPendingReuseSessionId(sid);
                  const target = `/apps/llm?session_id=${encodeURIComponent(sid)}`;
                  if (onNavigate) onNavigate(target);
                  else if (typeof window !== 'undefined') window.location.assign(target);
                }}
                onBackToSessions={() => setSelectedGrabTicketId(null)}
                onOpenSubmitModal={() => setShowGrabModal(true)}
                onNavigateAccounts={
                  onNavigate
                    ? () => onNavigate('/pool')
                    : undefined
                }
              />
            ) : (
            <div className="space-y-5">
              {/* Hung-process alert — only when the watchdog actually trips */}
              {zombieDetected && (
                <div
                  data-tone="coral"
                  role="alert"
                  className="flex flex-wrap items-center justify-between gap-3 rounded-xl border px-4 py-3"
                  style={{
                    backgroundColor: 'var(--tone-soft)',
                    borderColor: 'var(--tone-border)',
                  }}
                >
                  <div className="flex items-start gap-2.5 min-w-0">
                    <AlertOctagon
                      className="w-4 h-4 shrink-0 mt-0.5"
                      style={{ color: 'var(--tone-fg)' }}
                    />
                    <div className="min-w-0">
                      <div
                        className="text-[13px] font-semibold"
                        style={{ color: 'var(--tone-fg)' }}
                      >
                        {isZh ? '检测到 Python 进程已卡死' : 'The Python process is hung'}
                        <span className="ch-num ml-2 font-normal">PID {workerPid ?? '—'}</span>
                      </div>
                      <div className="mt-0.5 text-[12px] leading-relaxed text-fg-secondary">
                        {isZh
                          ? '后台任务已经没有响应，但显卡仍在计费。可以「保留权重重启任务」——只重启脚本、不用重新下载模型；或者「结束并释放显卡」，让扣费立刻归零。'
                          : 'The task stopped responding but the GPU is still billing. Hot-restart it (only the script restarts; downloaded models stay) or stop and release the GPU so billing drops to zero.'}
                      </div>
                    </div>
                  </div>
                  <div className="flex items-center gap-2 shrink-0">
                    <ActionButton
                      variant="secondary"
                      size="sm"
                      icon={<RotateCcw />}
                      loading={actionBusy === 'hot-restart'}
                      disabled={!activeSession || actionBusy !== null}
                      onClick={() => void handleHotRestartWorker()}
                      title={hotRestartTitle}
                    >
                      {isZh ? '保留权重重启任务' : 'Hot-Restart (Keep Models)'}
                    </ActionButton>
                    <ActionButton
                      variant="danger"
                      size="sm"
                      icon={<Square />}
                      loading={actionBusy === 'stop'}
                      disabled={actionBusy !== null}
                      onClick={() => void handleStopAndRelease()}
                      title={stopReleaseTitle}
                    >
                      {isZh ? '结束并释放显卡' : 'Stop & Stop Billing'}
                    </ActionButton>
                  </div>
                </div>
              )}

              {/* Workspace header */}
              <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3">
                <div className="space-y-1.5 min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <h2
                      className="ui-title text-[17px] sm:text-[19px] font-semibold text-fg truncate"
                      title={workspaceTitle}
                    >
                      {workspaceTitle}
                    </h2>

                    <StatusPill tone="accent" mono>
                      {hardwareLabel}
                    </StatusPill>

                    {!viewingAllShards && activeSessionDisplay.isLLM && (
                      <>
                        <StatusPill tone="amber" dot>
                          {activeSessionDisplay.badge}
                        </StatusPill>
                        <button
                          type="button"
                          onClick={() => {
                            if (onNavigate) onNavigate('/apps/llm');
                            else if (typeof window !== 'undefined') window.location.assign('/apps/llm');
                          }}
                          className="inline-flex items-center gap-1 h-6.5 px-2.5 rounded-full border text-[11px] font-semibold cursor-pointer bg-surface-1 hover:bg-surface-2 transition-colors"
                          style={{ borderColor: 'var(--amber-border)', color: 'var(--amber-text)' }}
                        >
                          {isZh ? '前往大模型部署页管理 →' : 'Manage in LLM Deployer →'}
                        </button>
                      </>
                    )}

                    {!viewingAllShards && activeSession?.adopted_external && (
                      <StatusPill tone="sky" dot>
                        {isZh ? '云端在跑实例（已自动同步）' : 'Synced Cloud VM'}
                      </StatusPill>
                    )}

                    {!viewingAllShards && activeSession?.notebook_name && (
                      <StatusPill
                        tone="emerald"
                        icon={<NotebookPen />}
                        title={isZh ? '关联的 Colab 笔记本' : 'Colab Notebook'}
                      >
                        {activeSession.notebook_name}
                      </StatusPill>
                    )}

                    {/* One calm health pill; full liveness detail on hover / focus */}
                    <span className="group relative inline-flex">
                      <button
                        type="button"
                        className="inline-flex rounded-full cursor-default"
                        aria-label={isZh ? '查看防掉线与防卡死详情' : 'Show keep-alive details'}
                      >
                        <StatusPill
                          tone={zombieDetected ? 'coral' : isSessionLive ? 'emerald' : 'neutral'}
                          dot
                          pulse={isSessionLive && !zombieDetected}
                        >
                          {zombieDetected
                            ? isZh
                              ? '进程卡死 · 待处理'
                              : 'Process Hung · Action Needed'
                            : isZh
                              ? '防掉线保活运行中'
                              : 'Auto Keep-Alive Active'}
                        </StatusPill>
                      </button>

                      <span className="hidden group-hover:block group-focus-within:block absolute left-0 top-full pt-2 z-30">
                        <span className="ui-float ui-float-pop ui-anim-pop block rounded-xl p-3 w-72 text-[11.5px] space-y-1.5">
                          <LivenessRow label={isZh ? '防掉线自动保活' : 'Auto keep-alive'}>
                            {activeSession?.last_keepalive_at ? (
                              <>
                                {isZh ? '每 8 秒自动心跳（上次 ' : 'Heartbeat every 8s (last '}
                                <KeepaliveAgoText
                                  lastKeepaliveAt={activeSession.last_keepalive_at}
                                  isOfflineDemo={isOfflineDemo}
                                  zh={isZh}
                                />
                                {isZh ? '）· 防止闲置断联被回收' : ') · prevents idle disconnects'}
                              </>
                            ) : isZh ? (
                              '尚未收到心跳上报（未知）'
                            ) : (
                              'No keep-alive heartbeat reported yet (unknown)'
                            )}
                          </LivenessRow>
                          <LivenessRow label={isZh ? '防卡死自动巡检' : 'Hung-process watchdog'}>
                            {zombieDetected ? (
                              <span style={{ color: 'var(--coral-text)' }}>
                                {isZh
                                  ? `Python 进程已卡死无响应 (PID ${workerPid ?? '—'}) · 请重启任务或释放显卡`
                                  : `Python process is hung (PID ${workerPid ?? '—'}) · restart it or release the GPU`}
                              </span>
                            ) : isZh ? (
                              `Python 进程运行正常 (PID ${workerPid ?? '—'})`
                            ) : (
                              `Python process healthy (PID ${workerPid ?? '—'})`
                            )}
                          </LivenessRow>
                          <LivenessRow label={isZh ? '断网无感重连' : 'Seamless reconnect'}>
                            {isZh
                              ? `累计自动重连 ${activeSession?.zmq_reconnect_count ?? 0} 次 · 运行状态零丢失`
                              : `${activeSession?.zmq_reconnect_count ?? 0} automatic reconnects · zero state lost`}
                          </LivenessRow>
                          <LivenessRow label={isZh ? '显卡负载同步' : 'GPU load sync'}>
                            {isZh
                              ? '每 10 秒实时刷新显存、算力与温度'
                              : 'VRAM, utilization and temperature refresh every 10s'}
                          </LivenessRow>
                        </span>
                      </span>
                    </span>

                    {activeSession?.fallback_applied && (
                      <StatusPill
                        tone="amber"
                        mono
                        title={
                          isZh
                            ? `${activeSession.requested_accelerator} 缺货，已自动换用 ${activeSession.accelerator}`
                            : `${activeSession.requested_accelerator} was out of stock; switched to ${activeSession.accelerator}`
                        }
                      >
                        {activeSession.requested_accelerator} → {activeSession.accelerator}
                      </StatusPill>
                    )}

                    {!viewingAllShards && activeSession?.warm_pool_held && (
                      <StatusPill
                        tone="amber"
                        icon={<Flame />}
                        mono
                        title={
                          isZh
                            ? '稀缺旗舰卡正在热池保活中，保留模型权重等待下一次快速接力'
                            : 'Scarce flagship GPU is parked in Warm Pool with weights preserved for fast same-key handoff'
                        }
                      >
                        <WarmPoolCountdownLabel untilIso={activeSession.warm_pool_until} zh={isZh} />
                      </StatusPill>
                    )}

                    {!viewingAllShards &&
                      activeSession?.warm_pool_held &&
                      !activeSession.lease_holder && (
                        <StatusPill
                          tone="emerald"
                          icon={<Unlock />}
                          title={
                            isZh
                              ? '当前处于公共共享热池，未上独占锁：任意 Agent、终端或应用商店均可 0ms 领用'
                              : 'Unlocked in shared warm pool — any Agent, Workbench, or App Store can claim in 0ms'
                          }
                        >
                          {isZh ? '共享热池 · 所有 Agent 可领用' : 'Shared Warm Pool · Open to Agents'}
                        </StatusPill>
                      )}

                    {!viewingAllShards &&
                      activeSession?.lease_state === 'LOCKED' &&
                      activeSession.lease_holder && (
                        <StatusPill
                          tone="sky"
                          icon={<Lock />}
                          mono
                          className="max-w-[260px] sm:max-w-[340px]"
                          title={
                            isZh
                              ? `当前由 ${activeSession.lease_holder} 独占锁定（防止其他 Agent 冲突）${activeSession.lease_task ? ` · 任务：${activeSession.lease_task}` : ''}`
                              : `Exclusively locked by ${activeSession.lease_holder}${activeSession.lease_task ? ` · ${activeSession.lease_task}` : ''}`
                          }
                        >
                          {isZh
                            ? `独占锁定 · ${activeSession.lease_holder}`
                            : `Locked · ${activeSession.lease_holder}`}
                        </StatusPill>
                      )}

                    {!viewingAllShards && (activeSession?.warm_pool_reused_count ?? 0) > 0 && (
                      <StatusPill
                        tone="emerald"
                        mono
                        title={
                          isZh
                            ? '该实例已通过稀缺显卡热池完成零等待接力复用'
                            : 'Reused via 0ms Scarce GPU Warm Pool lease handoff'
                        }
                      >
                        {isZh
                          ? `已接力 ×${activeSession?.warm_pool_reused_count}`
                          : `Reused ×${activeSession?.warm_pool_reused_count}`}
                      </StatusPill>
                    )}

                    {!viewingAllShards &&
                      activeSession &&
                      activeSession.status !== 'STOPPED' &&
                      activeSession.status !== 'LOST' &&
                      Boolean(formatSessionLifetimeLabel(activeSession, isZh)) && (
                        <StatusPill
                          tone={
                            activeSession.lifetime_stage === 'CRITICAL'
                              ? 'coral'
                              : activeSession.lifetime_stage === 'EXPIRING_SOON'
                                ? 'amber'
                                : 'neutral'
                          }
                          icon={<Clock />}
                          mono
                          title={
                            isZh
                              ? 'Google Colab 单实例最长 12h（Pro）/ 24h（Pro+/Ultra），接近上限前请保存 Checkpoint；剩余不足 2h 的实例不会放回热池'
                              : 'Google Colab hard lifetime is 12h (Pro) / 24h (Pro+/Ultra); save checkpoints early. VMs with <2h left are not parked in warm pool.'
                          }
                        >
                          {formatSessionLifetimeLabel(activeSession, isZh)}
                        </StatusPill>
                      )}

                    {!viewingAllShards &&
                      activeSession &&
                      (activeSession.status === 'LOST' || activeSession.status === 'STOPPED') &&
                      Boolean(formatTerminationReasonLabel(activeSession.termination_reason, isZh)) && (
                        <StatusPill tone="coral">
                          {formatTerminationReasonLabel(activeSession.termination_reason, isZh)}
                        </StatusPill>
                      )}
                  </div>

                  <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[12px] text-fg-secondary ch-num">
                    {metaItems.map((item, idx) => (
                      <React.Fragment key={idx}>
                        {idx > 0 && (
                          <span aria-hidden="true" className="text-fg-muted">
                            ·
                          </span>
                        )}
                        {item}
                      </React.Fragment>
                    ))}
                  </div>
                </div>

                <div className="flex flex-wrap items-center gap-2 shrink-0">
                  {activeSession && colabWebAccess.reason !== 'non_colab' && (
                    <div className="relative" data-dismiss-scope="colab-web-menu">
                      <ActionButton
                        variant="secondary"
                        size="sm"
                        icon={
                          colabWebAccess.reason === 'contributor' ? (
                            <ShieldCheck />
                          ) : (
                            <ExternalLink />
                          )
                        }
                        loading={actionBusy === 'open-web' || actionBusy === 'copy-web'}
                        disabled={!activeSession || actionBusy !== null}
                        onClick={() => setColabMenuOpen((v) => !v)}
                        title={
                          colabWebAccess.reason === 'contributor'
                            ? isZh
                              ? '受限授权账号已由 ColabHive 免登录直连，无需浏览器登录对方 Google 账号'
                              : 'Delegated OAuth account connected cookie-free via ColabHive'
                            : isZh
                              ? '免登录操作实例，或在已登录对应账号的浏览器打开 Colab 网页'
                              : 'Operate cookie-free in Workbench or open in Google Colab web UI'
                        }
                      >
                        <span className="inline-flex items-center gap-1">
                          <span>
                            {colabWebAccess.reason === 'contributor'
                              ? isZh
                                ? '免登录直连'
                                : 'Cookie-Free Direct'
                              : isZh
                                ? '打开实例'
                                : 'Open Runtime'}
                          </span>
                          <ChevronDown
                            className={cn(
                              'w-3 h-3 opacity-70 transition-transform duration-150',
                              colabMenuOpen && 'rotate-180',
                            )}
                          />
                        </span>
                      </ActionButton>

                      {colabMenuOpen && (
                        <div className="ui-float ui-float-pop ui-anim-pop absolute left-0 xl:left-auto xl:right-0 top-full mt-2 z-40 w-[328px] max-w-[calc(100vw-28px)] rounded-2xl p-3 space-y-2.5 text-left">
                          {/* 1. Cookie-free built-in Workbench controls (works for ALL accounts including friend-shared OAuth!) */}
                          <div className="space-y-1.5">
                            <div className="flex items-center justify-between gap-2">
                              <span className="inline-flex items-center gap-1.5 text-[12px] font-semibold text-fg">
                                <ShieldCheck
                                  className="w-3.5 h-3.5 shrink-0"
                                  style={{ color: 'var(--emerald-text)' }}
                                />
                                <span>
                                  {isZh ? '本页免登录直连（推荐）' : 'Built-In Cookie-Free Access'}
                                </span>
                              </span>
                              <span
                                className="px-1.5 py-0.5 rounded-full text-[10px] font-semibold"
                                style={{
                                  backgroundColor: 'var(--emerald-soft)',
                                  color: 'var(--emerald-text)',
                                }}
                              >
                                {isZh ? '无需登录 Google' : 'No Login Needed'}
                              </span>
                            </div>
                            <p className="text-[11px] leading-relaxed text-fg-muted">
                              {isZh
                                ? '无论本机浏览器是否登录该 Google 账号，都可直接在此实时看日志、跑代码和传文件：'
                                : 'Works even when your browser is not signed into this Google account:'}
                            </p>
                            <div className="grid grid-cols-3 gap-1.5 pt-0.5">
                              <button
                                type="button"
                                onClick={() => {
                                  setActiveTab('terminal');
                                  setColabMenuOpen(false);
                                }}
                                className="inline-flex items-center justify-center gap-1 h-7 px-2 rounded-lg border text-[11px] font-medium text-fg bg-surface-2 hover:border-line-strong cursor-pointer transition-colors"
                                style={{ borderColor: 'var(--border-subtle)' }}
                              >
                                <TerminalIcon className="w-3 h-3 shrink-0" />
                                <span>{isZh ? '实时日志' : 'Logs'}</span>
                              </button>
                              <button
                                type="button"
                                onClick={() => {
                                  setActiveTab('cells');
                                  setColabMenuOpen(false);
                                }}
                                className="inline-flex items-center justify-center gap-1 h-7 px-2 rounded-lg border text-[11px] font-medium text-fg bg-surface-2 hover:border-line-strong cursor-pointer transition-colors"
                                style={{ borderColor: 'var(--border-subtle)' }}
                              >
                                <NotebookPen className="w-3 h-3 shrink-0" />
                                <span>{isZh ? '执行代码' : 'Run Code'}</span>
                              </button>
                              <button
                                type="button"
                                onClick={() => {
                                  setActiveTab('files');
                                  setColabMenuOpen(false);
                                }}
                                className="inline-flex items-center justify-center gap-1 h-7 px-2 rounded-lg border text-[11px] font-medium text-fg bg-surface-2 hover:border-line-strong cursor-pointer transition-colors"
                                style={{ borderColor: 'var(--border-subtle)' }}
                              >
                                <FolderOpen className="w-3 h-3 shrink-0" />
                                <span>{isZh ? '云端文件' : 'Files'}</span>
                              </button>
                            </div>
                          </div>

                          <div
                            className="border-t pt-2.5 space-y-1.5"
                            style={{ borderColor: 'var(--border-faint)' }}
                          >
                            {colabWebAccess.reason === 'contributor' ? (
                              <div className="rounded-xl px-2.5 py-2 bg-[var(--neutral-soft)] text-[11px] leading-relaxed text-fg-muted space-y-1">
                                <div className="inline-flex items-center gap-1.5 font-semibold text-fg-secondary">
                                  <Lock className="w-3 h-3 shrink-0" />
                                  <span>
                                    {isZh
                                      ? '当前受限授权账号已禁用 Colab 网页跳转'
                                      : 'Colab Web UI unavailable for delegated account'}
                                  </span>
                                </div>
                                <div>
                                  {isZh
                                    ? `此实例运行在受限授权账号（${displayEmail(activeSession.account_email)}）上。Google Colab 网页端强校验本人浏览器 Cookie，无法跨号登录，请直接使用上方免登录工作台。`
                                    : `Running on delegated account (${displayEmail(activeSession.account_email)}). Google Colab Web requires the owner's browser cookie, so use the cookie-free tabs above instead.`}
                                </div>
                              </div>
                            ) : (
                              <>
                                <div className="text-[11px] font-semibold text-fg-secondary">
                                  {isZh ? '外部 Google Colab 网页（可选）' : 'External Google Colab Web (Optional)'}
                                </div>
                                <div className="flex items-center gap-1.5">
                                  <button
                                    type="button"
                                    onClick={() => void handleOpenInColabWeb()}
                                    className="flex-1 inline-flex items-center justify-center gap-1.5 h-8 px-2.5 rounded-lg border text-[11.5px] font-semibold text-fg bg-surface-2 hover:border-line-strong cursor-pointer transition-colors"
                                    style={{ borderColor: 'var(--border-subtle)' }}
                                  >
                                    <ExternalLink className="w-3.5 h-3.5 shrink-0" />
                                    <span>{isZh ? '在 Colab 网页打开' : 'Open in Colab Web'}</span>
                                  </button>
                                  <button
                                    type="button"
                                    onClick={() => void handleCopyColabWebUrl()}
                                    title={
                                      isZh
                                        ? '复制带 authuser 参数的链接，粘贴到已登录该账号的其他浏览器窗口'
                                        : 'Copy link with authuser param to open in another browser profile'
                                    }
                                    className="inline-flex items-center justify-center gap-1 h-8 px-2.5 rounded-lg border text-[11.5px] font-medium text-fg-secondary hover:text-fg bg-surface-2 hover:border-line-strong cursor-pointer transition-colors shrink-0"
                                    style={{ borderColor: 'var(--border-subtle)' }}
                                  >
                                    {copiedColabUrl ? (
                                      <Check
                                        className="w-3.5 h-3.5"
                                        style={{ color: 'var(--emerald-text)' }}
                                      />
                                    ) : (
                                      <Copy className="w-3.5 h-3.5" />
                                    )}
                                    <span>
                                      {copiedColabUrl
                                        ? isZh
                                          ? '已复制'
                                          : 'Copied'
                                        : isZh
                                          ? '复制链接'
                                          : 'Copy URL'}
                                    </span>
                                  </button>
                                </div>
                                <p className="text-[10.5px] leading-relaxed text-fg-muted">
                                  {isZh
                                    ? `已自动附带 authuser=${displayEmail(activeSession.account_email)}。若本机浏览器未登录该号，可复制链接去已登录的 Chrome 配置打开，或直接留在本页免登录操作。`
                                    : `Auto-appends authuser=${displayEmail(activeSession.account_email)}. If not signed in locally, copy the URL to a matching browser profile or use the cookie-free tabs above.`}
                                </p>
                              </>
                            )}
                          </div>
                        </div>
                      )}
                    </div>
                  )}
                  <ActionButton
                    variant="secondary"
                    size="sm"
                    icon={<RotateCcw />}
                    loading={actionBusy === 'hot-restart'}
                    disabled={!activeSession || actionBusy !== null}
                    onClick={() => void handleHotRestartWorker()}
                    title={hotRestartTitle}
                  >
                    {isZh ? '保留权重重启任务' : 'Hot-Restart (Keep Models)'}
                  </ActionButton>
                  {!viewingAllShards &&
                    activeSession?.lease_state === 'LOCKED' &&
                    activeSession.lease_holder && (() => {
                      const isWorkbenchSelfLock =
                        activeSession.lease_holder.trim().toLowerCase() === 'workbench-ui';
                      return (
                        <ActionButton
                          variant="secondary"
                          size="sm"
                          icon={isWorkbenchSelfLock ? <Unlock /> : <Lock />}
                          loading={actionBusy === 'unlock'}
                          disabled={actionBusy !== null}
                          onClick={async () => {
                            setActionBusy('unlock');
                            try {
                              const prevHolder = activeSession.lease_holder;
                              const updated = await api.unlockSessionLease(activeSession.id);
                              setSessions((prev) =>
                                prev.map((s) => (s.id === activeSession.id ? { ...s, ...updated } : s)),
                              );
                              void fetchGrabTicketsFast();
                              if (
                                updated.lease_holder &&
                                updated.lease_holder !== prevHolder
                              ) {
                                setToastBanner({
                                  tone: 'emerald',
                                  text: isZh
                                    ? `已解除锁定并清理显存，直接 0ms 移交给排队任务（新持有者：${updated.lease_holder}）`
                                    : `Unlocked & cleaned VRAM — handed off in 0ms to queued holder ${updated.lease_holder}`,
                                });
                              } else if (updated.warm_pool_held) {
                                setToastBanner({
                                  tone: 'emerald',
                                  text: isZh
                                    ? '已解除工作台锁定并保留热池，任意 Agent 现在均可 0ms 直接领用'
                                    : 'Unlocked into shared Warm Pool — any Agent can now claim in 0ms',
                                });
                              } else {
                                setToastBanner({
                                  tone: 'emerald',
                                  text: isZh
                                    ? `已解除 ${prevHolder} 的独占锁，当前实例已开放给所有 Agent 使用`
                                    : `Unlocked ${prevHolder}'s lease; session is now open to all Agents`,
                                });
                              }
                            } finally {
                              setActionBusy(null);
                            }
                          }}
                          title={
                            isWorkbenchSelfLock
                              ? isZh
                                ? '解除 workbench-ui 锁定并保留热池，让所有 Agent 可 0ms 直接领用（若有 Agent 正在排队将立即移交）'
                                : 'Release workbench-ui lock into shared Warm Pool so any Agent can claim in 0ms'
                              : isZh
                                ? `强制解除 ${activeSession.lease_holder} 的独占锁（若有同型号排队卡片，将自动清显存 0ms 移交）`
                                : `Force unlock ${activeSession.lease_holder}'s exclusive lease (auto-hands off to waiting grab queue if matched)`
                          }
                        >
                          {isWorkbenchSelfLock
                            ? isZh
                              ? '放给 Agent 用'
                              : 'Share with Agents'
                            : isZh
                              ? '强制解锁'
                              : 'Force Unlock'}
                        </ActionButton>
                      );
                    })()}
                  {!viewingAllShards &&
                    activeSession &&
                    activeSession.warm_pool_held && (
                      <>
                        <ActionButton
                          variant="secondary"
                          size="sm"
                          icon={<Clock />}
                          loading={actionBusy === `warm-extend:${activeSession.id}`}
                          disabled={actionBusy !== null}
                          onClick={() => void handleExtendWarmPool(activeSession, 30)}
                          title={
                            isZh
                              ? '热池保活续期 +30 分钟（不重启内核、保留当前锁/缓存，最长可叠加至 6 小时）'
                              : 'Extend Warm Pool protection by +30m (no kernel restart, stackable up to 6h)'
                          }
                        >
                          {isZh ? '续期 +30m' : 'Extend +30m'}
                        </ActionButton>
                        <ActionButton
                          variant="secondary"
                          size="sm"
                          disabled={actionBusy !== null}
                          onClick={() => void handleExtendWarmPool(activeSession, 60)}
                          title={
                            isZh
                              ? '热池保活续期 +1 小时（最长可叠加至 6 小时）'
                              : 'Extend Warm Pool protection by +1h (stackable up to 6h)'
                          }
                        >
                          {isZh ? '+1h' : '+1h'}
                        </ActionButton>
                      </>
                    )}
                  {!viewingAllShards &&
                    activeSession &&
                    activeSession.adopted_external &&
                    activeSession.status !== 'STOPPED' &&
                    activeSession.status !== 'LOST' && (
                      <ActionButton
                        variant="secondary"
                        size="sm"
                        icon={<ShieldCheck />}
                        loading={actionBusy === `adopt-managed:${activeSession.id}`}
                        disabled={actionBusy !== null}
                        onClick={() => void handleAdoptExternalSession(activeSession, 60)}
                        title={
                          isZh
                            ? '将浏览器开出的 GPU 无缝接管为 ColabHive 托管实例（不重启内核、不中断现有任务或租约，支持自动保活、热池保护与 +30m 续期）'
                            : 'Promote this browser-started GPU into ColabHive management without restarting kernel (unlocks full keep-alive, warm pool & +30m extension)'
                        }
                      >
                        {isZh ? '接管托管（保活+续期）' : 'Adopt & Protect'}
                      </ActionButton>
                    )}
                  {!viewingAllShards &&
                    activeSession &&
                    !activeSession.warm_pool_held &&
                    isScarceColabWarmPoolEligible(activeSession) && (
                      <ActionButton
                        variant="secondary"
                        size="sm"
                        icon={<Flame />}
                        loading={actionBusy === 'warm-park'}
                        disabled={actionBusy !== null}
                        onClick={() => void handleReleaseToWarmPool()}
                        title={
                          isZh
                            ? '清显存后放回热池保活（保留约 60GB 模型权重，下次 0ms 零等待接力、绕过 503）'
                            : 'Clear VRAM and park in Warm Pool (keeps ~60GB weights for 0ms handoff, skipping 503 queues)'
                        }
                      >
                        {isZh ? '放回热池' : 'Park Warm'}
                      </ActionButton>
                    )}
                  <ActionButton
                    variant="danger"
                    size="sm"
                    icon={<Square />}
                    loading={actionBusy === 'stop'}
                    disabled={actionBusy !== null}
                    onClick={() =>
                      void handleStopAndRelease(
                        !viewingAllShards && activeSession?.warm_pool_held
                          ? { force: true }
                          : undefined,
                      )
                    }
                    title={
                      !viewingAllShards && activeSession?.warm_pool_held
                        ? isZh
                          ? '跳过热池保活，立即销毁云端实例并停止 CU 扣费'
                          : 'Bypass Warm Pool, immediately destroy VM and stop billing'
                        : stopReleaseTitle
                    }
                  >
                    {viewingAllShards
                      ? isZh
                        ? '结束并释放全部显卡'
                        : 'Stop All & Stop Billing'
                      : activeSession?.warm_pool_held
                        ? isZh
                          ? '立即毁机停表'
                          : 'Force Destroy'
                        : isZh
                          ? '结束并释放显卡'
                          : 'Stop & Stop Billing'}
                  </ActionButton>
                </div>
              </div>

              {/* Unified Stardust hardware telemetry strip */}
              <InsetWell padding="xs">
                <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-5 gap-2.5">
                  <TelemetryCell
                    label={isZh ? '显存占用' : 'GPU VRAM'}
                    value={`${vramUsedGb.toFixed(1)}/${vramTotalGb > 0 ? Math.round(vramTotalGb) : 0}G`}
                    subline={
                      activeSession?.shape === 'HIGH_RAM'
                        ? isZh
                          ? '大内存 · 专用显存'
                          : 'High-RAM · Dedicated'
                        : isZh
                          ? '专用显存驻留'
                          : 'Allocated VRAM'
                    }
                    pct={Math.round(vramPct)}
                    tone={vramPct > 92 ? 'coral' : vramPct > 78 ? 'amber' : 'sky'}
                    showRing
                    segments={16}
                  />
                  <TelemetryCell
                    label={isZh ? 'GPU 负载' : 'GPU Load'}
                    value={`${Math.round(smPct)}%`}
                    subline={
                      <span title={primaryGpu?.name || gpuShortName}>
                        {gpuPowerW
                          ? `${Math.round(gpuPowerW)}W · ${acceleratorLabel}`
                          : gpuShortName}
                      </span>
                    }
                    pct={Math.round(smPct)}
                    tone="emerald"
                    showRing
                    segments={16}
                  />
                  <TelemetryCell
                    label={isZh ? '核心温度' : 'Core Temp'}
                    value={gpuTempC !== null ? `${Math.round(gpuTempC)}°C` : '—'}
                    subline={
                      gpuTempC === null
                        ? isZh
                          ? '未上报'
                          : 'Not reported'
                        : gpuTempC < 72
                          ? isZh
                            ? '散热良好'
                            : 'Cool & nominal'
                          : isZh
                            ? '温度偏高'
                            : 'Running warm'
                    }
                    pct={gpuTempC !== null ? Math.min(100, Math.round(gpuTempC)) : 0}
                    tone={
                      gpuTempC === null
                        ? 'sky'
                        : gpuTempC >= 80
                          ? 'coral'
                          : gpuTempC >= 70
                            ? 'amber'
                            : 'emerald'
                    }
                    segments={16}
                  />
                  {isSSHSession ? (
                    <TelemetryCell
                      label={isZh ? '主机 CPU' : 'Host CPU'}
                      value={cpuCores > 0 ? `${cpuCores} vCPU` : 'SSH'}
                      subline={(() => {
                        const nativeRate =
                          activeSession?.hourly_cost_native && activeSession.hourly_cost_native > 0
                            ? formatHourlyRate(
                                activeSession.hourly_cost_native,
                                activeSession.hourly_cost_currency || 'USD',
                                isZh,
                              )
                            : activeSessionAccount?.provider_meta?.cost_usd_per_hr &&
                                activeSessionAccount.provider_meta.cost_usd_per_hr > 0
                              ? formatHourlyRate(
                                  activeSessionAccount.provider_meta.cost_usd_per_hr,
                                  activeSessionAccount.provider_meta.currency || 'USD',
                                  isZh,
                                )
                              : activeSession?.hourly_cost_usd
                                ? `$${activeSession.hourly_cost_usd.toFixed(2)}/h`
                                : '';
                        if (cpuLoad1m > 0) {
                          return nativeRate
                            ? `load ${cpuLoad1m.toFixed(1)} · ${nativeRate}`
                            : `load ${cpuLoad1m.toFixed(1)} · 0 CU`;
                        }
                        if (nativeRate) {
                          return `${nativeRate} · 0 CU`;
                        }
                        return isZh ? 'SSH 直连 · 0 CU' : 'Direct SSH · 0 CU';
                      })()}
                      pct={
                        cpuCores > 0
                          ? Math.min(100, Math.round((cpuLoad1m / cpuCores) * 100))
                          : 0
                      }
                      tone={cpuCores > 0 ? 'emerald' : 'sky'}
                      segments={16}
                    />
                  ) : (
                    <TelemetryCell
                      label={isZh ? '本轮消耗' : 'CU Burned'}
                      value={`${spentCuNum.toFixed(2)} CU`}
                      subline={`${burnRateNum.toFixed(2)} CU/h`}
                      pct={burnMeterPct}
                      meterLabel={burnMeterLabel}
                      tone="amber"
                      segments={16}
                    />
                  )}
                  <TelemetryCell
                    label={isZh ? '系统内存' : 'Host RAM'}
                    value={`${ramUsedGb.toFixed(1)} / ${ramTotalGb > 0 ? ramTotalGb.toFixed(1).replace(/\.0$/, '') : '0'}G`}
                    subline={
                      isSSHSession && diskTotalBytes > 0
                        ? isZh
                          ? `盘剩 ${formatCompactBytes(diskFreeBytes)} / ${formatCompactBytes(diskTotalBytes)}`
                          : `Disk ${formatCompactBytes(diskFreeBytes)} / ${formatCompactBytes(diskTotalBytes)} free`
                        : hfCacheBytes > 0
                          ? isZh
                            ? `缓存 ${formatCompactBytes(hfCacheBytes)}`
                            : `HF ${formatCompactBytes(hfCacheBytes)}`
                          : isZh
                            ? `磁盘 ${formatCompactBytes(diskUsedBytes)}`
                            : `Disk ${formatCompactBytes(diskUsedBytes)}`
                    }
                    pct={Math.round(ramPct)}
                    tone="sky"
                    segments={16}
                  />
                </div>
              </InsetWell>

              {/* Live shard progress — tactile Stardust hardware cards per parallel GPU */}
              {activeExperiment && activeExperiment.shards.length > 0 && (
                <InsetWell
                  padding="sm"
                  label={isZh ? '并行分片实时进度' : 'Live Shard Progress'}
                  headerRight={
                    <StatusPill
                      size="xs"
                      tone={runningShardCount > 0 ? 'emerald' : 'neutral'}
                      dot={runningShardCount > 0}
                      mono
                    >
                      {runningShardCount}/{activeExperiment.shards.length}{' '}
                      {isZh ? '张卡运行中' : 'running'}
                    </StatusPill>
                  }
                >
                  <div className="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-2.5 ui-stagger">
                    {activeExperiment.shards.map((sh) => {
                      const shardPct = Math.max(0, Math.min(100, Math.round(sh.progress_pct)));
                      const shardFocused = selectedShardFilter === sh.shard_id;
                      const shardColor = shardStatusColor(sh);
                      const shardTone = shardQuotaTone(sh);
                      return (
                        <button
                          key={sh.shard_id}
                          type="button"
                          aria-pressed={shardFocused}
                          onClick={() =>
                            handleSelectShardFilter(shardFocused ? 'all' : sh.shard_id)
                          }
                          title={
                            isZh
                              ? `并行卡 #${sh.shard_id} · ${displayEmail(sh.account_email)} · 点击${shardFocused ? '返回全部并行卡' : '只看这张卡'}`
                              : `Shard #${sh.shard_id} · ${displayEmail(sh.account_email)} · click to ${shardFocused ? 'show all shards' : 'focus this shard'}`
                          }
                          className={cn(
                            'min-w-0 rounded-[14px] px-3 py-2.5 text-left cursor-pointer transition-all bg-surface-2',
                            shardFocused
                              ? 'border-[1.5px] border-[var(--accent)] shadow-[var(--shadow-card)]'
                              : 'border border-line-faint shadow-[var(--shadow-control)] hover:border-line-strong hover:-translate-y-[1px]',
                          )}
                        >
                          <span className="flex items-start justify-between gap-2">
                            <span className="min-w-0 space-y-0.5">
                              <span className="inline-flex items-center gap-1.5 min-w-0 text-[12.5px]">
                                <span
                                  className="w-[6px] h-[6px] rounded-full shrink-0"
                                  style={{ backgroundColor: shardColor }}
                                />
                                <span className="ch-num whitespace-nowrap font-semibold text-fg">
                                  {isZh ? '并行卡' : 'Shard'} #{sh.shard_id}
                                </span>
                              </span>
                              <span className="ch-num block whitespace-nowrap text-[11px] text-fg-muted">
                                {sh.synced_records}
                                {sh.target_records ? ` / ${sh.target_records}` : ''}{' '}
                                {isZh ? '步' : 'steps'}
                              </span>
                            </span>
                            <CircularQuotaRing
                              value={shardPct}
                              size={36}
                              strokeWidth={3.4}
                              tone={shardTone}
                            />
                          </span>

                          <span className="mt-2.5 block">
                            <SegmentedQuotaBar
                              value={shardPct}
                              segments={16}
                              tone={shardTone}
                            />
                          </span>

                          <span className="ch-num mt-2 flex items-center justify-between gap-2 text-[10.5px] text-fg-muted">
                            <span className="whitespace-nowrap">{shardStatusLabel(sh, isZh)}</span>
                            <span className="shrink-0 whitespace-nowrap">
                              {sh.vram_used_gb != null && sh.vram_used_gb > 0
                                ? `${sh.vram_used_gb.toFixed(0)}G${sh.temp_c != null ? ` · ${sh.temp_c}°C` : ''}`
                                : `${(sh.cu_burned ?? 0).toFixed(2)} CU`}
                            </span>
                          </span>
                        </button>
                      );
                    })}
                  </div>
                </InsetWell>
              )}

              {/* Focused workspace tabs — one full-width panel at a time */}
              <SegmentedTabs<CenterViewTab>
                aria-label={isZh ? '工作区视图' : 'Workspace view'}
                value={activeTab}
                onChange={setActiveTab}
                options={[
                  {
                    value: 'terminal',
                    label: isZh ? '实时日志' : 'Live Logs',
                    icon: <TerminalIcon />,
                  },
                  {
                    value: 'cells',
                    label: isZh ? '交互运行代码' : 'Run Code',
                    icon: <NotebookPen />,
                  },
                  {
                    value: 'plots',
                    label: isZh ? '生成图表' : 'Generated Charts',
                    icon: <ImageIcon />,
                    count: richOutputCount > 0 ? richOutputCount : undefined,
                  },
                  {
                    value: 'files',
                    label: isZh ? '云端文件与装包' : 'Cloud Files & Packages',
                    icon: <FolderOpen />,
                  },
                ]}
              />

              {activeTab === 'terminal' && (
                <LiveTerminalConsole
                  chunks={visibleStreamChunks}
                  shards={activeExperiment?.shards}
                  selectedShardFilter={selectedShardFilter}
                  onSelectShardFilter={handleSelectShardFilter}
                  downloadBaseName={activeExperiment?.id || activeSession?.name || 'colabhive'}
                  isStreaming={activeSession?.status !== 'STOPPED'}
                  onClear={() => {
                    if (!viewingAllShards && activeSession) {
                      delete seededLogsBySessionRef.current[activeSession.id];
                      setStreamChunks((prev) =>
                        prev.filter((c) => c.session_id !== activeSession.id),
                      );
                    } else {
                      seededLogsBySessionRef.current = {};
                      seededShardsRef.current.clear();
                      setStreamChunks([]);
                    }
                  }}
                  minHeightClass="h-[480px]"
                />
              )}

              {activeTab === 'cells' && (
                <CodeWaterfallPanel
                  sessionId={activeSession?.id}
                  sessionName={activeSession?.name}
                  timeline={activeSession?.timeline}
                  cells={activeSession?.cells}
                  execEntries={currentExecEntries}
                  extraArtifacts={activeExperiment?.artifacts}
                  isOfflineDemo={isOfflineDemo}
                  onAppendExecEntry={appendExecEntry}
                  onUpdateExecEntry={updateExecEntry}
                  onPushStreamText={pushLocalStreamChunk}
                />
              )}

              {activeTab === 'plots' && (
                <CodeWaterfallPanel
                  sessionId={activeSession?.id}
                  sessionName={activeSession?.name}
                  timeline={activeSession?.timeline}
                  cells={activeSession?.cells}
                  execEntries={currentExecEntries}
                  extraArtifacts={activeExperiment?.artifacts}
                  isOfflineDemo={isOfflineDemo}
                  galleryOnly
                  onAppendExecEntry={() => {}}
                  onUpdateExecEntry={() => {}}
                />
              )}

              {activeTab === 'files' && (
                <RemoteFileExplorer
                  sessionId={activeSession?.id}
                  provider={activeSession?.provider}
                  remoteWorkDir={activeSession?.remote_work_dir}
                  isOfflineDemo={isOfflineDemo}
                  onPushStreamText={(s, txt) => pushLocalStreamChunk(s, txt)}
                />
              )}
            </div>
            )}
          </LayeredCard>
        </div>
      )}

      {/* Modals */}
      <ProvisionSessionModal
        open={showProvisionModal}
        accounts={accounts}
        hardwareCatalog={hardwareCatalog}
        isOfflineDemo={isOfflineDemo}
        onClose={() => setShowProvisionModal(false)}
        onCreated={(created) => {
          setSelectedGrabTicketId(null);
          setSessions((prev) => [created, ...prev]);
          setSelectedExperimentId(null);
          setSelectedSessionId(created.id);
          pushLocalStreamChunk(
            'colab',
            `\x1b[32m[provisioned]\x1b[0m Session ${created.name} (${created.accelerator}) attached on ${created.account_email}`,
          );
        }}
        onQueued={(ticket, deduplicated) => {
          grabSeqRef.current += 1;
          if (isGrabTicketActive(ticket)) {
            prevActiveGrabIdsRef.current.add(ticket.id);
          }
          setGrabTickets((prev) => [ticket, ...prev.filter((item) => item.id !== ticket.id)]);
          setSelectedGrabTicketId(ticket.id);
          if (ticket.status === 'READY') {
            handleReadyGrabTickets([ticket]);
          } else {
            setToastBanner({
              tone: 'emerald',
              text: deduplicated
                ? isZh
                  ? `已复用进行中的 ${ticket.accelerator} 后台抢卡任务`
                  : `Reused active matching ${ticket.accelerator} grab ticket`
                : isZh
                  ? `已转入 ${ticket.accelerator} 后台多账号并发抢卡队列（排队 0 CU）`
                  : `Switched to ${ticket.accelerator} background parallel grab queue (0 CU)`,
            });
          }
        }}
      />

      <LaunchShardedModal
        open={showShardedModal}
        hardwareCatalog={hardwareCatalog}
        isOfflineDemo={isOfflineDemo}
        onClose={() => setShowShardedModal(false)}
        onLaunched={(exp) => {
          setSelectedGrabTicketId(null);
          setExperiments((prev) => [exp, ...prev]);
          setSelectedExperimentId(exp.id);
          setSelectedShardFilter('all');
          pushLocalStreamChunk(
            'colab',
            `\x1b[33m[sharded-launch]\x1b[0m Dispatched ${exp.num_shards}× ${exp.accelerator} shards for ${exp.title}`,
          );
        }}
      />

      <SubmitGrabModal
        open={showGrabModal}
        accounts={accounts}
        hardwareCatalog={hardwareCatalog}
        isOfflineDemo={isOfflineDemo}
        onClose={() => setShowGrabModal(false)}
        onSubmitted={(ticket, deduplicated) => {
          // AGY-04: Bump grabSeqRef & seed prevActiveGrabIdsRef so fast <3s READY handoffs fire cleanly
          grabSeqRef.current += 1;
          if (isGrabTicketActive(ticket)) {
            prevActiveGrabIdsRef.current.add(ticket.id);
          }
          setGrabTickets((prev) => [ticket, ...prev.filter((item) => item.id !== ticket.id)]);
          setSelectedGrabTicketId(ticket.id);
          if (ticket.status === 'READY') {
            handleReadyGrabTickets([ticket]);
          } else {
            setToastBanner({
              tone: 'emerald',
              text: deduplicated
                ? isZh
                  ? `已复用相同配置的进行中抢卡任务 (${ticket.accelerator})`
                  : `Reused active matching grab ticket (${ticket.accelerator})`
                : isZh
                  ? `已加入 ${ticket.accelerator} 后台抢卡队列（排队全程 0 CU 消耗）`
                  : `Queued ${ticket.accelerator} background grab (0 CU while waiting)`,
            });
          }
        }}
      />
    </div>
  );
}

// ============================================================================
// Local presentational helpers
// ============================================================================

/** Semantic status hue for a shard: running → emerald, done → sky, failed/zombie → coral. */
function shardStatusColor(sh: ExperimentShard): string {
  const isBad =
    sh.zombie_detected || sh.status.includes('FAIL') || sh.status.includes('ZOMBIE');
  if (isBad) return 'var(--coral)';
  if (sh.status.includes('COMPLETED')) return 'var(--sky)';
  return 'var(--emerald)';
}

function shardQuotaTone(sh: ExperimentShard): 'emerald' | 'coral' | 'amber' | 'sky' {
  const isBad =
    sh.zombie_detected || sh.status.includes('FAIL') || sh.status.includes('ZOMBIE');
  if (isBad) return 'coral';
  if (sh.status.includes('COMPLETED')) return 'sky';
  if (sh.status.includes('CANCEL') || sh.status.includes('STOP')) return 'amber';
  return 'emerald';
}

/** Plain-words shard state (the raw status stays in the data, not in the UI). */
function shardStatusLabel(sh: ExperimentShard, isZh: boolean): string {
  const status = sh.status.toUpperCase();
  if (sh.zombie_detected || status.includes('ZOMBIE')) return isZh ? '进程卡死' : 'Hung';
  if (status.includes('FAIL') || status.includes('ERROR')) return isZh ? '运行失败' : 'Failed';
  if (status.includes('COMPLETED')) return isZh ? '已完成' : 'Done';
  if (status === 'RUNNING') return isZh ? '运行中' : 'Running';
  if (status.includes('CANCEL') || status.includes('STOP')) return isZh ? '已停止' : 'Stopped';
  if (status.includes('SYNC')) return isZh ? '同步结果中' : 'Syncing';
  return isZh ? '准备中' : 'Starting';
}

function RailHeading({ label, count }: { label: string; count: number }) {
  return (
    <div className="flex items-center justify-between px-1.5 pb-2 text-[11.5px] font-medium text-fg-muted">
      <span>{label}</span>
      <span className="ch-num">{count}</span>
    </div>
  );
}

function RailNote({ children }: { children: React.ReactNode }) {
  return <p className="px-1.5 py-2 text-[12px] text-fg-muted">{children}</p>;
}

function ShardPill({
  active,
  dotColor,
  title,
  onClick,
  children,
}: {
  active: boolean;
  dotColor?: string;
  title?: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      title={title}
      aria-pressed={active}
      className={cn(
        'ch-num inline-flex items-center gap-1 h-5 px-2 rounded-full border text-[10.5px] cursor-pointer transition-colors',
        active
          ? 'bg-[var(--accent)] border-transparent text-[var(--accent-fg)] font-semibold shadow-[var(--shadow-control)]'
          : 'bg-surface-2/85 border-line-faint text-fg-secondary hover:text-fg hover:border-line-strong',
      )}
    >
      {dotColor && (
        <span
          className="w-[5px] h-[5px] rounded-full shrink-0"
          style={{ backgroundColor: dotColor }}
        />
      )}
      {children}
    </button>
  );
}

function LivenessRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <span className="flex flex-col gap-0.5">
      <span className="font-medium text-fg-muted">{label}</span>
      <span className="ch-num text-fg">{children}</span>
    </span>
  );
}

function formatCompactBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0G';
  const gb = bytes / 1024 ** 3;
  if (gb >= 10) return `${Math.round(gb)}G`;
  if (gb >= 1) return `${gb.toFixed(1).replace(/\.0$/, '')}G`;
  const mb = Math.max(1, Math.round(bytes / 1024 ** 2));
  return `${mb}M`;
}

/**
 * Tactile Stardust hardware instrument tile: crisp `#FFFFFF` surface inside the
 * recessed stone well, concise single-line header + primary metric, optional
 * `CircularQuotaRing` gauge, discrete `SegmentedQuotaBar` ticks, and full-width subline.
 */
function TelemetryCell({
  label,
  value,
  subline,
  pct,
  tone,
  showRing = false,
  segments = 16,
  meterLabel,
  className,
}: {
  label: string;
  value: React.ReactNode;
  subline?: React.ReactNode;
  pct: number;
  tone: 'emerald' | 'coral' | 'amber' | 'sky';
  showRing?: boolean;
  segments?: number;
  /** Accessible name of the meter when it measures something other than `label`. */
  meterLabel?: string;
  className?: string;
}) {
  const safePct = Number.isFinite(pct) ? Math.max(0, Math.min(100, Math.round(pct))) : 0;
  const ringTone: QuotaRingTone = tone;
  return (
    <div
      className={cn(
        'min-w-0 flex flex-col justify-between rounded-[14px] border border-line-faint bg-surface-2 px-3 py-2.5 shadow-[var(--shadow-control)]',
        className,
      )}
      title={meterLabel}
    >
      <div className="flex items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="whitespace-nowrap text-[11.5px] font-medium text-fg-muted">{label}</div>
          <div className="ch-num mt-0.5 whitespace-nowrap text-[14px] font-semibold text-fg">
            {value}
          </div>
        </div>

        {showRing && (
          <CircularQuotaRing
            value={safePct}
            size={36}
            strokeWidth={3.4}
            tone={ringTone}
          />
        )}
      </div>

      <div className="mt-2.5" aria-label={meterLabel ?? label}>
        <SegmentedQuotaBar value={safePct} segments={segments} tone={tone} />
      </div>

      {subline != null && subline !== '' && (
        <div className="ch-num mt-1.5 truncate text-[11px] text-fg-muted">{subline}</div>
      )}
    </div>
  );
}

export default WorkbenchPage;
