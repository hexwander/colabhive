/**
 * Shared v1.2 Multi-Provider Compute Helpers (`web/src/lib/providers.ts`)
 *
 * Normalizes and formats metadata for first-class executable GPU providers
 * in ColabHive v1.2:
 *   - `colab` (Google Colab Free / Pro / Pro+ / Ultra)
 *   - `ssh`   (BYO / AutoDL / Xianyu / Lab / Home PC / rented SSH multi-GPU machines)
 */

import type {
  AcceleratorType,
  Account,
  CurrencyCode,
  ProviderType,
  RemoteGPUSlot,
  RuntimeSession,
  SubscriptionTier,
} from '../types';

export const EXECUTABLE_PROVIDERS: ReadonlySet<ProviderType> = new Set<ProviderType>([
  'colab',
  'ssh',
]);

/** Normalizes legacy/alias provider strings into canonical `ProviderType` (1:1 with Go `v11.go`). */
export function normalizeProvider(raw?: string | null): ProviderType {
  const s = (raw || '').trim().toLowerCase();
  if (!s || s === 'colab' || s === 'google' || s === 'google-colab' || s === 'google_colab') {
    return 'colab';
  }
  if (
    s === 'ssh' ||
    s === 'byo-ssh' ||
    s === 'byo_ssh' ||
    s === 'byo' ||
    s === 'generic-ssh' ||
    s === 'generic_ssh' ||
    s === 'remote-ssh' ||
    s === 'remote_ssh' ||
    s === 'custom-ssh' ||
    s === 'custom_ssh' ||
    s === 'autodl' ||
    s === 'autodl.com' ||
    s === 'xianyu'
  ) {
    return 'ssh';
  }
  return 'unknown';
}

export function getAccountProvider(acc: Account | null | undefined): ProviderType {
  return normalizeProvider(acc?.provider);
}

export function isSSHAccount(acc: Account | null | undefined): boolean {
  return getAccountProvider(acc) === 'ssh';
}

export function isLegacyUnsupportedProvider(raw?: string | null): boolean {
  return normalizeProvider(raw) === 'unknown';
}

export function isLegacyUnsupportedAccount(acc: Account | null | undefined): boolean {
  return isLegacyUnsupportedProvider(acc?.provider);
}

export function isExternalProviderAccount(acc: Account | null | undefined): boolean {
  const p = getAccountProvider(acc);
  return p === 'ssh';
}

/** True when `provider` is one of the supported executable GPU providers (`colab` or `ssh`). */
export function isExecutableProvider(raw?: string | null): boolean {
  const p = normalizeProvider(raw);
  return p === 'colab' || p === 'ssh';
}

/** True when an account health state blocks execution (covers Colab + v1.2 SSH health codes). */
export function isAccountHealthCritical(health: string | undefined | null): boolean {
  return (
    health === 'AUTH_EXPIRED' ||
    health === 'PROXY_ERROR' ||
    health === 'REVOKED_BY_USER' ||
    health === 'QUARANTINED_DENYLIST' ||
    health === 'UNREACHABLE' ||
    health === 'EXPIRED' ||
    health === 'DEPLETED'
  );
}

/**
 * True when an account belongs to a supported executable GPU provider
 * (`colab` or `ssh`) and is healthy/enabled for scheduling.
 */
export function isExecutableAccount(acc: Account): boolean {
  if (!isExecutableProvider(acc.provider)) return false;
  if (!acc.enabled) return false;
  const h = acc.health as string;
  return (
    h !== 'AUTH_EXPIRED' &&
    h !== 'REVOKED_BY_USER' &&
    h !== 'QUARANTINED_DENYLIST' &&
    h !== 'UNREACHABLE' &&
    h !== 'EXPIRED' &&
    h !== 'DEPLETED'
  );
}

/** Filters accounts belonging to any supported executable provider (including paused ones for pool display). */
export function filterSupportedPoolAccounts(accounts: Account[]): Account[] {
  return accounts.filter((a) => isExecutableProvider(a.provider));
}

