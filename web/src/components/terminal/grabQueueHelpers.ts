/**
 * Human-readable state interpretation & lightweight timing helpers for the
 * Background GPU Grab Queue (`GPUGrabTicket`).
 *
 * Translates raw backend `status_message` / `last_error` strings from
 * `internal/runtime/grab_queue.go` into clear, calm bilingual explanations
 * so users immediately understand *why* a ticket is waiting and *when* it will
 * probe next — with zero raw error clutter.
 */

import type { GPUGrabTicket } from '../../types';
import type { SemanticTone } from '../ui';

export function isGrabTicketActive(tk: GPUGrabTicket | null | undefined): boolean {
  return Boolean(tk && (tk.status === 'QUEUED' || tk.status === 'PROBING'));
}

export function isTicketLargeVRAMFallbackUnlockable(
  tk: GPUGrabTicket | null | undefined,
): boolean {
  if (!tk || !isGrabTicketActive(tk) || tk.provider === 'ssh') return false;
  if (tk.accelerator !== 'G4' && tk.accelerator !== 'H100' && tk.accelerator !== 'A100') {
    return false;
  }
  if (tk.strict_gpu || !tk.auto_fallback) return true;
  return tk.accelerator === 'A100' && (tk.min_vram_gb ?? 0) > 40;
}

export function getGrabTicketTitle(tk: GPUGrabTicket): string {
  const candidates = [tk.name, tk.lease_task, tk.lease_holder, tk.id];
  for (const c of candidates) {
    const trimmed = c?.trim();
    if (trimmed) return trimmed;
  }
  return tk.id;
}

export interface HumanizedGrabStatus {
  phase: 'probing' | 'queued' | 'ready' | 'expired' | 'cancelled' | 'failed';
  /** Short semantic chip label, e.g. "正在探测" / "机房缺卡" / "并发满载" */
  reasonTag: string;
  /** Semantic tone for dots, pills, accent strip */
  tone: SemanticTone;
  /** Clear single-line human summary for the rail card */
  headline: string;
  /** Helpful plain-language explanation & actionable hint for the detail inspector */
  advice: string;
}

