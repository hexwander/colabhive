import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  Check,
  CloudDownload,
  Copy,
  FileJson,
  HardDrive,
  Loader2,
  Plus,
  RefreshCw,
  Trash2,
} from 'lucide-react';
import type {
  AppInstance,
  AppOperation,
  ComfyModelInstallInputItem,
} from '../../types';
import { formatBytes } from '../../lib/api';
import { WS_V11_EVENT, v11Api } from '../../lib/apiV11';
import { useI18n } from '../../i18n';
import { ActionButton, DialogModal, StatusPill, cn } from './primitives';

const CATEGORY_OPTIONS = [
  { id: 'diffusion_models', labelZh: '主扩散模型 (diffusion_models)', labelEn: 'Diffusion Model (diffusion_models)' },
  { id: 'text_encoders', labelZh: '文本编码器 (text_encoders)', labelEn: 'Text Encoder (text_encoders)' },
  { id: 'vae', labelZh: 'VAE 解码器 (vae)', labelEn: 'VAE (vae)' },
  { id: 'loras', labelZh: 'LoRA 权重 (loras)', labelEn: 'LoRA (loras)' },
  { id: 'checkpoints', labelZh: '基础 Checkpoint (checkpoints)', labelEn: 'Checkpoint (checkpoints)' },
  { id: 'controlnet', labelZh: 'ControlNet (controlnet)', labelEn: 'ControlNet (controlnet)' },
  { id: 'clip_vision', labelZh: 'CLIP Vision (clip_vision)', labelEn: 'CLIP Vision (clip_vision)' },
  { id: 'upscale_models', labelZh: '放大模型 (upscale_models)', labelEn: 'Upscale (upscale_models)' },
] as const;

export interface ComfyModelInstallerModalProps {
  open: boolean;
  instance: AppInstance | null;
  initialWorkflowName?: string;
  initialItems?: ComfyModelInstallInputItem[];
  onClose: () => void;
  onCompleted?: (op: AppOperation) => void;
}

function guessCategoryFromNameOrUrl(name: string, url: string): string {
  const s = `${name} ${url}`.toLowerCase();
  if (s.includes('diffusion_models') || s.includes('/unet')) return 'diffusion_models';
  if (s.includes('text_encoders') || s.includes('/clip/')) return 'text_encoders';
  if (s.includes('/vae') || s.includes('_vae') || s.includes('-vae')) return 'vae';
  if (s.includes('/loras') || s.includes('lora')) return 'loras';
  if (s.includes('controlnet')) return 'controlnet';
  if (s.includes('clip_vision')) return 'clip_vision';
  if (s.includes('upscale')) return 'upscale_models';
  return 'checkpoints';
}

function extractModelsFromWorkflowJson(rawText: string): ComfyModelInstallInputItem[] {
  const parsed = JSON.parse(rawText) as { nodes?: Array<{ properties?: { models?: Array<Record<string, unknown>> } }> };
  const nodes = Array.isArray(parsed?.nodes) ? parsed.nodes : [];
  const items: ComfyModelInstallInputItem[] = [];
  const seen = new Set<string>();
  for (const node of nodes) {
    const models = node?.properties?.models;
    if (!Array.isArray(models)) continue;
    for (const m of models) {
      if (!m || typeof m !== 'object') continue;
      const url = typeof m.url === 'string' ? m.url.trim() : '';
      const filename = typeof m.name === 'string' ? m.name.trim() : '';
      const category =
        typeof m.directory === 'string' && m.directory.trim()
          ? m.directory.trim()
          : guessCategoryFromNameOrUrl(filename, url);
      const key = `${url.toLowerCase()}|${filename.toLowerCase()}`;
      if ((url || filename) && !seen.has(key)) {
        seen.add(key);
        items.push({ filename, category, url });
      }
    }
  }
  return items;
}