/** Filters archived/legacy unsupported provider rows (e.g., RunPod/Vast.ai from older builds) so users can inspect & delete them (P1-7). */
export function filterLegacyUnsupportedAccounts(accounts: Account[]): Account[] {
  return accounts.filter((a) => isLegacyUnsupportedProvider(a.provider));
}

export function getProviderDisplayName(provider: ProviderType, zh: boolean): string {
  switch (provider) {
    case 'ssh':
      return zh ? 'SSH 显卡机器' : 'SSH GPU Machine';
    case 'unknown':
      return zh ? '历史节点（已下线）' : 'Legacy Provider (Unsupported)';
    case 'colab':
    default:
      return 'Google Colab';
  }
}

export function getProviderShortLabel(provider: ProviderType, zh: boolean): string {
  switch (provider) {
    case 'ssh':
      return zh ? 'SSH 显卡' : 'SSH GPU';
    case 'unknown':
      return zh ? '历史遗留' : 'Legacy';
    case 'colab':
    default:
      return 'Colab';
  }
}

// ============================================================================
// Live 1-Line SSH Command Extractor (`ssh -p 34567 root@host`)
// ============================================================================

export interface ParsedSSHCommand {
  host: string;
  port: number;
  user: string;
  identityFile?: string;
  inferredVendor?: string;
  jumpHostDetected?: boolean;
  valid: boolean;
}

export function inferSSHVendorFromHost(host: string | undefined): string {
  const low = (host || '').trim().toLowerCase();
  if (!low) return '';
  if (low.includes('seetacloud') || low.includes('autodl')) return 'AutoDL';
  if (low.includes('vast.ai')) return 'Vast.ai';
  if (low.includes('runpod')) return 'RunPod';
  if (
    /^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|127\.|localhost$)/.test(low) ||
    low.endsWith('.local') ||
    low.endsWith('.lan')
  ) {
    return 'Lab';
  }
  return '';
}

/**
 * Parses common 1-line SSH connect commands pasted from AutoDL, Xianyu, Vast,
 * RunPod, or terminal docs:
 *   - `ssh -p 34567 root@connect.bjb1.seetacloud.com`
 *   - `ssh -i ~/.ssh/id_ed25519 root@192.168.1.50 -p 2222`
 *   - `ssh -p34567 -o StrictHostKeyChecking=no ubuntu@gpu.lab.edu`
 *   - `ssh://root@gpu.example.com:22022`
 *   - `root@10.0.0.8:2222`
 */