export function humanizeGrabTicket(tk: GPUGrabTicket, isZh: boolean): HumanizedGrabStatus {
  const gpu = tk.assigned_gpu || tk.accelerator;
  const rawMsg = (tk.status_message || '').trim();
  const rawErr = (tk.last_error || '').trim();
  const combined = `${rawMsg} ${rawErr}`.toLowerCase();

  if (tk.status === 'READY') {
    const isWarmHandoff = combined.includes('warm handoff') || combined.includes('0ms');
    if (tk.shared_pool) {
      return {
        phase: 'ready',
        reasonTag: isZh ? '共享池就绪' : 'Shared Ready',
        tone: 'emerald',
        headline: isZh
          ? `抢卡成功！${gpu} 已放入共享热池，任意 Agent 可 0ms 直接领用`
          : `Acquired ${gpu} into shared warm pool — any Agent can claim in 0ms`,
        advice: isZh
          ? `该 ${gpu} 实例未上独占锁${tk.hold_warm_min ? `（热池保活 ${tk.hold_warm_min} 分钟）` : ''}，所有 Agent（Antigravity / Claude Code / Codex / Orca）、工作台与应用商店均可直接领用。`
          : `This ${gpu} runtime is unlocked in the shared pool${tk.hold_warm_min ? ` (warm-held ${tk.hold_warm_min}m)` : ''} — any Agent, Workbench, or App Store can claim it immediately.`,
      };
    }
    return {
      phase: 'ready',
      reasonTag: isWarmHandoff
        ? isZh
          ? '热池 0ms 接力'
          : '0ms Warm Handoff'
        : isZh
          ? '已抢到就绪'
          : 'GPU Ready',
      tone: 'emerald',
      headline: isWarmHandoff
        ? isZh
          ? `热池 0ms 极速接力成功，${gpu} 已锁定就绪`
          : `0ms warm handoff succeeded — ${gpu} locked & ready`
        : isZh
          ? `抢卡成功！${gpu} 云端实例已分配就绪`
          : `Acquired ${gpu} — cloud session is live and ready`,
      advice: isZh
        ? `已为你锁定云端 ${gpu} 实例${tk.hold_warm_min ? `（热池保活 ${tk.hold_warm_min} 分钟防止闲置回收）` : ''}，点击上方按钮即可直接进入交互终端与文件区。`
        : `Your ${gpu} runtime is allocated${tk.hold_warm_min ? ` and warm-protected for ${tk.hold_warm_min} min` : ''}. Jump straight into the live console below.`,
    };
  }

  if (tk.status === 'EXPIRED') {
    return {
      phase: 'expired',
      reasonTag: isZh ? '等待超时' : 'Expired',
      tone: 'neutral',
      headline: isZh
        ? `等待窗口（${tk.max_wait_min} 分钟）已结束 · 全程 0 CU 消耗`
        : `Wait window (${tk.max_wait_min}m) ended · 0 CU burned`,
      advice: isZh
        ? `本次抢卡在 ${tk.max_wait_min} 分钟窗口内共礼貌探测 ${tk.attempts} 次，未能遇到空闲 ${gpu}，已自动停止且未消耗任何算力额度。可一键重新排队。`
        : `Completed ${tk.attempts} polite probes over ${tk.max_wait_min}m without an available ${gpu}. Zero CU was consumed — you can requeue anytime.`,
    };
  }

  if (tk.status === 'CANCELLED') {
    return {
      phase: 'cancelled',
      reasonTag: isZh ? '已取消' : 'Cancelled',
      tone: 'neutral',
      headline: isZh
        ? '已手动取消排队 · 全程 0 CU 消耗'
        : 'Cancelled before allocation · 0 CU burned',
      advice: isZh
        ? '该排队请求已被主动取消，后台探测已停止，不会占用队列或产生任何算力扣费。'
        : 'This grab ticket was cancelled cleanly with zero CU burn and no running VM left behind.',
    };
  }

  if (tk.status === 'FAILED') {
    return {
      phase: 'failed',
      reasonTag: isZh ? '需要检查' : 'Action Needed',
      tone: 'coral',
      headline: isZh
        ? '遇到不可重试的配置或权限异常，已中止排队'
        : 'Stopped due to non-retriable configuration or quota error',
      advice: isZh
        ? '该错误属于权限、预算上限或无效配置类问题，继续重试不会成功。请展开下方底层诊断查看具体原因后调整配置重新提交。'
        : 'This error is permanent (e.g. API key permission, CU budget cap, or invalid target). Expand technical details below to resolve and resubmit.',
    };
  }

  if (tk.status === 'PROBING') {
    const isA100PoolSwitch =
      combined.includes('a100 80gb high_ram') ||
      combined.includes('a100 40gb standard') ||
      combined.includes('alternate pool') ||
      (combined.includes('a100') &&
        combined.includes('80gb') &&
        combined.includes('40gb') &&
        combined.includes('fallback'));
    if (isA100PoolSwitch) {
      return {
        phase: 'probing',
        reasonTag: isZh ? '双池交替' : 'Dual-pool Fallback',
        tone: 'sky',
        headline: isZh
          ? `A100 80GB / 40GB 双池自动交替探测中（第 ${Math.max(1, tk.attempts)} 轮）`
          : `Alternating A100 80GB / 40GB capacity pools (attempt #${Math.max(1, tk.attempts)})`,
        advice: isZh
          ? 'Google 将 A100 80GB（High-RAM）与 A100 40GB（Standard）放在独立容量池。遇到缺卡时 ColabHive 会在两个池之间自动交替探测，避免在单一缺货池上反复等待；若要求 >40GB 显存或开启严格锁定，则仍只等待 A100 80GB。'
          : 'Google keeps A100 80GB (High-RAM) and A100 40GB (Standard) in separate capacity pools. ColabHive alternates between them after capacity errors instead of stalling on one pool; requests requiring >40GB VRAM or strict locks still wait for A100 80GB only.',
      };
    }
    return {
      phase: 'probing',
      reasonTag: isZh ? '探测中' : 'Probing',
      tone: 'sky',
      headline: isZh
        ? `正在全池探测空闲 ${gpu} 节点（第 ${Math.max(1, tk.attempts)} 轮）…`
        : `Probing eligible pool for ${gpu} (attempt #${Math.max(1, tk.attempts)})…`,
      advice: isZh
        ? '调度器正在对空闲账号发起单飞探测（每账号最多 1 个并发探测，杜绝高频连刷触发风控）；若探测命中将立即锁定实例并保活。'
        : 'Actively probing an eligible account in single-flight mode (max 1 probe per account to stay safe). Once acquired, the GPU is locked automatically.',
    };
  }

  // Status === 'QUEUED' — classify the wait reason cleanly
  if (
    combined.includes('active high-tier') ||
    combined.includes('high-tier gpu session') ||
    combined.includes('1 per account cap')
  ) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '高配占用' : 'High-tier Busy',
      tone: 'amber',
      headline: isZh
        ? '可用账号都已持有活跃高配卡（每账号上限 1 张），等待释放后自动继续'
        : 'Eligible accounts already hold a live high-tier GPU (1 per account) — waiting for a release',
      advice: isZh
        ? 'Google 高峰期每账号最多同时持有 1 张 G4 / H100 / A100。ColabHive 会自动跳过已有活跃高配会话的账号，避免重复探测触发 412；任一账号释放高配卡或热池归还后会自动继续抢卡。'
        : 'At peak Google allows one active G4/H100/A100 per account. ColabHive automatically skips accounts that already hold a live high-tier session (avoiding redundant 412 probes) and resumes as soon as one is released or returned to the warm pool.',
    };
  }

  if (combined.includes('trying next free account immediately')) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '秒切账号' : 'Switching Account',
      tone: 'sky',
      headline: isZh
        ? '当前账号暂不可用，正在秒切下一个空闲账号…'
        : 'Switching immediately to next available account…',
      advice: isZh
        ? '刚刚探测的账号暂时无卡或受限，但池内仍有其他健康且未冷却的账号，系统正在自动无缝切换探测。'
        : 'The previous account had no slot, and another healthy uncooled account is ready — stepping to it right away.',
    };
  }

  if (
    combined.includes('target account full') ||
    combined.includes('active vms') ||
    combined.includes('max concurrent') ||
    combined.includes('concurrent vm limit') ||
    combined.includes('slot limit') ||
    combined.includes('gpu quota reached')
  ) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '并发满载' : 'Slots Full',
      tone: 'amber',
      headline: isZh
        ? '算力池账号并发已满，等待空位或热池接力'
        : 'Pool concurrency slots full — waiting for a free slot or warm handoff',
      advice: isZh
        ? '当前可用账号的并发实例数已达上限。一旦有任务释放或放回热池，系统会在 0ms 内自动唤醒队列并把卡移交给排在最前的任务；也可以在「账号池」接入新账号立即扩容。'
        : 'All eligible accounts are at their concurrent VM cap. As soon as a session finishes or returns to the warm pool, this ticket wakes in 0ms.',
    };
  }

  if (combined.includes('cooling down') || combined.includes('cooldown')) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '防封冷却' : 'Cooldown',
      tone: 'amber',
      headline: isZh
        ? '账号短时冷却中，倒计时结束自动继续探测'
        : 'Eligible accounts cooling down — auto-resuming when ready',
      advice: isZh
        ? '刚遇到临时限流或库存不足的账号会自动进入短时保护冷却，避免高频重试触发封控；冷却一结束将第一时间重新探测。'
        : 'Accounts recently hit by capacity limits enter a brief safety cooldown. Probing resumes automatically the moment the soonest cooldown clears.',
    };
  }

  if (combined.includes('paused/unavailable')) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '账号暂停' : 'Account Paused',
      tone: 'coral',
      headline: isZh
        ? '指定目标账号已暂停或不可用，等待恢复'
        : 'Pinned target account is paused or unavailable',
      advice: isZh
        ? '该任务指定了单个账号，但该账号目前处于暂停、掉线或授权过期状态。请前往「账号池」恢复该账号，或取消后改用全池自动调度。'
        : 'This ticket targets a specific account that is currently paused or offline. Re-enable it in Account Pool or cancel and use auto-routing.',
    };
  }

  if (
    combined.includes('503') ||
    combined.includes('temporarily unavailable') ||
    combined.includes('cannot currently connect') ||
    combined.includes('out of stock') ||
    combined.includes('capacity') ||
    combined.includes('resource exhausted') ||
    combined.includes('no backend') ||
    combined.includes('assignment failed') ||
    combined.includes('unavailable')
  ) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '机房缺卡' : 'No Capacity',
      tone: 'amber',
      headline: isZh
        ? `Google 机房暂时无 ${gpu} 库存，防风控退避等待中`
        : `${gpu} temporarily out of stock — polite backoff active`,
      advice: isZh
        ? `Google 机房当前 ${gpu} 放卡紧张。ColabHive 已启用多账号滑动窗口并发扫池（按代理分区轮询、12s 快速判定缺货、0 CU 消耗，仅遇真实 429 时自适应降速）；若池内有同型号显卡放回热池，将 0ms 优先接力。`
        : `Upstream ${gpu} capacity is scarce. Sliding-window multi-account probing (proxy-interleaved, 12s fast stockout detection, 0 CU burn, adaptive backoff only on real 429s) is active, with 0ms warm-pool handoffs.`,
    };
  }

  if (combined.includes('no eligible') || combined.includes('no accounts')) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '待空闲账号' : 'Awaiting Pool',
      tone: 'amber',
      headline: isZh
        ? '当前暂无符合条件的空闲账号，空位出现即自动抢卡'
        : 'No eligible idle account right now — watching for free slots',
      advice: isZh
        ? '池内目前没有同时满足硬件权限、未满载且已启用的账号。有新账号接入或现有实例释放时会自动唤醒。'
        : 'No currently enabled account matches constraints with a free slot. Enabling an account or freeing a session will trigger an immediate probe.',
    };
  }

  if (tk.attempts === 0) {
    return {
      phase: 'queued',
      reasonTag: isZh ? '排队就绪' : 'Queued',
      tone: 'amber',
      headline: isZh
        ? `已进入后台抢卡队列，准备首次探测 ${gpu}`
        : `Queued for polite ${gpu} acquisition — starting first probe`,
      advice: isZh
        ? '排队期间 0 CU 消耗。调度器结合优先级、多端公平调度（Fair-Share）与防饥饿提权机制有序抢卡，避免多个 AI Agent 同时争抢互相撞车。'
        : 'Waiting burns 0 CU. Centralized scheduling coordinates priority, cross-fleet fair-share, and anti-starvation aging across all agents.',
    };
  }

  return {
    phase: 'queued',
    reasonTag: isZh ? '礼貌等待' : 'Waiting',
    tone: 'amber',
    headline: isZh
      ? `排队等候 ${gpu} 空闲算力，后台防风控自动探测中`
      : `Waiting in polite background queue for ${gpu}`,
    advice: isZh
      ? '后台调度器正在低频礼貌探测空闲算力，全程 0 CU 消耗。一旦抢到卡或收到热池归还，将立即自动锁定并通知调用方。'
      : 'Background poller is checking politely at 0 CU burn. As soon as capacity opens or a warm card returns, it will lock automatically.',
  };
}