export function ComfyModelInstallerModal({
  open,
  instance,
  initialWorkflowName = '',
  initialItems = [],
  onClose,
  onCompleted,
}: ComfyModelInstallerModalProps) {
  const { locale } = useI18n();
  const zh = locale === 'zh-CN';

  const [workflowName, setWorkflowName] = useState(initialWorkflowName);
  const [draftItems, setDraftItems] = useState<ComfyModelInstallInputItem[]>(initialItems);
  const [newUrl, setNewUrl] = useState('');
  const [newCategory, setNewCategory] = useState<string>('diffusion_models');
  const [newFilename, setNewFilename] = useState('');
  const [parseHint, setParseHint] = useState<string | null>(null);

  const [preflighting, setPreflighting] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [canceling, setCanceling] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [operation, setOperation] = useState<AppOperation | null>(null);
  const [copiedUnknown, setCopiedUnknown] = useState(false);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  const runPreflight = useCallback(
    async (items: ComfyModelInstallInputItem[], wfName: string) => {
      if (!instance || items.length === 0) return;
      setPreflighting(true);
      setErrorMsg(null);
      try {
        const op = await v11Api.createOperation({
          kind: 'comfy_model_install',
          comfy_model: {
            instance_id: instance.id,
            workflow_name: wfName.trim() || undefined,
            items,
          },
        });
        setOperation(op);
      } catch (err) {
        setErrorMsg(err instanceof Error ? err.message : String(err));
      } finally {
        setPreflighting(false);
      }
    },
    [instance],
  );

  // Reset & auto-preflight when opened with detected missing models from ComfyUI.
  useEffect(() => {
    if (!open || !instance) return;
    setWorkflowName(initialWorkflowName);
    setDraftItems(initialItems);
    setOperation(null);
    setErrorMsg(null);
    setParseHint(null);
    if (initialItems.length > 0) {
      void runPreflight(initialItems, initialWorkflowName);
    }
  }, [open, instance?.id, initialWorkflowName, initialItems, runPreflight]);

  // Listen for live WebSocket + fallback poll while cloud download is running.
  const isDownloading = operation?.phase === 'assets' || operation?.phase === 'cancel_requested';
  useEffect(() => {
    if (!open || !operation?.id) return;
    const opId = operation.id;
    const onWs = (e: Event) => {
      const evt = (e as CustomEvent<{ type?: string; payload?: AppOperation }>).detail;
      if (evt?.type === 'operation_updated' && evt.payload?.id === opId) {
        setOperation((prev) =>
          !prev || evt.payload!.revision >= prev.revision ? evt.payload! : prev,
        );
      }
    };
    window.addEventListener(WS_V11_EVENT, onWs);
    const poll = isDownloading
      ? window.setInterval(() => {
          void v11Api
            .getOperation(opId)
            .then((fresh) => {
              setOperation((prev) => (!prev || fresh.revision >= prev.revision ? fresh : prev));
            })
            .catch(() => undefined);
        }, 1500)
      : null;
    return () => {
      window.removeEventListener(WS_V11_EVENT, onWs);
      if (poll !== null) window.clearInterval(poll);
    };
  }, [open, operation?.id, isDownloading]);

  useEffect(() => {
    if (operation?.phase === 'ready') {
      onCompleted?.(operation);
    }
  }, [operation, onCompleted]);

  const handleAddDraftItem = () => {
    const trimmedUrl = newUrl.trim();
    if (!trimmedUrl) return;
    const guessedFile =
      newFilename.trim() ||
      trimmedUrl.split('/').pop()?.split('?')[0] ||
      'model.safetensors';
    const next = [
      ...draftItems,
      {
        filename: guessedFile,
        category: newCategory,
        url: trimmedUrl,
      },
    ];
    setDraftItems(next);
    setNewUrl('');
    setNewFilename('');
    setParseHint(null);
    void runPreflight(next, workflowName);
  };

  const handleRemoveDraftItem = (idx: number) => {
    const next = draftItems.filter((_, i) => i !== idx);
    setDraftItems(next);
    if (next.length === 0) {
      setOperation(null);
    } else {
      void runPreflight(next, workflowName);
    }
  };

  const handleUploadWorkflowFile = async (file: File) => {
    try {
      const text = await file.text();
      const extracted = extractModelsFromWorkflowJson(text);
      if (extracted.length === 0) {
        setParseHint(
          zh
            ? '这份工作流里没有自带可识别的模型直链，请在上方粘贴 Hugging Face / Civitai 链接。'
            : 'No model download URLs found in this workflow JSON. Paste Hugging Face / Civitai links above.',
        );
        return;
      }
      const wfTitle = file.name.replace(/\.json$/i, '');
      setWorkflowName(wfTitle);
      setDraftItems(extracted);
      setParseHint(
        zh
          ? `已从「${file.name}」识别出 ${extracted.length} 个模型依赖，正在预检体积与云端磁盘…`
          : `Extracted ${extracted.length} model(s) from ${file.name}; running cloud preflight...`,
      );
      void runPreflight(extracted, wfTitle);
    } catch {
      setParseHint(zh ? 'JSON 格式解析失败，请确认是 ComfyUI 工作流文件。' : 'Invalid ComfyUI workflow JSON.');
    }
  };

  const handleConfirmInstall = async () => {
    if (!operation?.id || !operation.plan?.plan_version) return;
    setConfirming(true);
    setErrorMsg(null);
    try {
      const updated = await v11Api.patchOperation(operation.id, {
        action: 'confirm',
        plan_version: operation.plan.plan_version,
      });
      setOperation(updated);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setConfirming(false);
    }
  };

  const handleCancelInstall = async () => {
    if (!operation?.id) return;
    setCanceling(true);
    try {
      const updated = await v11Api.patchOperation(operation.id, {
        action: 'cancel',
        expected_control_generation: operation.control_generation,
      });
      setOperation(updated);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setCanceling(false);
    }
  };

  const plan = operation?.plan ?? null;
  const presentCount = useMemo(
    () => plan?.items.filter((it) => it.already_present).length ?? 0,
    [plan],
  );
  const missingItems = useMemo(
    () => plan?.items.filter((it) => !it.already_present) ?? [],
    [plan],
  );
  const canConfirm = Boolean(
    operation &&
      operation.phase === 'awaiting_confirmation' &&
      plan &&
      missingItems.length > 0 &&
      plan.disk_sufficient &&
      !preflighting &&
      !confirming,
  );

  if (!instance) return null;

  return (
    <DialogModal
      open={open}
      onClose={onClose}
      size="2xl"
      icon={<CloudDownload className="w-4 h-4" />}
      title={
        zh
          ? `装模型到云端 GPU · ${instance.assigned_gpu || 'GPU'}`
          : `Install Models to Cloud GPU · ${instance.assigned_gpu || 'GPU'}`
      }
      subtitle={
        zh
          ? '直接下载到这台云端显卡的 ComfyUI/models 目录，不存本地硬盘、不重启显卡、不另开新卡。'
          : 'Downloads directly into this cloud GPU’s ComfyUI/models folder — zero local disk usage, no VM restart.'
      }
      footer={
        <div className="flex flex-wrap items-center justify-between gap-3 w-full">
          <span className="text-[11.5px] text-fg-muted">
            {zh
              ? '仅允许 huggingface.co / hf.co / hf-mirror.com / civitai.com / modelscope.cn 官方 HTTPS 链接'
              : 'Allowlisted HTTPS hosts only: huggingface.co, hf.co, hf-mirror.com, civitai.com, modelscope.cn'}
          </span>
          <div className="flex items-center gap-2">
            {isDownloading ? (
              <ActionButton
                variant="danger"
                size="sm"
                loading={canceling}
                onClick={() => void handleCancelInstall()}
              >
                {zh ? '取消下载（保留已有模型）' : 'Cancel Download'}
              </ActionButton>
            ) : (
              <>
                <ActionButton variant="ghost" size="sm" onClick={onClose}>
                  {operation?.phase === 'ready'
                    ? zh
                      ? '完成并关闭'
                      : 'Done'
                    : zh
                      ? '关闭'
                      : 'Close'}
                </ActionButton>
                {operation?.phase === 'awaiting_confirmation' && missingItems.length > 0 && (
                  <ActionButton
                    variant="primary"
                    size="md"
                    disabled={!canConfirm}
                    loading={confirming}
                    icon={<CloudDownload />}
                    onClick={() => void handleConfirmInstall()}
                  >
                    {plan && plan.total_download_bytes > 0
                      ? zh
                        ? `装到云端（${formatBytes(plan.total_download_bytes)}）`
                        : `Install to Cloud (${formatBytes(plan.total_download_bytes)})`
                      : zh
                        ? `装到云端（${missingItems.length} 项）`
                        : `Install to Cloud (${missingItems.length} items)`}
                  </ActionButton>
                )}
              </>
            )}
          </div>
        </div>
      }
    >
      <div className="space-y-4">
        {/* Source input bar: paste URL or import ComfyUI workflow JSON */}
        {!isDownloading && operation?.phase !== 'ready' && (
          <div className="rounded-2xl border border-line-subtle bg-surface-1/70 p-3.5 space-y-2.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-[12.5px] font-semibold text-fg">
                {zh ? '添加要安装到云端的模型链接，或导入工作流 .json' : 'Add Model URL or Import Workflow JSON'}
              </span>
              <div>
                <input
                  ref={fileInputRef}
                  type="file"
                  accept=".json,application/json"
                  className="hidden"
                  onChange={(e) => {
                    const f = e.target.files?.[0];
                    if (f) void handleUploadWorkflowFile(f);
                    e.target.value = '';
                  }}
                />
                <ActionButton
                  size="xs"
                  variant="secondary"
                  icon={<FileJson />}
                  onClick={() => fileInputRef.current?.click()}
                >
                  {zh ? '从工作流 .json 自动提取' : 'Extract from .json'}
                </ActionButton>
              </div>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-12 gap-2">
              <input
                type="url"
                value={newUrl}
                onChange={(e) => {
                  const val = e.target.value;
                  setNewUrl(val);
                  if (val.trim()) {
                    setNewCategory(guessCategoryFromNameOrUrl(newFilename, val));
                  }
                }}
                placeholder="https://huggingface.co/.../resolve/main/model.safetensors"
                className="ui-input sm:col-span-6 text-[12px]"
              />
              <select
                value={newCategory}
                onChange={(e) => setNewCategory(e.target.value)}
                className="ui-input sm:col-span-4 text-[12px]"
              >
                {CATEGORY_OPTIONS.map((c) => (
                  <option key={c.id} value={c.id}>
                    {zh ? c.labelZh : c.labelEn}
                  </option>
                ))}
              </select>
              <ActionButton
                size="sm"
                variant="secondary"
                icon={<Plus />}
                disabled={!newUrl.trim() || preflighting}
                onClick={handleAddDraftItem}
                className="sm:col-span-2 justify-center"
              >
                {zh ? '添加并预检' : 'Add'}
              </ActionButton>
            </div>

            {parseHint && (
              <div className="text-[11.5px] text-fg-secondary">{parseHint}</div>
            )}

            {draftItems.length > 0 && !plan && !preflighting && (
              <div className="flex items-center justify-between pt-1">
                <span className="text-[12px] text-fg-secondary">
                  {zh ? `待预检列表：${draftItems.length} 项` : `${draftItems.length} item(s) queued`}
                </span>
                <ActionButton
                  size="xs"
                  variant="primary"
                  icon={<RefreshCw />}
                  onClick={() => void runPreflight(draftItems, workflowName)}
                >
                  {zh ? '预检大小与云端空间' : 'Run Preflight'}
                </ActionButton>
              </div>
            )}
          </div>
        )}

        {preflighting && (
          <div className="rounded-xl border border-line bg-surface-1 px-4 py-3 flex items-center gap-2.5 text-[12.5px] text-fg-secondary">
            <Loader2 className="w-4 h-4 animate-spin text-[var(--emerald)] shrink-0" />
            <span>
              {zh
                ? '正在核验模型源、文件体积和云端 GPU 剩余磁盘空间…'
                : 'Checking model registry hosts, file sizes, and cloud GPU disk space...'}
            </span>
          </div>
        )}

        {/* Unified Preflight Preview */}
        {plan && (
          <div className="rounded-2xl border border-line bg-surface-1 p-4 space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                {plan.workflow_name && (
                  <span className="text-[12.5px] font-semibold text-fg">
                    {zh ? `来源：${plan.workflow_name}` : `Source: ${plan.workflow_name}`}
                  </span>
                )}
                {presentCount > 0 && (
                  <StatusPill size="xs" tone="emerald">
                    {zh ? `已有 ${presentCount} 项` : `${presentCount} present`}
                  </StatusPill>
                )}
                <StatusPill size="xs" tone={missingItems.length > 0 ? 'sky' : 'emerald'}>
                  {missingItems.length > 0
                    ? zh
                      ? `待装 ${missingItems.length} 项${plan.total_download_bytes > 0 ? ` · ${formatBytes(plan.total_download_bytes)}` : ''}`
                      : `${missingItems.length} to download`
                    : zh
                      ? '全部模型已就绪'
                      : 'All models present'}
                </StatusPill>
              </div>
              <span className="ch-num text-[11px] text-fg-muted">{plan.target_dir}</span>
            </div>

            {/* Valid model items list */}
            {plan.items.length > 0 && (
              <div className="divide-y divide-line-faint rounded-xl border border-line-faint bg-surface-2/60">
                {plan.items.map((it, idx) => (
                  <div key={`${it.category}-${it.filename}-${idx}`} className="px-3 py-2 flex items-center justify-between gap-3 text-[12px]">
                    <div className="min-w-0 flex-1">
                      <div className="font-medium text-fg truncate">{it.filename}</div>
                      <div className="text-[11px] text-fg-muted ch-num">
                        {it.category} · {it.source_host} ·{' '}
                        {it.size_known && it.size_bytes
                          ? formatBytes(it.size_bytes)
                          : zh
                            ? '体积待下载确认'
                            : 'Size unknown'}
                      </div>
                    </div>
                    <div className="flex items-center gap-2 shrink-0">
                      <StatusPill
                        size="xs"
                        tone={
                          it.status === 'installed' || it.already_present
                            ? 'emerald'
                            : it.status === 'downloading'
                              ? 'amber'
                              : it.status === 'failed'
                                ? 'coral'
                                : 'neutral'
                        }
                      >
                        {it.status === 'installed'
                          ? zh
                            ? '已装入云端'
                            : 'Installed'
                          : it.already_present
                            ? zh
                              ? '已存在'
                              : 'Present'
                            : it.status === 'downloading'
                              ? zh
                                ? '云端下载中'
                                : 'Downloading'
                              : it.status === 'failed'
                                ? zh
                                  ? '失败'
                                  : 'Failed'
                                : zh
                                  ? '待下载'
                                  : 'Pending'}
                      </StatusPill>
                      {operation?.phase === 'awaiting_confirmation' && (
                        <button
                          type="button"
                          onClick={() => handleRemoveDraftItem(idx)}
                          className="p-1 rounded-md text-fg-muted hover:text-fg cursor-pointer bg-transparent border-0"
                          title={zh ? '移出本次安装' : 'Remove item'}
                        >
                          <Trash2 className="w-3.5 h-3.5" />
                        </button>
                      )}
                    </div>
                  </div>
                ))}
              </div>
            )}

            {/* Non-blocking unrecognized items (Claude §2.5) */}
            {plan.unknown_items && plan.unknown_items.length > 0 && (
              <div
                className="rounded-xl border px-3 py-2.5 text-[12px] space-y-1.5"
                style={{
                  backgroundColor: 'var(--amber-soft)',
                  borderColor: 'var(--amber-border)',
                  color: 'var(--amber-text)',
                }}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="font-semibold">
                    {zh
                      ? `这 ${plan.unknown_items.length} 项我们认不出，需要你自己处理（不阻塞其余项安装）`
                      : `${plan.unknown_items.length} unrecognized item(s) require manual handling (does not block valid items)`}
                  </span>
                  <button
                    type="button"
                    onClick={() => {
                      const names = plan.unknown_items!.map((u) => u.name).join('\n');
                      void navigator.clipboard.writeText(names).then(() => {
                        setCopiedUnknown(true);
                        window.setTimeout(() => setCopiedUnknown(false), 1600);
                      });
                    }}
                    className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-semibold bg-surface-2 border border-line text-fg cursor-pointer"
                  >
                    {copiedUnknown ? <Check className="w-3 h-3" /> : <Copy className="w-3 h-3" />}
                    <span>{copiedUnknown ? (zh ? '已复制' : 'Copied') : zh ? '复制名称' : 'Copy names'}</span>
                  </button>
                </div>
                <ul className="space-y-0.5 text-[11.5px] opacity-90">
                  {plan.unknown_items.map((u, idx) => (
                    <li key={`${u.name}-${idx}`}>
                      <code className="font-mono">{u.name}</code> — {zh ? u.reason_zh || u.reason : u.reason}
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {/* Cloud Disk & VRAM Compatibility Summary */}
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5 text-[12px]">
              <div
                className={cn(
                  'rounded-xl border px-3 py-2 flex items-center justify-between gap-2',
                  !plan.disk_sufficient
                    ? 'border-[var(--coral-border)] bg-[var(--coral-soft)] text-[var(--coral-text)]'
                    : 'border-line-faint bg-surface-2/60 text-fg-secondary',
                )}
              >
                <span className="inline-flex items-center gap-1.5 font-medium">
                  <HardDrive className="w-3.5 h-3.5 shrink-0" />
                  {zh ? '云端磁盘空间' : 'Cloud Disk'}
                </span>
                <span className="ch-num font-semibold">
                  {plan.disk_known
                    ? zh
                      ? `需 ${formatBytes(plan.total_download_bytes)} / 剩 ${formatBytes(plan.disk_free_bytes)} ${plan.disk_sufficient ? '✓' : '不足'}`
                      : `Need ${formatBytes(plan.total_download_bytes)} / Free ${formatBytes(plan.disk_free_bytes)}`
                    : zh
                      ? '待确认'
                      : 'Unknown'}
                </span>
              </div>

              <div
                className={cn(
                  'rounded-xl border px-3 py-2 flex items-center justify-between gap-2',
                  !plan.vram_sufficient
                    ? 'border-[var(--amber-border)] bg-[var(--amber-soft)] text-[var(--amber-text)]'
                    : 'border-line-faint bg-surface-2/60 text-fg-secondary',
                )}
              >
                <span className="font-medium">{zh ? '显存预估' : 'VRAM Fit'}</span>
                <span className="ch-num font-semibold">
                  {plan.required_vram_gb && plan.session_vram_gb
                    ? zh
                      ? `建议 ≥${plan.required_vram_gb}GB / 当前 ${plan.session_vram_gb}GB ${plan.vram_sufficient ? '✓' : '可能跑不动'}`
                      : `Est ≥${plan.required_vram_gb}GB / ${plan.session_vram_gb}GB`
                    : zh
                      ? '按实际模型运行'
                      : 'Standard'}
                </span>
              </div>
            </div>
          </div>
        )}

        {/* Live Cloud Download Progress */}
        {operation && (isDownloading || operation.phase === 'ready' || operation.phase === 'failed') && (
          <div
            className="rounded-2xl border p-3.5 space-y-2 text-[12.5px]"
            style={{
              backgroundColor:
                operation.phase === 'ready'
                  ? 'var(--emerald-soft)'
                  : operation.phase === 'failed'
                    ? 'var(--coral-soft)'
                    : 'var(--surface-1)',
              borderColor:
                operation.phase === 'ready'
                  ? 'var(--emerald-border)'
                  : operation.phase === 'failed'
                    ? 'var(--coral-border)'
                    : 'var(--border-subtle)',
            }}
          >
            <div className="flex items-center justify-between gap-2 font-semibold">
              <span className="flex items-center gap-2 min-w-0">
                {isDownloading && <Loader2 className="w-4 h-4 animate-spin shrink-0 text-[var(--emerald)]" />}
                {operation.phase === 'ready' && <Check className="w-4 h-4 shrink-0 text-[var(--emerald-text)]" />}
                {operation.phase === 'failed' && <AlertCircle className="w-4 h-4 shrink-0 text-[var(--coral-text)]" />}
                <span className="truncate">
                  {zh
                    ? operation.progress?.message_zh || operation.error || '正在处理…'
                    : operation.progress?.message || operation.error || 'Working...'}
                </span>
              </span>
              {operation.progress?.percent != null && (
                <span className="ch-num shrink-0">{operation.progress.percent}%</span>
              )}
            </div>
            {isDownloading && operation.progress?.percent != null && (
              <div className="h-1.5 w-full rounded-full overflow-hidden bg-black/15">
                <div
                  className="h-full rounded-full transition-[width] duration-300"
                  style={{
                    width: `${Math.max(4, Math.min(100, operation.progress.percent))}%`,
                    backgroundColor: 'var(--emerald)',
                  }}
                />
              </div>
            )}
          </div>
        )}

        {errorMsg && (
          <div
            role="alert"
            className="rounded-xl border px-3.5 py-2.5 flex items-start gap-2 text-[12px]"
            style={{
              backgroundColor: 'var(--coral-soft)',
              borderColor: 'var(--coral-border)',
              color: 'var(--coral-text)',
            }}
          >
            <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
            <span>{errorMsg}</span>
          </div>
        )}
      </div>
    </DialogModal>
  );
}

export default ComfyModelInstallerModal;
