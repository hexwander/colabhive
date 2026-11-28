/**
 * ColabHive v1.2 SSH GPU Onboarding, Edit & Quick-Delete Modals
 * (`web/src/components/providers/ProviderModals.tsx`)
 *
 * Includes:
 *  - `SSHConnectModal`           — Create OR edit an SSH GPU machine:
 *      • 1-line `ssh -p ... [-i key] user@host` smart parser & vendor inference
 *      • 1-click `~/.ssh/config` host import & `~/.ssh/` local key picker (desktop/local mode)
 *      • Password / Private Key (paste, file upload, drag-drop, local key, passphrase) / Both auth
 *      • Full live hardware probe: GPUs (VRAM/SM/Temp/Power/CUDA/Driver) + CPU + RAM + Disks/Mounts
 *      • 1-click "Switch to Data Disk" recommendation (e.g. `/root/autodl-tmp/.colabhive_work`)
 *      • TOFU SHA256 host key pinning & explicit re-trust workflow on OS reinstall
 *  - `DeleteAccountConfirmModal` — Crisp 2-click in-app confirmation modal (replaces `window.confirm`)
 */

import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  Check,
  CheckCircle2,
  Clock,
  Cpu,
  Eraser,
  Eye,
  EyeOff,
  FileKey2,
  HardDrive,
  KeyRound,
  Lock,
  MemoryStick,
  Server,
  ShieldAlert,
  ShieldCheck,
  Terminal,
  Trash2,
  Upload,
  Zap,
} from 'lucide-react';
import type {
  Account,
  CurrencyCode,
  LocalSSHConfigHost,
  LocalSSHDiscovery,
  ProxyConfig,
  SSHAuthMode,
  SSHConnectRequest,
  SSHProbeResult,
} from '../../types';
import { api, APIError } from '../../lib/api';
import { isoToLocalDatetimeInput, localDatetimeToIso } from '../../lib/format';
import {
  formatGBCompact,
  getAccountPrimaryTitle,
  getAccountProvider,
  parseSSHCommand,
  shortenGPUModelName,
} from '../../lib/providers';
import { useI18n } from '../../i18n';
import {
  CopyButton,
  PlatformProviderBadge,
} from '../layout/telemetryUi';
import {
  ActionButton,
  DialogModal,
  InsetWell,
  SegmentedTabs,
  StatusPill,
  Switch,
  cn,
} from '../ui/primitives';

// ============================================================================
// Helpers
// ============================================================================