export function formatPriorityMeta(
  priority: GPUGrabTicket['priority'],
  isZh: boolean,
): { label: string; shortLabel: string; tone: SemanticTone } {
  if (priority === 'high') {
    return {
      label: isZh ? '高优先级 (P0)' : 'High Priority (P0)',
      shortLabel: 'P0',
      tone: 'coral',
    };
  }
  if (priority === 'low') {
    return {
      label: isZh ? '低优先级 (后台)' : 'Low Priority',
      shortLabel: isZh ? '低优' : 'Low',
      tone: 'neutral',
    };
  }
  return {
    label: isZh ? '标准优先级' : 'Normal Priority',
    shortLabel: isZh ? '标准' : 'Normal',
    tone: 'neutral',
  };
}

export function formatDurationShort(totalSeconds: number, isZh: boolean): string {
  const s = Math.max(0, Math.floor(totalSeconds));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const remS = s % 60;
  if (m < 60) {
    return remS > 0 ? `${m}m ${String(remS).padStart(2, '0')}s` : `${m}m`;
  }
  const h = Math.floor(m / 60);
  const remM = m % 60;
  return isZh ? `${h}h ${remM}m` : `${h}h ${remM}m`;
}

export function computeGrabTimingSnapshot(tk: GPUGrabTicket, nowMs: number) {
  const createdMs = Date.parse(tk.created_at);
  const expiresMs = Date.parse(tk.expires_at);
  const completedMs = tk.completed_at ? Date.parse(tk.completed_at) : NaN;
  const nextProbeMs = tk.next_probe_at ? Date.parse(tk.next_probe_at) : NaN;

  const active = isGrabTicketActive(tk);
  const endRefMs = !active && !Number.isNaN(completedMs) ? completedMs : nowMs;

  const elapsedSec = !Number.isNaN(createdMs)
    ? Math.max(0, Math.floor((endRefMs - createdMs) / 1000))
    : 0;

  const totalBudgetSec =
    !Number.isNaN(createdMs) && !Number.isNaN(expiresMs) && expiresMs > createdMs
      ? Math.max(60, Math.floor((expiresMs - createdMs) / 1000))
      : Math.max(60, (tk.max_wait_min || 30) * 60);

  const remainingBudgetSec = active
    ? !Number.isNaN(expiresMs)
      ? Math.max(0, Math.ceil((expiresMs - nowMs) / 1000))
      : Math.max(0, totalBudgetSec - elapsedSec)
    : 0;

  const budgetUsedPct = Math.min(100, Math.max(0, Math.round((elapsedSec / totalBudgetSec) * 100)));
  const budgetRemainingPct = Math.max(0, 100 - budgetUsedPct);

  let nextProbeSec = 0;
  if (tk.status === 'QUEUED') {
    if (!Number.isNaN(nextProbeMs)) {
      nextProbeSec = Math.max(0, Math.ceil((nextProbeMs - nowMs) / 1000));
    } else if (typeof tk.next_probe_in_sec === 'number' && tk.next_probe_in_sec > 0) {
      nextProbeSec = tk.next_probe_in_sec;
    }
  }

  return {
    elapsedSec,
    totalBudgetSec,
    remainingBudgetSec,
    budgetUsedPct,
    budgetRemainingPct,
    nextProbeSec,
  };
}
