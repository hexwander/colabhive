/**
 * Shared SSH Multi-GPU Slot Picker (`web/src/components/providers/SSHSlotPicker.tsx`) (P2-13).
 * Used identically across `AppLaunchDrawer` and `LLMDeployPage`.
 */

import { Server } from 'lucide-react';
import type { RemoteGPUSlot } from '../../types';
import { shortenGPUModelName } from '../../lib/providers';
import { cn } from '../ui/primitives';

export interface SSHSlotPickerProps {
  slots: RemoteGPUSlot[];
  mode: 'auto' | 'manual';
  selectedIndices: number[];
  onModeChange: (mode: 'auto' | 'manual') => void;
  onToggleIndex: (idx: number) => void;
  zh: boolean;
  title?: string;
  disabled?: boolean;
  className?: string;
}

export function SSHSlotPicker({
  slots,
  mode,
  selectedIndices,
  onModeChange,
  onToggleIndex,
  zh,
  title,
  disabled = false,
  className,
}: SSHSlotPickerProps) {
  if (!slots || slots.length === 0) {
    return (
      <div
        className={cn(
          'rounded-xl border border-line-faint bg-surface-2/60 px-3 py-2 text-[11.5px] text-fg-muted flex items-center gap-2',
          className,
        )}
      >
        <Server className="w-3.5 h-3.5 text-[var(--sky-text)] shrink-0" />
        <span>
          {zh
            ? '当前 SSH 节点为纯 CPU 主机（0 张 GPU），将自动以 CPU 模式启动'
            : 'Selected SSH host is CPU-only (0 GPUs) — automatically launching in CPU mode'}
        </span>
      </div>
    );
  }

  return (
    <div
      className={cn(
        'rounded-xl border border-line-faint bg-surface-2/60 p-3 space-y-2.5',
        className,
      )}
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-[12px] font-semibold text-fg">
          <Server className="w-3.5 h-3.5 text-[var(--emerald-text)]" />
          {title || (zh ? 'SSH 多卡槽位分配' : 'SSH Multi-GPU Slot Assignment')}
        </span>
        <div className="flex items-center gap-1.5">
          <button
            type="button"
            disabled={disabled}
            onClick={() => onModeChange('auto')}
            className={cn(
              'px-2.5 py-0.5 rounded-full text-[11px] font-semibold border transition-colors cursor-pointer',
              mode === 'auto'
                ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                : 'bg-surface-1 text-fg-secondary border-line hover:text-fg',
            )}
          >
            {zh ? '自动挑选空闲卡' : 'Auto-pick Free GPU'}
          </button>
          <button
            type="button"
            disabled={disabled}
            onClick={() => onModeChange('manual')}
            className={cn(
              'px-2.5 py-0.5 rounded-full text-[11px] font-semibold border transition-colors cursor-pointer',
              mode === 'manual'
                ? 'bg-[var(--accent)] text-[var(--accent-fg)] border-[var(--accent)]'
                : 'bg-surface-1 text-fg-secondary border-line hover:text-fg',
            )}
          >
            {zh ? '手动多选 GPU #0..#7' : 'Manual GPU #0..#7'}
          </button>
        </div>
      </div>

      {mode === 'manual' && (
        <div className="grid grid-cols-2 sm:grid-cols-4 gap-1.5">
          {slots.map((slot) => {
            const picked = selectedIndices.includes(slot.index);
            return (
              <button
                key={slot.index}
                type="button"
                disabled={disabled}
                aria-pressed={picked}
                onClick={() => onToggleIndex(slot.index)}
                className={cn(
                  'rounded-lg border px-2.5 py-1.5 text-left transition-all cursor-pointer',
                  picked
                    ? 'bg-surface-2 border-[var(--accent)] shadow-[var(--shadow-control)]'
                    : 'bg-surface-1 border-line-faint hover:border-line-strong',
                )}
              >
                <div className="flex items-center justify-between gap-1 text-[11px] ch-num font-bold text-fg">
                  <span>GPU #{slot.index}</span>
                  <span
                    className="w-1.5 h-1.5 rounded-full"
                    style={{ backgroundColor: slot.idle ? 'var(--emerald)' : 'var(--amber)' }}
                  />
                </div>
                <div className="text-[10.5px] ch-num text-fg-muted truncate">
                  {shortenGPUModelName(slot.name)} · {(slot.vram_used_mb / 1024).toFixed(0)}/
                  {Math.round(slot.vram_total_mb / 1024)}G
                </div>
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}