function toDateInputValue(daysFromNow: number): string {
  const d = new Date(Date.now() + daysFromNow * 86_400_000);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const SSH_VENDOR_PRESETS = [
  { id: 'AutoDL', labelZh: 'AutoDL', labelEn: 'AutoDL' },
  { id: 'Vast.ai', labelZh: 'Vast.ai', labelEn: 'Vast.ai' },
  { id: 'RunPod', labelZh: 'RunPod', labelEn: 'RunPod' },
  { id: 'Xianyu', labelZh: '闲鱼 / 拼车', labelEn: 'Shared / Rental' },
  { id: 'Lab', labelZh: '实验室 / 自建', labelEn: 'Lab / Home PC' },
] as const;

// ============================================================================
// 1. SSH GPU Machine Connect & Edit Modal (`POST /api/v1/providers/ssh/probe` + `connect`)
// ============================================================================

export interface SSHConnectModalProps {
  open: boolean;
  proxies: ProxyConfig[];
  editingAccount?: Account | null;
  onClose: () => void;
  onConnected: (account: Account) => void;
}

export function SSHConnectModal({
  open,
  proxies,
  editingAccount = null,
  onClose,
  onConnected,
}: SSHConnectModalProps) {
  const { locale } = useI18n();
  const zh = locale === 'zh-CN';
  const isEditing = Boolean(editingAccount);

  const [sshCommand, setSshCommand] = useState('');
  const [host, setHost] = useState('');
  const [port, setPort] = useState('22');
  const [user, setUser] = useState('root');
  const [authMode, setAuthMode] = useState<SSHAuthMode>('password');
  const [keepExistingSecret, setKeepExistingSecret] = useState(false);
  const [keepExistingKey, setKeepExistingKey] = useState(false);
  const [keepExistingPassword, setKeepExistingPassword] = useState(false);
  const [password, setPassword] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [privateKey, setPrivateKey] = useState('');
  const [selectedLocalKeyPath, setSelectedLocalKeyPath] = useState('');
  const [uploadedKeyFileName, setUploadedKeyFileName] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [showPassphrase, setShowPassphrase] = useState(false);
  const [trustNewHostKey, setTrustNewHostKey] = useState(false);
  const [hostKeyMismatchHit, setHostKeyMismatchHit] = useState(false);
  const [expectedHostKeyFP, setExpectedHostKeyFP] = useState('');
  const [observedHostKeyFP, setObservedHostKeyFP] = useState('');
  const [needsPassphraseHint, setNeedsPassphraseHint] = useState(false);
  const [draggingKey, setDraggingKey] = useState(false);

  const [alias, setAlias] = useState('');
  const [vendor, setVendor] = useState('AutoDL');
  const [rentalExpiresLocal, setRentalExpiresLocal] = useState('');
  const [pricePerHr, setPricePerHr] = useState('');
  const [currency, setCurrency] = useState<CurrencyCode>('CNY');
  const [workDir, setWorkDir] = useState('~/.colabhive_work');
  const [proxyId, setProxyId] = useState('');
  const [notes, setNotes] = useState('');

  const [localDiscovery, setLocalDiscovery] = useState<LocalSSHDiscovery | null>(null);
  const [probing, setProbing] = useState(false);
  const [probeResult, setProbeResult] = useState<SSHProbeResult | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const fileInputRef = useRef<HTMLInputElement | null>(null);

  // Prevent accidental WebView2/browser navigation when dropping a key file outside the textarea (P2-4).
  useEffect(() => {
    if (!open || typeof window === 'undefined') return;
    const blockFileDrop = (e: DragEvent) => {
      if (e.dataTransfer?.types?.includes('Files')) {
        e.preventDefault();
      }
    };
    window.addEventListener('dragover', blockFileDrop);
    window.addEventListener('drop', blockFileDrop);
    return () => {
      window.removeEventListener('dragover', blockFileDrop);
      window.removeEventListener('drop', blockFileDrop);
    };
  }, [open]);

  // Hydrate fields whenever modal opens or editingAccount switches
  useEffect(() => {
    if (!open) return;
    setError(null);
    setProbeResult(null);
    setHostKeyMismatchHit(false);
    setExpectedHostKeyFP(editingAccount?.provider_meta?.ssh_host_key_fp || '');
    setObservedHostKeyFP('');
    setNeedsPassphraseHint(false);
    setTrustNewHostKey(false);
    setPassword('');
    setPrivateKey('');
    setPassphrase('');
    setSelectedLocalKeyPath('');
    setUploadedKeyFileName('');
    setSshCommand('');

    if (editingAccount) {
      const m = editingAccount.provider_meta;
      setHost(m?.ssh_host || '');
      setPort(String(m?.ssh_port || 22));
      setUser(m?.ssh_user || 'root');
      setAuthMode(m?.ssh_auth_mode || 'password');
      setKeepExistingSecret(true);
      setKeepExistingKey(m?.ssh_auth_mode === 'key' || m?.ssh_auth_mode === 'both');
      setKeepExistingPassword(m?.ssh_auth_mode === 'password' || m?.ssh_auth_mode === 'both');
      setAlias(editingAccount.alias || editingAccount.display_name || '');
      setVendor(m?.remote_vendor || 'SSH');
      setRentalExpiresLocal(isoToLocalDatetimeInput(m?.rental_expires_at));
      setPricePerHr(m?.cost_usd_per_hr && m.cost_usd_per_hr > 0 ? String(m.cost_usd_per_hr) : '');
      setCurrency(m?.currency || 'CNY');
      setWorkDir(m?.ssh_work_dir || '~/.colabhive_work');
      setProxyId(editingAccount.proxy_id || '');
      setNotes(editingAccount.notes || '');
      if (editingAccount.health_reason && /host\s*key|fingerprint|mismatch/i.test(editingAccount.health_reason)) {
        setHostKeyMismatchHit(true);
      }
    } else {
      setHost('');
      setPort('22');
      setUser('root');
      setAuthMode('password');
      setKeepExistingSecret(false);
      setKeepExistingKey(false);
      setKeepExistingPassword(false);
      setAlias('');
      setVendor('AutoDL');
      setRentalExpiresLocal('');
      setPricePerHr('');
      setCurrency('CNY');
      setWorkDir('~/.colabhive_work');
      setProxyId('');
      setNotes('');
    }

    // Best-effort local ~/.ssh key & config discovery (gracefully ignored in cloud mode / 403)
    let cancelled = false;
    void api
      .discoverLocalSSH()
      .then((res) => {
        if (!cancelled) setLocalDiscovery(res);
      })
      .catch(() => {
        if (!cancelled) setLocalDiscovery(null);
      });
    return () => {
      cancelled = true;
    };
  }, [open, editingAccount]);

  const parsedCmd = useMemo(() => parseSSHCommand(sshCommand), [sshCommand]);

  const handleCommandChange = (val: string) => {
    setSshCommand(val);
    setError(null);
    const parsed = parseSSHCommand(val);
    if (parsed.valid) {
      setHost(parsed.host);
      setPort(String(parsed.port));
      setUser(parsed.user);
      if (parsed.inferredVendor) {
        setVendor(parsed.inferredVendor);
      }
      if (parsed.identityFile) {
        setAuthMode('key');
        setKeepExistingSecret(false);
        const base = parsed.identityFile.split(/[\\/]/).pop() || '';
        const matched = localDiscovery?.keys.find(
          (k) => k.name === base || k.display_path === parsed.identityFile,
        );
        if (matched) {
          setSelectedLocalKeyPath(matched.display_path);
          setPrivateKey('');
        }
      }
      setProbeResult(null);
    }
  };

  const applyConfigHost = (ch: LocalSSHConfigHost) => {
    setHost(ch.host);
    setPort(String(ch.port || 22));
    setUser(ch.user || 'root');
    setSshCommand(`ssh -p ${ch.port || 22} ${ch.user || 'root'}@${ch.host}`);
    if (!alias.trim()) {
      setAlias(ch.alias);
    }
    if (ch.matched_key_name) {
      setAuthMode('key');
      setKeepExistingSecret(false);
      setSelectedLocalKeyPath(`~/.ssh/${ch.matched_key_name}`);
      setPrivateKey('');
      setUploadedKeyFileName('');
    }
    setProbeResult(null);
    setError(null);
  };

  const loadKeyFromFile = (file: File) => {
    if (file.name.toLowerCase().endsWith('.pub')) {
      setError(
        zh
          ? '检测到公钥文件 (.pub)，请选择不含 .pub 后缀的私钥文件（如 id_ed25519 或 *.pem）'
          : 'Public key (.pub) detected — please select your private key file (e.g. id_ed25519 or *.pem)',
      );
      return;
    }
    if (file.size > 64 * 1024) {
      setError(zh ? '私钥文件超过 64 KB，请确认选择了正确的 PEM/OpenSSH 私钥文件' : 'Key file exceeds 64 KB — please select a valid PEM/OpenSSH private key');
      return;
    }
    const reader = new FileReader();
    reader.onerror = () => {
      setError(
        zh
          ? `无法读取密钥文件「${file.name}」，请检查文件权限或直接粘贴私钥内容`
          : `Failed to read key file "${file.name}" — check permissions or paste key contents directly`,
      );
    };
    reader.onload = () => {
      const text = typeof reader.result === 'string' ? reader.result : '';
      const trimmed = text.trim();
      if (trimmed.startsWith('PuTTY-User-Key-File-')) {
        setError(
          zh
            ? '检测到 PuTTY (.ppk) 格式，请先在 PuTTYgen 中选择 Conversions → Export OpenSSH key 导出后再导入'
            : 'PuTTY .ppk detected — please export as OpenSSH key in PuTTYgen first',
        );
        return;
      }
      if (/^(ssh-(ed25519|rsa|dss)|ecdsa-sha2-nistp\d+|sk-ssh-)\s+/i.test(trimmed)) {
        setError(
          zh
            ? '粘贴/导入的是 SSH 公钥内容，请提供以 -----BEGIN ... PRIVATE KEY----- 开头的私钥文件'
            : 'Public key detected — please provide a private key starting with -----BEGIN ... PRIVATE KEY-----',
        );
        return;
      }
      setPrivateKey(text);
      setSelectedLocalKeyPath('');
      setUploadedKeyFileName(file.name);
      setKeepExistingSecret(false);
      setKeepExistingKey(false);
      setError(null);
      setNeedsPassphraseHint(false);
    };
    reader.readAsText(file);
  };

  const buildPayload = (overrideWorkDir?: string): SSHConnectRequest => {
    const trimmedHost = host.trim();
    const portNum = Number(port) || 22;
    const priceNum = Number(pricePerHr);
    const effectiveWorkDir = (overrideWorkDir ?? workDir).trim() || '~/.colabhive_work';
    const useKeepKey = isEditing && (keepExistingSecret || (authMode === 'both' && keepExistingKey));
    const useKeepPass = isEditing && (keepExistingSecret || (authMode === 'both' && keepExistingPassword));
    const sendKey = !useKeepKey && (authMode === 'key' || authMode === 'both');
    const sendPass = !useKeepPass && (authMode === 'password' || authMode === 'both');
    const trimmedAlias = alias.trim();
    const trimmedNotes = notes.trim();
    const parsedExpiry = localDatetimeToIso(rentalExpiresLocal);

    // Pin to the exact observed new fingerprint when trusting a host-key rotation (eliminates TOCTOU, P2-1).
    const pinnedExpectedFP = trustNewHostKey
      ? observedHostKeyFP || (probeResult?.reachable ? probeResult.host_key_fp : undefined)
      : probeResult?.reachable
        ? probeResult.host_key_fp
        : undefined;

    return {
      account_id: editingAccount?.id || undefined,
      ssh_command: trimmedHost ? undefined : sshCommand.trim() || undefined,
      host: trimmedHost || undefined,
      port: portNum,
      user: user.trim() || 'root',
      auth_mode: keepExistingSecret ? undefined : authMode,
      password: sendPass && password ? password : undefined,
      private_key: sendKey && privateKey.trim() ? privateKey.trim() : undefined,
      private_key_path:
        sendKey && !privateKey.trim() && selectedLocalKeyPath ? selectedLocalKeyPath : undefined,
      private_key_passphrase: sendKey && passphrase ? passphrase : undefined,
      keep_existing_secret: isEditing && keepExistingSecret ? true : undefined,
      keep_existing_key: isEditing && !keepExistingSecret && authMode === 'both' && keepExistingKey ? true : undefined,
      keep_existing_password:
        isEditing && !keepExistingSecret && authMode === 'both' && keepExistingPassword ? true : undefined,
      trust_new_host_key: trustNewHostKey ? true : undefined,
      alias: trimmedAlias || undefined,
      clear_alias: isEditing && !trimmedAlias ? true : undefined,
      notes: trimmedNotes || undefined,
      clear_notes: isEditing && !trimmedNotes ? true : undefined,
      remote_vendor: vendor.trim() || undefined,
      rental_expires_at: parsedExpiry,
      clear_rental_expires_at: isEditing && !parsedExpiry ? true : undefined,
      price_per_hr: Number.isFinite(priceNum) && priceNum > 0 ? priceNum : undefined,
      currency,
      work_dir: effectiveWorkDir,
      proxy_id: proxyId || undefined,
      clear_proxy: isEditing && !proxyId ? true : undefined,
      expected_host_key_fp: pinnedExpectedFP || undefined,
    };
  };

  const hasKeyInput = Boolean(privateKey.trim() || selectedLocalKeyPath);
  const hasValidAuth =
    (isEditing && keepExistingSecret) ||
    (authMode === 'password' && Boolean(password)) ||
    (authMode === 'key' && hasKeyInput) ||
    (authMode === 'both' &&
      (hasKeyInput ||
        Boolean(password) ||
        (isEditing && (keepExistingKey || keepExistingPassword))));

  const canAttempt = Boolean(host.trim() || parsedCmd.valid) && hasValidAuth;

  const ingestHostKeyMismatchFromError = (err: unknown) => {
    if (err instanceof APIError && err.details && typeof err.details === 'object') {
      const details = err.details as { probe?: SSHProbeResult };
      if (details.probe) {
        setProbeResult(details.probe);
        if (details.probe.host_key_changed) {
          setHostKeyMismatchHit(true);
        }
        if (details.probe.expected_host_key_fp) {
          setExpectedHostKeyFP(details.probe.expected_host_key_fp);
        }
        if (details.probe.host_key_fp) {
          setObservedHostKeyFP(details.probe.host_key_fp);
        }
      }
    }
  };

  const formatFriendlySSHError = (rawMsg: string): string => {
    const low = rawMsg.toLowerCase();
    if (low.includes('passphrase')) {
      setNeedsPassphraseHint(true);
      if (low.includes('incorrect')) {
        return zh ? '私钥口令 (Passphrase) 错误，请核对后重试。' : 'Incorrect private key passphrase.';
      }
      return zh
        ? '该 SSH 私钥已加密，请在下方填写私钥口令 (Passphrase) 后再试。'
        : 'This private key is encrypted — please enter its passphrase below.';
    }
    if (low.includes('putty') || low.includes('.ppk')) {
      return zh
        ? '暂不支持直接导入 PuTTY .ppk 文件，请先用 PuTTYgen 导出为 OpenSSH 私钥格式。'
        : 'PuTTY .ppk files must be exported to OpenSSH format via PuTTYgen first.';
    }
    if (low.includes('host key') && low.includes('mismatch')) {
      setHostKeyMismatchHit(true);
      return zh
        ? '远端主机 SSH 指纹与上次记录不一致（常见于重装系统或更换镜像）。若确认无误，请勾选下方「信任新主机指纹」后重试。'
        : 'Remote SSH host key fingerprint changed (common after OS reinstall). Check "Trust new host key" below if expected.';
    }
    if (low.includes('unable to authenticate') || low.includes('no supported methods remain')) {
      return zh
        ? 'SSH 认证被拒绝：请核对用户名、密码或私钥是否与远端 authorized_keys 匹配（部分机器需要切换「密钥登录」或「密钥 + 密码」）。'
        : 'SSH authentication rejected — check username, password, or private key (try switching Password / Private Key / Both).';
    }
    return rawMsg;
  };

  const handleProbe = async (overrideWorkDir?: string) => {
    if (!host.trim() && !parsedCmd.valid) {
      setError(
        zh
          ? '请先粘贴一行 SSH 命令（如 ssh -p 34567 root@host）或填写主机地址'
          : 'Paste a 1-line SSH command (e.g. ssh -p 34567 root@host) or enter a host first',
      );
      return;
    }
    setProbing(true);
    setError(null);
    setHostKeyMismatchHit(false);
    setNeedsPassphraseHint(false);
    try {
      const res = await api.probeSSHNode(buildPayload(overrideWorkDir));
      setProbeResult(res);
      if (res.needs_passphrase) {
        setNeedsPassphraseHint(true);
      }
      if (res.host_key_changed) {
        setHostKeyMismatchHit(true);
        if (res.expected_host_key_fp) setExpectedHostKeyFP(res.expected_host_key_fp);
        if (res.host_key_fp) setObservedHostKeyFP(res.host_key_fp);
      }
      if (!res.reachable) {
        setError(formatFriendlySSHError(res.error || (zh ? '无法连接到该 SSH 节点' : 'Could not reach SSH host')));
      } else {
        if (res.host_key_fp) setObservedHostKeyFP(res.host_key_fp);
        if (res.host && !host.trim()) setHost(res.host);
        if (res.port) setPort(String(res.port));
        if (res.user) setUser(res.user);
        if (!alias.trim() && res.gpus && res.gpus.length > 0) {
          const shortGpu = shortenGPUModelName(res.gpus[0].name);
          setAlias(`${vendor || 'SSH'} ${res.gpus.length}× ${shortGpu}`);
        } else if (!alias.trim() && res.hostname) {
          setAlias(`${vendor || 'SSH'} ${res.hostname}`);
        }
      }
    } catch (err) {
      setProbeResult(null);
      ingestHostKeyMismatchFromError(err);
      const raw = err instanceof Error ? err.message : zh ? 'SSH 探测失败' : 'SSH probe failed';
      setError(formatFriendlySSHError(raw));
    } finally {
      setProbing(false);
    }
  };

  const handleSave = async () => {
    if (!canAttempt) {
      setError(
        zh
          ? '请填写完整主机地址与登录密码 / SSH 私钥'
          : 'Please enter the SSH host and password or private key',
      );
      return;
    }
    setSaving(true);
    setError(null);
    try {
      const acct = await api.connectSSHNode(buildPayload());
      onConnected(acct);
      onClose();
    } catch (err) {
      ingestHostKeyMismatchFromError(err);
      const raw = err instanceof Error ? err.message : zh ? '保存 SSH 节点失败' : 'Failed to save SSH node';
      setError(formatFriendlySSHError(raw));
    } finally {
      setSaving(false);
    }
  };

  const ramUsedPct =
    probeResult && probeResult.ram_total_gb && probeResult.ram_total_gb > 0
      ? Math.min(100, Math.round(((probeResult.ram_used_gb ?? 0) / probeResult.ram_total_gb) * 100))
      : 0;
  const diskUsedPct =
    probeResult && probeResult.disk_total_gb && probeResult.disk_total_gb > 0
      ? Math.min(100, Math.round(((probeResult.disk_used_gb ?? 0) / probeResult.disk_total_gb) * 100))
      : 0;
  const showRecommendedWorkDir =
    Boolean(probeResult?.recommended_work_dir) &&
    probeResult!.recommended_work_dir !== workDir.trim();

  return (
    <DialogModal
      open={open}
      onClose={onClose}
      preventClose={probing || saving}
      size="2xl"
      icon={<Server />}
      title={
        isEditing
          ? zh
            ? `编辑 SSH 机器 · ${editingAccount?.alias || editingAccount?.provider_meta?.ssh_host || ''}`
            : `Edit SSH Machine · ${editingAccount?.alias || editingAccount?.provider_meta?.ssh_host || ''}`
          : zh
            ? '接入 SSH 显卡机器（AutoDL / 云租机 / 实验室）'
            : 'Connect SSH GPU Machine (AutoDL / Cloud SSH / Lab)'
      }
      subtitle={
        isEditing
          ? zh
            ? '支持更新端口、切换密码/私钥认证、更换数据盘工作目录或信任重装后的新主机指纹；保存前自动实时探测最新硬件余量。'
            : 'Update host/port, rotate password or private key, switch data-disk workdir, or re-trust a rotated host key with live probing.'
          : zh
            ? '支持密码登录、PEM 私钥粘贴、文件导入与本机 ~/.ssh 密钥一键选用；自动实时探测 GPU、CPU、内存与各磁盘分区剩余容量。'
            : 'Supports password, pasted/uploaded PEM keys, and local ~/.ssh keys & config; live-probes GPUs, CPU, RAM, and disk mounts.'
      }
      className="space-y-4"
      footer={
        <div className="flex flex-wrap items-center justify-between gap-2 w-full">
          <span className="inline-flex items-center gap-1.5 text-[11.5px] text-fg-muted">
            <ShieldCheck className="w-3.5 h-3.5 text-[var(--emerald-text)] shrink-0" />
            {zh
              ? '密码与私钥经 AES-256-GCM 加密保存在本机，永不明文落盘'
              : 'Password & keys encrypted locally via AES-256-GCM · Never stored in plaintext'}
          </span>
          <div className="flex items-center gap-2">
            <ActionButton variant="ghost" onClick={onClose} disabled={saving || probing}>
              {zh ? '取消' : 'Cancel'}
            </ActionButton>
            <ActionButton
              variant="secondary"
              icon={<Terminal />}
              loading={probing}
              disabled={saving || !canAttempt}
              onClick={() => void handleProbe()}
            >
              {zh ? '测试连通并探测全机配置' : 'Test & Probe Hardware'}
            </ActionButton>
            <ActionButton
              variant="primary"
              icon={<Check />}
              loading={saving}
              disabled={probing || !canAttempt}
              onClick={() => void handleSave()}
            >
              {isEditing
                ? zh
                  ? '保存并刷新配置'
                  : 'Save & Re-Probe'
                : zh
                  ? '确认保存到算力池'
                  : 'Save to Pool'}
            </ActionButton>
          </div>
        </div>
      }
    >
      {error && (
        <div
          role="alert"
          className="rounded-xl border px-3.5 py-2.5 text-[12.5px] flex items-start gap-2"
          style={{
            backgroundColor: 'var(--coral-soft)',
            borderColor: 'var(--coral-border)',
            color: 'var(--coral-text)',
          }}
        >
          <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
          <span className="leading-relaxed">{error}</span>
        </div>
      )}

      {/* Optional Host Key Changed Explicit Re-Trust Guardrail with Old vs New FP (P2-1) */}
      {(hostKeyMismatchHit || trustNewHostKey) && (
        <div
          className="rounded-xl border px-3.5 py-2.5 text-[12px] space-y-2"
          style={{
            backgroundColor: 'var(--amber-soft)',
            borderColor: 'var(--amber-border)',
            color: 'var(--amber-text)',
          }}
        >
          <div className="flex items-center justify-between gap-3">
            <div className="flex items-start gap-2 min-w-0">
              <ShieldAlert className="w-4 h-4 shrink-0 mt-0.5" />
              <div className="space-y-0.5">
                <div className="font-semibold">
                  {zh ? '远端主机指纹已变更 (TOFU 保护拦截)' : 'Remote Host Key Changed (TOFU Protection)'}
                </div>
                <p className="text-[11.5px] opacity-90">
                  {zh
                    ? '请核对下方新旧指纹后再开启信任；保存时将严格钉扎到本次观测到的新指纹。'
                    : 'Compare old and observed fingerprints below before trusting; saving pins strictly to the observed new fingerprint.'}
                </p>
              </div>
            </div>
            <Switch
              checked={trustNewHostKey}
              onChange={setTrustNewHostKey}
              label={zh ? '信任新主机指纹' : 'Trust new host key'}
            />
          </div>
          {(expectedHostKeyFP || observedHostKeyFP) && (
            <div className="rounded-lg bg-black/[0.06] dark:bg-white/[0.06] px-2.5 py-1.5 space-y-1 text-[11px] ch-num">
              {expectedHostKeyFP && (
                <div className="flex items-center justify-between gap-2">
                  <span className="opacity-80 shrink-0">{zh ? '原记录指纹:' : 'Expected FP:'}</span>
                  <span className="truncate font-mono" title={expectedHostKeyFP}>{expectedHostKeyFP}</span>
                </div>
              )}
              {observedHostKeyFP && (
                <div className="flex items-center justify-between gap-2">
                  <span className="font-semibold shrink-0">{zh ? '观测新指纹:' : 'Observed FP:'}</span>
                  <span className="inline-flex items-center gap-1 min-w-0">
                    <span className="truncate font-mono font-semibold" title={observedHostKeyFP}>
                      {observedHostKeyFP}
                    </span>
                    <CopyButton text={observedHostKeyFP} label={zh ? '复制新指纹' : 'Copy new FP'} />
                  </span>
                </div>
              )}
            </div>
          )}
        </div>
      )}

      {/* 1. One-Line SSH Quick Paste + Local ~/.ssh/config Quick Import */}
      <InsetWell
        padding="sm"
        label={
          <span className="inline-flex items-center gap-1.5">
            <Zap className="w-3.5 h-3.5 text-[var(--emerald-text)]" />
            {zh ? '1 行 SSH 命令智能粘贴（支持 -p / -i / ssh:// 自动拆解）' : '1-Line SSH Command Quick Paste (-p / -i / ssh://)'}
          </span>
        }
        headerRight={
          parsedCmd.valid ? (
            <StatusPill tone="emerald" size="xs" mono icon={<Check />}>
              {`${parsedCmd.user}@${parsedCmd.host}:${parsedCmd.port}`}
            </StatusPill>
          ) : null
        }
        className="space-y-2.5"
      >
        {localDiscovery && localDiscovery.config_hosts.length > 0 && !isEditing && (
          <div className="flex flex-wrap items-center gap-1.5 pb-1">
            <span className="text-[11px] font-medium text-fg-muted">
              {zh ? '从本机 ~/.ssh/config 导入：' : 'Import from ~/.ssh/config:'}
            </span>
            {localDiscovery.config_hosts.slice(0, 8).map((ch) => (
              <button
                key={`${ch.alias}-${ch.host}-${ch.port}`}
                type="button"
                onClick={() => applyConfigHost(ch)}
                className="inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] ch-num font-medium bg-surface-2 border border-line text-fg-secondary hover:text-fg hover:border-line-strong transition-colors cursor-pointer"
                title={`${ch.user}@${ch.host}:${ch.port}${ch.matched_key_name ? ` (${ch.matched_key_name})` : ''}`}
              >
                <Terminal className="w-3 h-3 text-[var(--emerald-text)]" />
                <span>{ch.alias}</span>
                {ch.matched_key_name && <KeyRound className="w-2.5 h-2.5 text-fg-muted" />}
              </button>
            ))}
          </div>
        )}

        <input
          type="text"
          value={sshCommand}
          onChange={(e) => handleCommandChange(e.target.value)}
          placeholder={
            zh
              ? '例如：ssh -p 34567 root@connect.bjb1.seetacloud.com 或 ssh -i ~/.ssh/id_ed25519 ubuntu@10.0.0.8'
              : 'e.g.: ssh -p 34567 root@connect.bjb1.seetacloud.com or ssh -i ~/.ssh/id_ed25519 ubuntu@10.0.0.8'
          }
          spellCheck={false}
          className="ui-input ch-num w-full text-[12.5px]"
        />
        {parsedCmd.jumpHostDetected && (
          <div
            className="rounded-lg border px-2.5 py-1.5 text-[11.5px] flex items-center gap-2"
            style={{
              backgroundColor: 'var(--amber-soft)',
              borderColor: 'var(--amber-border)',
              color: 'var(--amber-text)',
            }}
          >
            <AlertCircle className="w-3.5 h-3.5 shrink-0" />
            <span>
              {zh
                ? '检测到跳板机参数 (-J / ProxyJump / ProxyCommand)：暂不支持内置跳板机直连，请改用 SOCKS5/HTTP 出口代理或本机端口转发。'
                : 'Jump-host flag (-J / ProxyJump / ProxyCommand) detected: not directly supported — use an outbound proxy or local port forward instead.'}
            </span>
          </div>
        )}

        <div className="grid grid-cols-1 sm:grid-cols-12 gap-2.5">
          <div className="sm:col-span-6 space-y-1">
            <label htmlFor="ssh-host" className="block text-[11.5px] font-medium text-fg-secondary">
              {zh ? '主机地址 (Host / IP)' : 'Host / IP'}
            </label>
            <input
              id="ssh-host"
              type="text"
              value={host}
              onChange={(e) => {
                setHost(e.target.value);
                setSshCommand('');
                setProbeResult(null);
              }}
              placeholder="connect.bjb1.seetacloud.com"
              spellCheck={false}
              className="ui-input ch-num w-full"
            />
          </div>
          <div className="sm:col-span-3 space-y-1">
            <label htmlFor="ssh-port" className="block text-[11.5px] font-medium text-fg-secondary">
              {zh ? '端口 (Port)' : 'Port'}
            </label>
            <input
              id="ssh-port"
              type="number"
              min={1}
              max={65535}
              value={port}
              onChange={(e) => {
                setPort(e.target.value);
                setSshCommand('');
                setProbeResult(null);
              }}
              className="ui-input ch-num w-full"
            />
          </div>
          <div className="sm:col-span-3 space-y-1">
            <label htmlFor="ssh-user" className="block text-[11.5px] font-medium text-fg-secondary">
              {zh ? '用户名 (User)' : 'Username'}
            </label>
            <input
              id="ssh-user"
              type="text"
              value={user}
              onChange={(e) => {
                setUser(e.target.value);
                setSshCommand('');
                setProbeResult(null);
              }}
              placeholder="root"
              spellCheck={false}
              className="ui-input ch-num w-full"
            />
          </div>
        </div>
      </InsetWell>

      {/* 2. Authentication (Password / Private Key / Key + Password) */}
      <InsetWell
        padding="sm"
        label={zh ? '登录认证方式（支持密码 / 私钥文件 / 本机 ~/.ssh 密钥 / 双重兜底）' : 'Authentication (Password / Key / Local ~/.ssh / Both)'}
        headerRight={
          !keepExistingSecret ? (
            <SegmentedTabs<SSHAuthMode>
              size="sm"
              value={authMode}
              onChange={(next) => {
                setAuthMode(next);
                setError(null);
                setNeedsPassphraseHint(false);
              }}
              options={[
                { value: 'password', label: zh ? '密码登录' : 'Password' },
                { value: 'key', label: zh ? 'SSH 私钥' : 'Private Key' },
                { value: 'both', label: zh ? '密钥+密码' : 'Key + Pass' },
              ]}
            />
          ) : (
            <StatusPill tone="emerald" size="xs" icon={<Lock />}>
              {zh ? '已使用保险箱凭证' : 'Using Vault Secret'}
            </StatusPill>
          )
        }
        className="space-y-3"
      >
        {isEditing && (
          <div className="flex items-center justify-between gap-3 rounded-xl border border-line-faint bg-surface-2/70 px-3 py-2">
            <div className="min-w-0">
              <div className="text-[12px] font-semibold text-fg">
                {zh ? '保留现有密码 / 私钥不变' : 'Keep existing password / private key'}
              </div>
              <div className="text-[11px] text-fg-muted">
                {zh
                  ? '关闭此开关可更换密码、切换私钥认证或重新导入密钥文件'
                  : 'Turn off to rotate password, switch auth mode, or import a new SSH key'}
              </div>
            </div>
            <Switch
              checked={keepExistingSecret}
              onChange={(checked) => {
                setKeepExistingSecret(checked);
                setError(null);
              }}
              label={zh ? '保留现有凭证' : 'Keep existing credentials'}
            />
          </div>
        )}

        {isEditing && !keepExistingSecret && authMode === 'both' && (
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
            <div className="flex items-center justify-between gap-2 rounded-xl border border-line-faint bg-surface-2/60 px-3 py-1.5">
              <span className="text-[11.5px] font-medium text-fg-secondary">
                {zh ? '保留现有私钥（仅换密码）' : 'Keep existing key'}
              </span>
              <Switch
                checked={keepExistingKey}
                onChange={setKeepExistingKey}
                label={zh ? '保留现有私钥' : 'Keep existing key'}
              />
            </div>
            <div className="flex items-center justify-between gap-2 rounded-xl border border-line-faint bg-surface-2/60 px-3 py-1.5">
              <span className="text-[11.5px] font-medium text-fg-secondary">
                {zh ? '保留现有密码（仅换私钥）' : 'Keep existing password'}
              </span>
              <Switch
                checked={keepExistingPassword}
                onChange={setKeepExistingPassword}
                label={zh ? '保留现有密码' : 'Keep existing password'}
              />
            </div>
          </div>
        )}

        {!keepExistingSecret &&
          (authMode === 'key' || (authMode === 'both' && !keepExistingKey)) && (
          <div className="space-y-2.5">
            {/* Local ~/.ssh Key Discovery Chips */}
            {localDiscovery && localDiscovery.keys.length > 0 && (
              <div className="space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-[11.5px] font-medium text-fg-secondary inline-flex items-center gap-1.5">
                    <KeyRound className="w-3.5 h-3.5 text-[var(--emerald-text)]" />
                    {zh ? '一键选用本机 ~/.ssh 密钥（仅后台加密读取，不暴露明文）' : 'Pick from local ~/.ssh keys (read securely into vault)'}
                  </span>
                  {selectedLocalKeyPath && (
                    <button
                      type="button"
                      onClick={() => setSelectedLocalKeyPath('')}
                      className="text-[11px] text-fg-muted hover:text-fg underline cursor-pointer bg-transparent border-0 p-0"
                    >
                      {zh ? '改用手动粘贴' : 'Switch to paste'}
                    </button>
                  )}
                </div>
                <div className="flex flex-wrap items-center gap-1.5">
                  {localDiscovery.keys.map((k) => {
                    const active = selectedLocalKeyPath === k.display_path && !privateKey.trim();
                    return (
                      <button
                        key={k.name}
                        type="button"
                        onClick={() => {
                          setSelectedLocalKeyPath(active ? '' : k.display_path);
                          if (!active) {
                            setPrivateKey('');
                            setUploadedKeyFileName('');
                          }
                          setNeedsPassphraseHint(k.encrypted && !active);
                          setError(null);
                        }}
                        className={cn(
                          'inline-flex items-center gap-1.5 rounded-xl px-2.5 py-1 text-[11.5px] ch-num font-medium border transition-colors cursor-pointer',
                          active
                            ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                            : 'bg-surface-2 text-fg-secondary border-line hover:text-fg hover:border-line-strong',
                        )}
                        title={k.fingerprint ? `${k.display_path} · ${k.fingerprint}` : k.display_path}
                      >
                        <FileKey2 className="w-3.5 h-3.5 shrink-0" />
                        <span>{k.name}</span>
                        {k.key_type && (
                          <span className="opacity-75 text-[10px] uppercase">{k.key_type}</span>
                        )}
                        {k.encrypted && (
                          <Lock className="w-3 h-3 shrink-0 opacity-85" aria-label="Encrypted" />
                        )}
                      </button>
                    );
                  })}
                </div>
              </div>
            )}

            {/* Paste or Upload/Drag-Drop PEM Key */}
            <div className="space-y-1">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label htmlFor="ssh-key" className="text-[11.5px] font-medium text-fg-secondary">
                  {selectedLocalKeyPath && !privateKey.trim()
                    ? zh
                      ? `已选本机密钥：${selectedLocalKeyPath}（也可直接粘贴/拖入新密钥覆盖）`
                      : `Selected local key: ${selectedLocalKeyPath} (or paste/drop to override)`
                    : zh
                      ? 'PEM / OpenSSH 私钥内容（支持 Ed25519 / RSA / ECDSA，可直接拖入文件）'
                      : 'PEM / OpenSSH Private Key (Ed25519 / RSA / ECDSA · drag & drop supported)'}
                </label>
                <div className="flex items-center gap-2">
                  {uploadedKeyFileName && (
                    <StatusPill tone="sky" size="xs" mono>
                      {uploadedKeyFileName}
                    </StatusPill>
                  )}
                  <input
                    ref={fileInputRef}
                    type="file"
                    accept=".pem,.key,.openssh,.txt"
                    className="hidden"
                    onChange={(e) => {
                      const f = e.target.files?.[0];
                      if (f) loadKeyFromFile(f);
                      e.target.value = '';
                    }}
                  />
                  <button
                    type="button"
                    onClick={() => fileInputRef.current?.click()}
                    className="inline-flex items-center gap-1 rounded-lg px-2 py-0.5 text-[11px] font-semibold bg-surface-2 border border-line text-fg-secondary hover:text-fg hover:border-line-strong transition-colors cursor-pointer"
                  >
                    <Upload className="w-3 h-3" />
                    <span>{zh ? '选择私钥文件' : 'Load Key File'}</span>
                  </button>
                </div>
              </div>
              <textarea
                id="ssh-key"
                rows={3}
                value={privateKey}
                onChange={(e) => {
                  setPrivateKey(e.target.value);
                  if (e.target.value.trim()) {
                    setSelectedLocalKeyPath('');
                  }
                  setNeedsPassphraseHint(false);
                }}
                onDragOver={(e) => {
                  e.preventDefault();
                  setDraggingKey(true);
                }}
                onDragLeave={() => setDraggingKey(false)}
                onDrop={(e) => {
                  e.preventDefault();
                  setDraggingKey(false);
                  const f = e.dataTransfer.files?.[0];
                  if (f) loadKeyFromFile(f);
                }}
                placeholder={
                  selectedLocalKeyPath
                    ? zh
                      ? `留空将直接使用本机密钥 ${selectedLocalKeyPath}`
                      : `Leave blank to use ${selectedLocalKeyPath}`
                    : '-----BEGIN OPENSSH PRIVATE KEY-----\n...（可直接拖拽 .pem / id_ed25519 文件到此处）'
                }
                spellCheck={false}
                className={cn(
                  'ui-input ch-num w-full text-[11.5px] py-2 font-mono transition-colors',
                  draggingKey && 'ring-2 ring-[var(--emerald)] border-[var(--emerald)]',
                )}
              />
            </div>

            <div className="space-y-1">
              <label
                htmlFor="ssh-passphrase"
                className={cn(
                  'block text-[11.5px] font-medium',
                  needsPassphraseHint ? 'text-[var(--amber-text)] font-semibold' : 'text-fg-secondary',
                )}
              >
                {needsPassphraseHint
                  ? zh
                    ? '🔑 此私钥已加密，请输入私钥口令 (Passphrase)'
                    : '🔑 Encrypted key — enter Passphrase'
                  : zh
                    ? '私钥口令 Passphrase（未加密私钥可留空）'
                    : 'Key Passphrase (optional if unencrypted)'}
              </label>
              <div className="relative">
                <input
                  id="ssh-passphrase"
                  type={showPassphrase ? 'text' : 'password'}
                  value={passphrase}
                  onChange={(e) => setPassphrase(e.target.value)}
                  placeholder={zh ? '私钥加密口令（可选）' : 'Optional passphrase'}
                  autoComplete="off"
                  className={cn(
                    'ui-input ch-num w-full pr-9',
                    needsPassphraseHint && 'border-[var(--amber)] ring-1 ring-[var(--amber)]',
                  )}
                />
                <button
                  type="button"
                  onClick={() => setShowPassphrase((v) => !v)}
                  aria-label={showPassphrase ? (zh ? '隐藏口令' : 'Hide passphrase') : zh ? '显示口令' : 'Show passphrase'}
                  className="absolute right-2 top-1/2 -translate-y-1/2 inline-flex items-center justify-center w-6 h-6 rounded text-fg-muted hover:text-fg cursor-pointer bg-transparent border-0"
                >
                  {showPassphrase ? <EyeOff className="w-3.5 h-3.5" /> : <Eye className="w-3.5 h-3.5" />}
                </button>
              </div>
            </div>
          </div>
        )}

        {!keepExistingSecret &&
          (authMode === 'password' || (authMode === 'both' && !keepExistingPassword)) && (
          <div className="space-y-1">
            <label htmlFor="ssh-password" className="block text-[11.5px] font-medium text-fg-secondary">
              {authMode === 'both'
                ? zh
                  ? 'SSH 备用/二次登录密码'
                  : 'SSH Fallback Password'
                : zh
                  ? 'SSH 登录密码'
                  : 'SSH Password'}
            </label>
            <div className="relative">
              <input
                id="ssh-password"
                type={showPassword ? 'text' : 'password'}
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={zh ? '粘贴平台或服务器提供的 SSH 登录密码' : 'Paste SSH password'}
                autoComplete="new-password"
                className="ui-input ch-num w-full pr-9"
              />
              <button
                type="button"
                onClick={() => setShowPassword((v) => !v)}
                aria-label={showPassword ? (zh ? '隐藏密码' : 'Hide password') : zh ? '显示密码' : 'Show password'}
                className="absolute right-2 top-1/2 -translate-y-1/2 inline-flex items-center justify-center w-6 h-6 rounded text-fg-muted hover:text-fg cursor-pointer bg-transparent border-0"
              >
                {showPassword ? <EyeOff className="w-3.5 h-3.5" /> : <Eye className="w-3.5 h-3.5" />}
              </button>
            </div>
          </div>
        )}
      </InsetWell>

      {/* 3. Rich Live Hardware Probe Readout (GPU + CPU + RAM + Disks/Mounts + Runtime + TOFU) */}
      {probeResult && probeResult.reachable && (
        <InsetWell
          padding="sm"
          label={
            <span className="inline-flex items-center gap-1.5 text-[var(--emerald-text)] font-semibold">
              <CheckCircle2 className="w-3.5 h-3.5" />
              {probeResult.gpu_count > 0
                ? zh
                  ? `全机探测成功 · ${probeResult.gpu_count} 张显卡（${probeResult.free_gpu_count}/${probeResult.gpu_count} 空闲）`
                  : `Probe OK · ${probeResult.gpu_count} GPU(s) (${probeResult.free_gpu_count}/${probeResult.gpu_count} idle)`
                : zh
                  ? '全机探测成功 · 纯 CPU 节点（0 张 GPU）'
                  : 'Probe OK · CPU-only Linux host (0 GPUs)'}
            </span>
          }
          headerRight={
            <div className="flex items-center gap-1.5">
              <StatusPill tone="emerald" size="xs" mono dot>
                {probeResult.latency_ms} ms
              </StatusPill>
              {probeResult.cuda_version && (
                <StatusPill tone="sky" size="xs" mono>
                  CUDA {probeResult.cuda_version}
                </StatusPill>
              )}
            </div>
          }
          className="space-y-3"
          style={{
            borderColor: 'var(--emerald-border)',
            backgroundColor: 'var(--emerald-soft)',
          }}
        >
          {/* 4-Tile Hardware Spec Strip: CPU / RAM / Disk / OS+Driver */}
          <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
            {/* CPU Tile */}
            <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1">
              <div className="flex items-center justify-between gap-1 text-[11px] font-medium text-fg-muted">
                <span className="inline-flex items-center gap-1">
                  <Cpu className="w-3 h-3 text-[var(--sky-text)]" />
                  <span>CPU</span>
                </span>
                {probeResult.arch && <span className="ch-num">{probeResult.arch}</span>}
              </div>
              <div className="ch-num text-[13px] font-bold text-fg">
                {probeResult.cpu_cores ? `${probeResult.cpu_cores} vCPU` : '—'}
                {probeResult.load_avg_1m != null && probeResult.load_avg_1m > 0 && (
                  <span className="ml-1.5 text-[11px] font-normal text-fg-muted">
                    load {probeResult.load_avg_1m.toFixed(1)}
                  </span>
                )}
              </div>
              <div className="text-[10.5px] text-fg-muted truncate" title={probeResult.cpu_model || probeResult.os_info}>
                {probeResult.cpu_model || probeResult.os_info || probeResult.hostname || 'Linux'}
              </div>
            </div>

            {/* RAM Tile */}
            <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1">
              <div className="flex items-center justify-between gap-1 text-[11px] font-medium text-fg-muted">
                <span className="inline-flex items-center gap-1">
                  <MemoryStick className="w-3 h-3 text-[var(--emerald-text)]" />
                  <span>{zh ? '系统内存 (RAM)' : 'System RAM'}</span>
                </span>
                {probeResult.ram_total_gb ? <span className="ch-num">{ramUsedPct}%</span> : null}
              </div>
              <div className="ch-num text-[13px] font-bold text-fg">
                {probeResult.ram_total_gb && probeResult.ram_total_gb > 0
                  ? `${formatGBCompact(probeResult.ram_free_gb ?? 0)} / ${formatGBCompact(probeResult.ram_total_gb)}`
                  : '—'}
                {probeResult.ram_total_gb && probeResult.ram_total_gb > 0 && (
                  <span className="ml-1 text-[10.5px] font-normal text-fg-muted">
                    {zh ? '可用' : 'free'}
                  </span>
                )}
              </div>
              <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                <div
                  className="h-full rounded-full"
                  style={{
                    width: `${Math.max(ramUsedPct > 0 ? 4 : 0, ramUsedPct)}%`,
                    backgroundColor: ramUsedPct > 85 ? 'var(--coral)' : ramUsedPct > 70 ? 'var(--amber)' : 'var(--emerald)',
                  }}
                />
              </div>
            </div>

            {/* WorkDir Disk Tile */}
            <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1">
              <div className="flex items-center justify-between gap-1 text-[11px] font-medium text-fg-muted">
                <span className="inline-flex items-center gap-1">
                  <HardDrive className="w-3 h-3 text-[var(--amber-text)]" />
                  <span>{zh ? '工作盘剩余空间' : 'WorkDir Disk Free'}</span>
                </span>
                {probeResult.disk_total_gb ? <span className="ch-num">{diskUsedPct}%</span> : null}
              </div>
              <div className="ch-num text-[13px] font-bold text-fg">
                {probeResult.disk_free_gb != null && probeResult.disk_free_gb > 0
                  ? probeResult.disk_total_gb && probeResult.disk_total_gb > 0
                    ? `${formatGBCompact(probeResult.disk_free_gb)} / ${formatGBCompact(probeResult.disk_total_gb)}`
                    : formatGBCompact(probeResult.disk_free_gb)
                  : '—'}
                {probeResult.disk_free_gb != null && probeResult.disk_free_gb > 0 && (
                  <span className="ml-1 text-[10.5px] font-normal text-fg-muted">
                    {zh ? '剩余' : 'free'}
                  </span>
                )}
              </div>
              <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                <div
                  className="h-full rounded-full"
                  style={{
                    width: `${Math.max(diskUsedPct > 0 ? 4 : 0, diskUsedPct)}%`,
                    backgroundColor:
                      (probeResult.disk_free_gb ?? 999) < 15 || diskUsedPct > 90
                        ? 'var(--coral)'
                        : diskUsedPct > 75
                          ? 'var(--amber)'
                          : 'var(--sky)',
                  }}
                />
              </div>
            </div>
          </div>

          {/* Mounted Disk Partitions + 1-Click Switch to Large Data Disk (e.g. /root/autodl-tmp) */}
          {probeResult.disks && probeResult.disks.length > 0 && (
            <div className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="text-[11px] font-semibold text-fg-secondary inline-flex items-center gap-1">
                  <HardDrive className="w-3 h-3" />
                  {zh ? '检测到的磁盘分区与数据盘容量' : 'Detected Disk Mounts & Data Volumes'}
                </span>
                {showRecommendedWorkDir && (
                  <button
                    type="button"
                    onClick={() => {
                      const nextWd = probeResult.recommended_work_dir!;
                      setWorkDir(nextWd);
                      void handleProbe(nextWd);
                    }}
                    className="inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-semibold bg-[var(--accent)] text-[var(--accent-fg)] border-0 cursor-pointer hover:opacity-90 transition-opacity"
                  >
                    <Zap className="w-3 h-3" />
                    <span>
                      {zh
                        ? `一键切到大容量数据盘 (${probeResult.recommended_work_dir})`
                        : `Use Data Disk (${probeResult.recommended_work_dir})`}
                    </span>
                  </button>
                )}
              </div>
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-1.5">
                {probeResult.disks.map((d) => (
                  <div
                    key={d.mount_point}
                    className="flex items-center justify-between gap-2 rounded-lg bg-surface-1/80 border border-line-faint px-2.5 py-1 text-[11px] ch-num"
                  >
                    <span className="truncate font-medium text-fg" title={`${d.mount_point} (${d.filesystem || 'fs'})`}>
                      {d.mount_point}
                      {d.recommended && (
                        <span className="ml-1 text-[10px] text-[var(--emerald-text)] font-semibold">
                          ★ {zh ? '推荐' : 'Best'}
                        </span>
                      )}
                    </span>
                    <span className="shrink-0 text-fg-secondary">
                      {zh ? `剩 ${formatGBCompact(d.free_gb)}` : `${formatGBCompact(d.free_gb)} free`} / {formatGBCompact(d.total_gb)}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* Runtime Capabilities + TOFU Fingerprint */}
          <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] ch-num text-fg-secondary">
            <div className="flex flex-wrap items-center gap-1.5">
              {probeResult.driver_version && (
                <StatusPill tone="neutral" size="xs" mono>
                  Driver {probeResult.driver_version}
                </StatusPill>
              )}
              {probeResult.python_version && (
                <StatusPill tone="neutral" size="xs" mono>
                  Py {probeResult.python_version}
                </StatusPill>
              )}
              {probeResult.has_pytorch && (
                <StatusPill tone="emerald" size="xs" mono>
                  PyTorch
                </StatusPill>
              )}
              {probeResult.has_uv && (
                <StatusPill tone="sky" size="xs" mono>
                  uv
                </StatusPill>
              )}
              {probeResult.has_docker && (
                <StatusPill tone="neutral" size="xs" mono>
                  Docker
                </StatusPill>
              )}
              {probeResult.has_ollama && (
                <StatusPill tone="neutral" size="xs" mono>
                  Ollama
                </StatusPill>
              )}
            </div>
            {probeResult.host_key_fp && (
              <span className="inline-flex items-center gap-1.5 text-[11px]">
                <ShieldCheck className="w-3.5 h-3.5 text-[var(--emerald-text)] shrink-0" />
                <span className="truncate max-w-[210px]" title={probeResult.host_key_fp}>
                  TOFU: {probeResult.host_key_fp}
                </span>
                <CopyButton text={probeResult.host_key_fp} label={zh ? '复制指纹' : 'Copy FP'} />
              </span>
            )}
          </div>

          {/* Per-GPU Slot Grid (`GPU #0..#7`) */}
          {probeResult.gpus && probeResult.gpus.length > 0 && (
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              {probeResult.gpus.map((slot) => {
                const usedGb = slot.vram_used_mb / 1024;
                const totalGb = Math.max(0.1, slot.vram_total_mb / 1024);
                const pct = Math.min(100, Math.round((usedGb / totalGb) * 100));
                return (
                  <div
                    key={slot.index}
                    className="rounded-xl border border-line-subtle bg-surface-2 px-3 py-2 space-y-1.5"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5 min-w-0">
                        <span className="ch-num text-[11px] font-bold px-1.5 py-0.5 rounded bg-surface-1 text-fg border border-line-faint shrink-0">
                          GPU #{slot.index}
                        </span>
                        <span className="text-[12px] font-semibold text-fg truncate">
                          {shortenGPUModelName(slot.name)}
                        </span>
                      </div>
                      <StatusPill tone={slot.idle ? 'emerald' : 'amber'} size="xs" dot>
                        {slot.idle ? (zh ? '空闲' : 'Idle') : zh ? '占用中' : 'Busy'}
                      </StatusPill>
                    </div>
                    <div className="flex items-center justify-between gap-2 text-[11px] ch-num text-fg-muted">
                      <span>
                        VRAM {usedGb.toFixed(1)} / {totalGb.toFixed(0)} GB ({pct}%)
                      </span>
                      <span>
                        SM {slot.utilization_pct}%
                        {slot.temp_c > 0 ? ` · ${slot.temp_c}°C` : ''}
                        {slot.power_watts && slot.power_watts > 0 ? ` · ${slot.power_watts}W` : ''}
                      </span>
                    </div>
                    <div className="h-1.5 rounded-full overflow-hidden bg-black/[0.06] dark:bg-white/[0.08]">
                      <div
                        className="h-full rounded-full"
                        style={{
                          width: `${Math.max(2, pct)}%`,
                          backgroundColor: slot.idle ? 'var(--emerald)' : 'var(--amber)',
                        }}
                      />
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </InsetWell>
      )}

      {/* 4. Optional Vendor Tag, Rental Expiry, WorkDir & Hourly Rate */}
      <InsetWell padding="sm" label={zh ? '平台标签、工作目录、租期提醒与费用（可选）' : 'Vendor Tag, WorkDir, Rental Expiry & Cost (Optional)'}>
        <div className="space-y-3">
          <div className="flex flex-wrap items-center gap-1.5">
            {SSH_VENDOR_PRESETS.map((preset) => {
              const active = vendor.toLowerCase() === preset.id.toLowerCase();
              return (
                <button
                  key={preset.id}
                  type="button"
                  onClick={() => setVendor(preset.id)}
                  className={cn(
                    'rounded-full px-3 py-1 text-[11.5px] font-semibold border transition-colors cursor-pointer',
                    active
                      ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                      : 'bg-surface-2 text-fg-secondary border-line hover:text-fg hover:border-line-strong',
                  )}
                >
                  {zh ? preset.labelZh : preset.labelEn}
                </button>
              );
            })}
            <input
              type="text"
              value={vendor}
              onChange={(e) => setVendor(e.target.value)}
              placeholder={zh ? '自定义来源标签' : 'Custom vendor tag'}
              className="ui-input h-7 text-[12px] w-36"
            />
          </div>

          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div className="space-y-1">
              <label htmlFor="ssh-alias" className="block text-[11.5px] font-medium text-fg-secondary">
                {zh ? '机器备注名 (Alias)' : 'Display Alias'}
              </label>
              <input
                id="ssh-alias"
                type="text"
                value={alias}
                onChange={(e) => setAlias(e.target.value)}
                placeholder={zh ? '例如：AutoDL 8×A100 80G 拼车' : 'e.g. AutoDL 8x A100 80G'}
                className="ui-input w-full"
              />
            </div>

            <div className="space-y-1">
              <div className="flex items-center justify-between gap-2">
                <label htmlFor="ssh-expiry" className="block text-[11.5px] font-medium text-fg-secondary">
                  {zh ? '租期到期时间' : 'Rental Expiry'}
                </label>
                <div className="flex items-center gap-1">
                  {[3, 7, 30].map((d) => (
                    <button
                      key={d}
                      type="button"
                      onClick={() => setRentalExpiresLocal(toDateInputValue(d))}
                      className="text-[10.5px] ch-num px-1.5 py-0.5 rounded bg-surface-2 border border-line-faint text-fg-secondary hover:text-fg cursor-pointer"
                    >
                      +{d}d
                    </button>
                  ))}
                </div>
              </div>
              <input
                id="ssh-expiry"
                type="datetime-local"
                value={rentalExpiresLocal}
                onChange={(e) => setRentalExpiresLocal(e.target.value)}
                className="ui-input ch-num w-full"
              />
            </div>
          </div>

          <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
            <div className="space-y-1">
              <label htmlFor="ssh-price" className="block text-[11.5px] font-medium text-fg-secondary">
                {zh ? '每小时单价' : 'Hourly Price'}
              </label>
              <div className="flex items-center gap-1.5">
                <input
                  id="ssh-price"
                  type="number"
                  min={0}
                  step="0.01"
                  value={pricePerHr}
                  onChange={(e) => setPricePerHr(e.target.value)}
                  placeholder="18.50"
                  className="ui-input ch-num flex-1 min-w-0"
                />
                <select
                  aria-label={zh ? '计费币种' : 'Currency'}
                  value={currency}
                  onChange={(e) => setCurrency(e.target.value as CurrencyCode)}
                  className="ui-input ch-num w-20 shrink-0"
                >
                  <option value="CNY">CNY ¥</option>
                  <option value="USD">USD $</option>
                </select>
              </div>
            </div>

            <div className="space-y-1">
              <label htmlFor="ssh-workdir" className="block text-[11.5px] font-medium text-fg-secondary">
                {zh ? '远端隔离工作目录' : 'Isolated Work Dir'}
              </label>
              <input
                id="ssh-workdir"
                type="text"
                value={workDir}
                onChange={(e) => setWorkDir(e.target.value)}
                placeholder="~/.colabhive_work"
                className="ui-input ch-num w-full"
              />
            </div>

            <div className="space-y-1">
              <label htmlFor="ssh-proxy" className="block text-[11.5px] font-medium text-fg-secondary">
                {zh ? '出口代理（可选）' : 'Outbound Proxy (Optional)'}
              </label>
              <select
                id="ssh-proxy"
                value={proxyId}
                onChange={(e) => setProxyId(e.target.value)}
                className="ui-input ch-num w-full"
              >
                <option value="">{zh ? '本机直连 (Direct)' : 'Direct'}</option>
                {proxies.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name} ({p.latency_ms}ms)
                  </option>
                ))}
              </select>
            </div>
          </div>

          <div className="space-y-1">
            <label htmlFor="ssh-notes" className="block text-[11.5px] font-medium text-fg-secondary">
              {zh ? '备注说明' : 'Notes'}
            </label>
            <input
              id="ssh-notes"
              type="text"
              value={notes}
              onChange={(e) => setNotes(e.target.value)}
              placeholder={zh ? '如：AutoDL 数据盘在 /root/autodl-tmp，退租前一键清理缓存' : 'e.g. AutoDL data disk on /root/autodl-tmp — wipe before checkout'}
              className="ui-input w-full"
            />
          </div>
        </div>
      </InsetWell>
    </DialogModal>
  );
}

// ============================================================================
// 2. Crisp In-App Account Delete Confirmation Modal (Replaces `window.confirm`)
// ============================================================================

export interface DeleteAccountConfirmModalProps {
  account: Account | null;
  deleting: boolean;
  onClose: () => void;
  onConfirm: (account: Account) => Promise<void> | void;
  onWipeFirst?: (account: Account) => void;
}

export function DeleteAccountConfirmModal({
  account,
  deleting,
  onClose,
  onConfirm,
  onWipeFirst,
}: DeleteAccountConfirmModalProps) {
  const { locale, displayEmail } = useI18n();
  const zh = locale === 'zh-CN';

  if (!account) return null;

  const prov = getAccountProvider(account);
  const title = getAccountPrimaryTitle(account, displayEmail);
  const isSSH = prov === 'ssh';

  return (
    <DialogModal
      open={Boolean(account)}
      onClose={onClose}
      size="md"
      icon={<Trash2 />}
      title={zh ? '确认移出算力池？' : 'Remove Account from Pool?'}
      subtitle={
        <span className="inline-flex flex-wrap items-center gap-1.5 align-middle">
          <span className="font-semibold text-fg">{title}</span>
          <PlatformProviderBadge account={account} />
        </span>
      }
      className="space-y-4"
      footer={
        <div className="flex flex-wrap items-center justify-between gap-2 w-full">
          {isSSH && onWipeFirst ? (
            <ActionButton
              variant="secondary"
              size="sm"
              icon={<Eraser />}
              disabled={deleting}
              onClick={() => onWipeFirst(account)}
            >
              {zh ? '先清理远端缓存' : 'Wipe Remote First'}
            </ActionButton>
          ) : (
            <span />
          )}
          <div className="flex items-center gap-2">
            <ActionButton variant="ghost" onClick={onClose} disabled={deleting}>
              {zh ? '取消' : 'Cancel'}
            </ActionButton>
            <ActionButton
              variant="danger"
              icon={<Trash2 />}
              loading={deleting}
              onClick={() => void onConfirm(account)}
            >
              {zh ? '确认永久移除' : 'Remove Permanently'}
            </ActionButton>
          </div>
        </div>
      }
    >
      <div
        className="rounded-xl border p-3.5 flex items-start gap-2.5 text-[12.5px] leading-relaxed"
        style={{
          backgroundColor: 'var(--coral-soft)',
          borderColor: 'var(--coral-border)',
          color: 'var(--coral-text)',
        }}
      >
        <ShieldAlert className="w-4 h-4 shrink-0 mt-0.5" />
        <div className="space-y-1">
          <p className="font-semibold">
            {isSSH
              ? zh
                ? '将永久删除本机保存的 SSH 登录凭证、私钥与指纹记录。'
                : 'Permanently deletes locally encrypted SSH credentials, keys, and TOFU pin.'
              : zh
                ? '将把该 Google Colab 账号移出算力池，并彻底删除本机保存的 OAuth2 令牌。'
                : 'Removes this Google Colab account from the pool and permanently deletes its local OAuth2 token.'}
          </p>
          <p className="opacity-90 text-[12px]">
            {isSSH
              ? zh
                ? '如该机器即将退租（AutoDL / 闲鱼拼车），建议先点击左下角「先清理远端缓存」，彻底清空隔离工作目录防数据残留。'
                : 'If this rental machine is expiring soon, run "Wipe Remote First" to clean your isolated work directory before disconnecting.'
              : zh
                ? '此操作无法撤销；如需再次使用，重新授权登录即可。'
                : 'This cannot be undone; you can re-authorize anytime later.'}
          </p>
        </div>
      </div>

      <InsetWell padding="sm">
        <div className="flex items-center justify-between gap-2 text-[12px] ch-num">
          <span className="text-fg-muted">{zh ? '节点标识' : 'Identity'}</span>
          <span className="font-medium text-fg truncate max-w-[260px]">
            {prov === 'ssh' && account.provider_meta?.ssh_host
              ? `${account.provider_meta.ssh_user || 'root'}@${account.provider_meta.ssh_host}:${account.provider_meta.ssh_port || 22}`
              : displayEmail(account.email)}
          </span>
        </div>
        {isSSH && account.provider_meta?.rental_expires_at && (
          <div className="mt-1.5 pt-1.5 border-t border-line-faint flex items-center justify-between gap-2 text-[12px] ch-num">
            <span className="text-fg-muted inline-flex items-center gap-1">
              <Clock className="w-3 h-3" />
              {zh ? '租期到期' : 'Rental expiry'}
            </span>
            <span className="text-fg">
              {new Date(account.provider_meta.rental_expires_at).toLocaleDateString()}
            </span>
          </div>
        )}
      </InsetWell>
    </DialogModal>
  );
}