export function parseSSHCommand(raw: string): ParsedSSHCommand {
  const input = (raw || '').trim();
  if (!input) {
    return { host: '', port: 22, user: 'root', valid: false };
  }

  // Handle `ssh://user@host:port` URI format
  if (/^ssh:\/\//i.test(input)) {
    try {
      const u = new URL(input);
      const host = u.hostname;
      const port = u.port ? Number(u.port) : 22;
      const user = u.username || 'root';
      if (host && Number.isInteger(port) && port >= 1 && port <= 65535) {
        return {
          host,
          port,
          user,
          inferredVendor: inferSSHVendorFromHost(host) || undefined,
          valid: true,
        };
      }
    } catch {
      // fall through to tokenizer
    }
  }

  // Tokenize whitespace-separated args, stripping surrounding quotes
  const tokens = input
    .replace(/\r?\n/g, ' ')
    .split(/\s+/)
    .map((t) => t.replace(/^['"]|['"]$/g, ''))
    .filter(Boolean);

  let port = 22;
  let user = '';
  let host = '';
  let identityFile = '';
  let jumpHostDetected = false;

  const flagsTakingValue = new Set([
    '-o',
    '-F',
    '-J',
    '-L',
    '-R',
    '-D',
    '-b',
    '-c',
    '-E',
    '-e',
    '-I',
    '-m',
    '-O',
    '-Q',
    '-S',
    '-W',
    '-w',
  ]);

  let i = 0;
  if (tokens[0]?.toLowerCase() === 'ssh') {
    i = 1;
  }

  while (i < tokens.length) {
    const tok = tokens[i];
    if (tok === '-p' && i + 1 < tokens.length) {
      const parsedPort = Number(tokens[i + 1]);
      if (Number.isInteger(parsedPort) && parsedPort >= 1 && parsedPort <= 65535) {
        port = parsedPort;
      }
      i += 2;
      continue;
    }
    if (/^-p\d+$/.test(tok)) {
      const parsedPort = Number(tok.slice(2));
      if (Number.isInteger(parsedPort) && parsedPort >= 1 && parsedPort <= 65535) {
        port = parsedPort;
      }
      i += 1;
      continue;
    }
    if (tok === '-l' && i + 1 < tokens.length) {
      user = tokens[i + 1];
      i += 2;
      continue;
    }
    if (tok === '-i' && i + 1 < tokens.length) {
      identityFile = tokens[i + 1];
      i += 2;
      continue;
    }
    if (tok.startsWith('-i') && tok.length > 2) {
      identityFile = tok.slice(2);
      i += 1;
      continue;
    }
    if (tok === '-J' || tok.startsWith('-J')) {
      jumpHostDetected = true;
      i += tok === '-J' ? 2 : 1;
      continue;
    }
    if (tok === '-o' && i + 1 < tokens.length) {
      const optVal = tokens[i + 1].toLowerCase();
      if (optVal.startsWith('proxyjump=') || optVal.startsWith('proxycommand=')) {
        jumpHostDetected = true;
      }
      i += 2;
      continue;
    }
    if (tok.startsWith('-o') && (tok.toLowerCase().includes('proxyjump=') || tok.toLowerCase().includes('proxycommand='))) {
      jumpHostDetected = true;
      i += 1;
      continue;
    }
    if (flagsTakingValue.has(tok)) {
      i += 2;
      continue;
    }
    if (tok.startsWith('-')) {
      i += 1;
      continue;
    }

    // First positional arg is `[user@]host[:port]`
    if (!host) {
      let target = tok;
      const atIdx = target.lastIndexOf('@');
      if (atIdx > 0) {
        user = user || target.slice(0, atIdx);
        target = target.slice(atIdx + 1);
      }
      // Handle `host:port` (avoid splitting raw IPv6 without brackets)
      const colonIdx = target.lastIndexOf(':');
      if (colonIdx > 0 && target.indexOf(':') === colonIdx) {
        const maybePort = Number(target.slice(colonIdx + 1));
        if (Number.isInteger(maybePort) && maybePort >= 1 && maybePort <= 65535) {
          port = maybePort;
          target = target.slice(0, colonIdx);
        }
      }
      host = target.replace(/^\[|\]$/g, '');
    }
    i += 1;
  }

  return {
    host,
    port,
    user: user || 'root',
    identityFile: identityFile || undefined,
    inferredVendor: inferSSHVendorFromHost(host) || undefined,
    jumpHostDetected: jumpHostDetected || undefined,
    valid: Boolean(host && host.length >= 2 && port >= 1 && port <= 65535),
  };
}

export function formatGBCompact(gb: number | undefined): string {
  if (gb == null || !Number.isFinite(gb) || gb <= 0) return '0G';
  if (gb >= 1024) return `${(gb / 1024).toFixed(1).replace(/\.0$/, '')}T`;
  if (gb >= 100) return `${Math.round(gb)}G`;
  return `${gb.toFixed(1).replace(/\.0$/, '')}G`;
}

export function formatSSHAuthBadge(
  meta: Account['provider_meta'] | undefined,
  zh: boolean,
): string {
  const mode = meta?.ssh_auth_mode;
  const keyName = meta?.ssh_key_name;
  if (mode === 'both') {
    return zh ? '私钥+密码' : 'Key+Pass';
  }
  if (mode === 'key') {
    if (keyName && keyName !== 'custom-key') {
      return zh ? `私钥 · ${keyName}` : `Key · ${keyName}`;
    }
    return zh ? 'SSH 私钥' : 'SSH Key';
  }
  return zh ? '密码登录' : 'Password';
}

export function formatSSHHostSpecsCompact(
  meta: Account['provider_meta'] | undefined,
  zh: boolean,
): string {
  if (!meta) return '';
  const parts: string[] = [];
  if (meta.cpu_cores && meta.cpu_cores > 0) {
    parts.push(`${meta.cpu_cores}C`);
  }
  if (meta.ram_total_gb && meta.ram_total_gb > 0) {
    if (meta.ram_free_gb != null && meta.ram_free_gb > 0) {
      parts.push(
        zh
          ? `内存剩 ${formatGBCompact(meta.ram_free_gb)}/${formatGBCompact(meta.ram_total_gb)}`
          : `RAM ${formatGBCompact(meta.ram_free_gb)}/${formatGBCompact(meta.ram_total_gb)} free`,
      );
    } else {
      parts.push(`RAM ${formatGBCompact(meta.ram_total_gb)}`);
    }
  }
  if (meta.disk_free_gb != null && meta.disk_free_gb > 0) {
    if (meta.disk_total_gb && meta.disk_total_gb > 0) {
      parts.push(
        zh
          ? `盘剩 ${formatGBCompact(meta.disk_free_gb)}/${formatGBCompact(meta.disk_total_gb)}`
          : `Disk ${formatGBCompact(meta.disk_free_gb)}/${formatGBCompact(meta.disk_total_gb)} free`,
      );
    } else {
      parts.push(zh ? `盘剩 ${formatGBCompact(meta.disk_free_gb)}` : `Disk ${formatGBCompact(meta.disk_free_gb)} free`);
    }
  }
  return parts.join(' · ');
}

// ============================================================================
// SSH Multi-GPU & Rental Expiry Formatters
// ============================================================================

export function shortenGPUModelName(rawName: string | undefined): string {
  if (!rawName) return 'GPU';
  return rawName
    .replace(/^NVIDIA\s+/i, '')
    .replace(/\bGeForce\s+/i, '')
    .replace(/\bTesla\s+/i, '')
    .replace(/-SXM[0-9]-/gi, ' ')
    .replace(/-PCIE-/gi, ' ')
    .replace(/\s+/g, ' ')
    .trim();
}

export function getSSHSlotCounts(acc: Account): {
  total: number;
  free: number;
  busy: number;
  slots: RemoteGPUSlot[];
} {
  const slots = acc.provider_meta?.gpu_slots ?? [];
  const total = Math.max(acc.provider_meta?.gpu_count ?? 0, slots.length);
  const freeFromSlots = slots.length > 0 ? slots.filter((s) => s.idle).length : undefined;
  const free =
    acc.provider_meta?.free_gpu_count != null
      ? Math.max(0, Math.min(total || acc.provider_meta.free_gpu_count, acc.provider_meta.free_gpu_count))
      : freeFromSlots ?? Math.max(0, total - (acc.active_assignments || 0));
  const busy = Math.max(0, total - free);
  return { total, free, busy, slots };
}

/** e.g. `8× A100 80G · 6/8 空闲` or `1× RTX PRO 6000 96G · 1/1 free` */
export function formatSSHGpuSummaryPill(acc: Account, zh: boolean): string {
  const { total, free, slots } = getSSHSlotCounts(acc);
  const firstSlot = slots[0];
  const rawName = firstSlot?.name || acc.provider_meta?.default_gpu_name || 'GPU';
  const shortName = shortenGPUModelName(rawName);
  const vramGb = firstSlot?.vram_total_mb ? Math.round(firstSlot.vram_total_mb / 1024) : 0;
  const hasVramInName = /\b\d+\s*gb?\b/i.test(shortName);
  const modelPart = vramGb > 0 && !hasVramInName ? `${shortName} ${vramGb}G` : shortName;

  if (total <= 0) {
    return zh ? '纯 CPU 节点 (0 GPU)' : 'CPU-only Node (0 GPUs)';
  }
  const countPrefix = `${total}× ${modelPart}`;
  return zh ? `${countPrefix} · ${free}/${total} 空闲` : `${countPrefix} · ${free}/${total} free`;
}

export interface RentalExpiryStatus {
  hasExpiry: boolean;
  expired: boolean;
  urgent: boolean; // <= 2 days or expired
  warning: boolean; // <= 7 days
  daysLeft: number;
  hoursLeft: number;
  badgeText: string;
}

export function getSSHRentalExpiryStatus(
  isoDate: string | undefined,
  zh: boolean,
): RentalExpiryStatus {
  if (!isoDate) {
    return {
      hasExpiry: false,
      expired: false,
      urgent: false,
      warning: false,
      daysLeft: Infinity,
      hoursLeft: Infinity,
      badgeText: '',
    };
  }
  const ts = Date.parse(isoDate);
  if (Number.isNaN(ts)) {
    return {
      hasExpiry: false,
      expired: false,
      urgent: false,
      warning: false,
      daysLeft: Infinity,
      hoursLeft: Infinity,
      badgeText: '',
    };
  }
  const diffMs = ts - Date.now();
  if (diffMs <= 0) {
    return {
      hasExpiry: true,
      expired: true,
      urgent: true,
      warning: true,
      daysLeft: 0,
      hoursLeft: 0,
      badgeText: zh ? '租期已到期' : 'Rental expired',
    };
  }
  const hoursLeft = Math.max(1, Math.ceil(diffMs / 3_600_000));
  const daysLeft = Math.ceil(diffMs / 86_400_000);
  if (hoursLeft < 24) {
    return {
      hasExpiry: true,
      expired: false,
      urgent: true,
      warning: true,
      daysLeft: 1,
      hoursLeft,
      badgeText: zh ? `剩 ${hoursLeft} 小时到期` : `${hoursLeft}h left`,
    };
  }
  return {
    hasExpiry: true,
    expired: false,
    urgent: daysLeft <= 2,
    warning: daysLeft <= 7,
    daysLeft,
    hoursLeft,
    badgeText: zh ? `剩 ${daysLeft} 天到期` : `${daysLeft}d left`,
  };
}

export function formatHourlyRate(
  price: number | undefined,
  currency: CurrencyCode | undefined,
  zh: boolean,
): string {
  if (price == null || !Number.isFinite(price) || price <= 0) return '';
  const sym = currency === 'CNY' ? '¥' : '$';
  return zh ? `${sym}${price.toFixed(2)}/时` : `${sym}${price.toFixed(2)}/hr`;
}

export function formatUSD(amount: number | undefined, digits = 2): string {
  const safe = Number.isFinite(amount) ? (amount as number) : 0;
  return `$${safe.toLocaleString('en-US', {
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
  })}`;
}

/** Human-friendly display name for any account across Google Colab / SSH GPU machines. */
export function getAccountPrimaryTitle(
  acc: Account,
  displayEmail: (e: string | undefined | null) => string,
): string {
  const prov = getAccountProvider(acc);
  if (prov !== 'colab') {
    if (acc.alias?.trim()) return acc.alias.trim();
    if (acc.display_name?.trim()) return acc.display_name.trim();
    if (prov === 'ssh' && acc.provider_meta?.ssh_host) {
      return `${acc.provider_meta.ssh_user || 'root'}@${acc.provider_meta.ssh_host}`;
    }
    return displayEmail(acc.email);
  }
  return acc.alias?.trim() || displayEmail(acc.email);
}

// ============================================================================
// Colab GPU Entitlement Classification (Capacity Cooldown vs True Tier Lock)
// ============================================================================

export type GPUEntitlementClassState = 'available' | 'cooldown' | 'locked';

export interface GPUEntitlementClassification {
  state: GPUEntitlementClassState;
  reason?: string;
  cooldownUntil?: string;
}

const TRANSIENT_CAPACITY_REASON_RE =
  /\b(503|412|429|timeout|timed out|deadline exceeded|cooldown|stockout|capacity|rate.?limit|too many requests|overload|probe timed out|no available backend)\b|冷却|缺卡|繁忙|资源紧张|超时|限流/i;

const RAW_INTERNAL_REASON_RE =
  /\/tun\/|http\s+\d{3}|context deadline|timed out after|eof\b|dial tcp|status=\d+|assign\b|probe\b/i;

/** True when a Colab subscription tier normally supports the given accelerator. */
export function isPlanTierEligibleForGPU(
  tier: SubscriptionTier | undefined,
  acc: AcceleratorType,
): boolean {
  if (acc === 'T4' || acc === 'CPU') return true;
  if (tier === 'AI_ULTRA' || tier === 'PRO_PLUS') return true;
  if (tier === 'PRO' || tier === 'PAYG') {
    return acc === 'L4' || acc === 'V5E1' || acc === 'V6E1' || acc === 'A100';
  }
  return false;
}

/**
 * Distinguishes temporary Colab capacity cooldown (`COOLDOWN`, `CAPACITY_UNAVAILABLE`,
 * or Pro+/Ultra transient 503/capacity/probe-timeout) from genuine plan tier
 * ineligibility (`INELIGIBLE` on Free/Pro tiers or contributor guardrails).
 */
export function classifyGPUEntitlement(
  account: Account,
  acc: AcceleratorType,
): GPUEntitlementClassification {
  const allowedGPUs = account.guardrails?.allowed_gpus ?? [];
  if (account.is_contributor && allowedGPUs.length > 0 && !allowedGPUs.includes(acc)) {
    return { state: 'locked', reason: 'contributor_guardrail' };
  }

  const ent = account.gpu_entitlements?.[acc];
  const rawStatus = String(ent?.status ?? '').toUpperCase();
  const reason = ent?.reason;
  const cooldownUntil = ent?.cooldown_until;
  const precomputedLocked = Boolean(account.gpu_equivalence?.[acc]?.locked);

  // 1. Explicit transient cooldown / capacity unavailable status
  if (rawStatus === 'COOLDOWN' || rawStatus === 'CAPACITY_UNAVAILABLE') {
    return { state: 'cooldown', reason, cooldownUntil };
  }

  // 2. Plan supports this GPU, and reason/cooldown indicates transient shortage/timeout
  const tierEligible = isPlanTierEligibleForGPU(account.subscription_tier, acc);
  const hasFutureCooldown = Boolean(cooldownUntil && Date.parse(cooldownUntil) > Date.now());
  const hasTransientReason =
    TRANSIENT_CAPACITY_REASON_RE.test(reason || '') ||
    (tierEligible && /http\s*400/i.test(reason || ''));

  if (
    tierEligible &&
    (hasTransientReason || hasFutureCooldown) &&
    (rawStatus === 'TIER_RESTRICTED' ||
      rawStatus === 'INELIGIBLE' ||
      precomputedLocked ||
      hasFutureCooldown)
  ) {
    return { state: 'cooldown', reason, cooldownUntil };
  }

  // 3. Genuine plan / tier restriction
  if (rawStatus === 'INELIGIBLE' || rawStatus === 'TIER_RESTRICTED' || precomputedLocked) {
    return { state: 'locked', reason };
  }

  return { state: 'available', reason };
}

/**
 * Turns raw Colab probe/assign error strings (e.g. `colab /tun/m/assign L4 probe
 * timed out after 28s...`) into clean, concise bilingual copy.
 */
export function formatFriendlyGpuReason(
  reason: string | undefined,
  state: GPUEntitlementClassState,
  zh: boolean,
): string | undefined {
  if (!reason && state === 'available') return undefined;
  const r = (reason || '').toLowerCase();

  if (r === 'contributor_guardrail' || r.includes('guardrail') || r.includes('contributor')) {
    return zh ? '号主未开放此型号显卡' : 'Disabled by contributor guardrails';
  }
  if (
    r.includes('probe timed out') ||
    r.includes('timed out') ||
    r.includes('timeout') ||
    r.includes('deadline exceeded') ||
    r.includes('超时')
  ) {
    return zh
      ? '机房响应超时，短暂冷却后自动恢复'
      : 'Colab probe timed out — cooling down and auto-recovering';
  }
  if (r.includes('rate limit') || r.includes('429') || r.includes('too many requests') || r.includes('限流')) {
    return zh
      ? '请求过于频繁，短暂冷却后自动恢复'
      : 'Temporarily rate-limited — recovers automatically';
  }
  if (
    r.includes('503') ||
    r.includes('412') ||
    r.includes('capacity') ||
    r.includes('stockout') ||
    r.includes('no available backend') ||
    r.includes('缺卡') ||
    r.includes('繁忙') ||
    r.includes('紧张')
  ) {
    return zh
      ? '当前区域暂时缺卡，冷却恢复中（套餐仍支持）'
      : 'Region temporarily out of capacity — cooling down (plan still eligible)';
  }
  if (state === 'cooldown' || r.includes('cooldown') || r.includes('冷却') || r.includes('http 400')) {
    return zh
      ? '当前区域暂时缺卡，冷却恢复中'
      : 'Temporarily out of capacity — cooling down';
  }
  if (r.includes('pro+') || r.includes('ultra')) {
    return zh ? '需 Colab Pro+ / AI Ultra 套餐' : 'Requires Colab Pro+ / AI Ultra plan';
  }
  if (r.includes('ineligible') || r.includes('not eligible') || r.includes('restricted')) {
    return zh ? '当前套餐暂不支持此型号显卡' : 'Not included in your current Colab plan';
  }

  if (state === 'locked') {
    if (!reason || RAW_INTERNAL_REASON_RE.test(reason)) {
      return zh ? '当前套餐暂不支持此型号显卡' : 'Not included in your current Colab plan';
    }
    return reason;
  }

  if (reason && RAW_INTERNAL_REASON_RE.test(reason)) {
    return zh ? '当前区域暂时缺卡，冷却恢复中' : 'Temporarily out of capacity — cooling down';
  }
  return reason;
}

// ============================================================================
// Scarce Flagship Colab GPU Warm Pool Helpers
// ============================================================================

export const SCARCE_WARM_POOL_GPUS: ReadonlySet<AcceleratorType> = new Set<AcceleratorType>([
  'G4',
  'H100',
  'A100',
]);

/**
 * True when a live session qualifies for the Scarce Flagship GPU Warm Pool:
 * strictly `G4` / `H100` / `A100` running on Google Colab (NEVER SSH hosts).
 */
export function isScarceColabWarmPoolEligible(sess: RuntimeSession | null | undefined): boolean {
  if (!sess) return false;
  if (sess.adopted_external) return false;
  if (sess.ssh_host || sess.external_instance_id) return false;
  if (normalizeProvider(sess.provider) !== 'colab') return false;
  if (!SCARCE_WARM_POOL_GPUS.has(sess.accelerator)) return false;
  // Mirror backend MinWarmPoolRemainingLifetime (2h): never park a VM about to hit Google's 12h/24h recycle cap.
  if (
    typeof sess.max_lifetime_sec === 'number' &&
    sess.max_lifetime_sec > 0 &&
    typeof sess.remaining_lifetime_sec === 'number' &&
    sess.remaining_lifetime_sec < 7200
  ) {
    return false;
  }
  return (
    sess.status === 'IDLE' ||
    sess.status === 'BUSY' ||
    sess.status === 'RECONNECTING' ||
    sess.status === 'ZOMBIE_ALERT'
  );
}

/** Remaining minutes for a warm-pool held session (`null` when not held or expired). */
export function getWarmPoolRemainingMin(
  untilIso: string | undefined,
  nowMs: number = Date.now(),
): number | null {
  if (!untilIso) return null;
  const ts = Date.parse(untilIso);
  if (Number.isNaN(ts)) return null;
  const diffMs = ts - nowMs;
  if (diffMs <= 0) return 0;
  return Math.max(1, Math.ceil(diffMs / 60_000));
}

export function formatWarmPoolPillLabel(
  untilIso: string | undefined,
  zh: boolean,
  nowMs: number = Date.now(),
): string {
  const mins = getWarmPoolRemainingMin(untilIso, nowMs);
  if (mins == null) {
    return zh ? '热池保活中' : 'Warm Pool';
  }
  if (mins <= 0) {
    return zh ? '热池即将释放' : 'Warm Pool · Expiring';
  }
  if (mins >= 60) {
    const h = Math.floor(mins / 60);
    const m = mins % 60;
    const span = m > 0 ? `${h}h ${m}m` : `${h}h`;
    return zh ? `热池保活中 · 剩余 ${span}` : `Warm Pool · ${span} left`;
  }
  return zh ? `热池保活中 · 剩余 ${mins}m` : `Warm Pool · ${mins}m left`;
}

export function formatLifetimeHours(sec: number | undefined): string {
  if (!sec || sec <= 0) return '0m';
  if (sec < 3600) {
    const m = Math.max(1, Math.round(sec / 60));
    return `${m}m`;
  }
  const h = sec / 3600;
  return h >= 10 ? `${Math.round(h * 10) / 10}h` : `${h.toFixed(1)}h`;
}

export function formatSessionLifetimeLabel(
  sess: RuntimeSession | null | undefined,
  zh: boolean,
): string | null {
  if (!sess || !sess.max_lifetime_sec || sess.max_lifetime_sec <= 0) return null;
  const maxH = Math.round(sess.max_lifetime_sec / 3600);
  const rem = sess.remaining_lifetime_sec ?? Math.max(0, sess.max_lifetime_sec - (sess.uptime_sec ?? 0));
  if (sess.lifetime_stage === 'CRITICAL') {
    return zh
      ? `临近 ${maxH}h 强拆 · 仅剩 ${formatLifetimeHours(rem)}`
      : `Near ${maxH}h cap · ${formatLifetimeHours(rem)} left`;
  }
  if (sess.lifetime_stage === 'EXPIRING_SOON') {
    return zh
      ? `寿命预警 · 剩余 ${formatLifetimeHours(rem)}/${maxH}h`
      : `Lifetime · ${formatLifetimeHours(rem)}/${maxH}h left`;
  }
  return zh
    ? `上限 ${maxH}h · 剩 ${formatLifetimeHours(rem)}`
    : `${maxH}h cap · ${formatLifetimeHours(rem)} left`;
}

export function formatTerminationReasonLabel(
  reason: RuntimeSession['termination_reason'] | undefined,
  zh: boolean,
): string | null {
  switch (reason) {
    case 'MAX_LIFETIME_REACHED':
      return zh ? '达 12h/24h 上限被谷歌回收' : 'Google max lifetime reached';
    case 'IDLE_TIMEOUT_RECLAIMED':
      return zh ? '空闲超时被谷歌回收' : 'Reclaimed after idle timeout';
    case 'UPSTREAM_PREEMPTED':
      return zh ? '上游算力抢占回收' : 'Preempted upstream by Google';
    case 'WARM_POOL_TTL':
      return zh ? '热池保活到期释放' : 'Warm pool TTL expired';
    case 'GUARDRAIL_PREEMPTED':
      return zh ? '触发护栏自动停止' : 'Stopped by guardrail';
    case 'IDLE_AUTO_KILL':
      return zh ? '空闲自动停表' : 'Idle auto-killed';
    case 'USER_STOPPED':
      return zh ? '已手动释放' : 'Stopped by user';
    default:
      return null;
  }
}
