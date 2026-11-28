/**
 * ColabHive v1.2 Frontend Type Contracts (`web/src/types/v12.ts`)
 * Mirrors `internal/models/v11.go` (v1.2 provider extensions) and
 * `internal/models/provider_driver.go` JSON wire tags 1:1.
 */

import type { AcceleratorType } from './index';

// ============================================================================
// Multi-Provider Compute Identity (Google Colab + SSH GPU Machines)
// ============================================================================

export type ExecutableProviderType = 'colab' | 'ssh';
export type ProviderType = ExecutableProviderType | 'unknown';

export type SSHAuthMode = 'password' | 'key' | 'both';

export type CurrencyCode = 'USD' | 'CNY';

export interface HourlyRateSpec {
  amount: number;
  currency: CurrencyCode;
}

export interface ProviderMetaPatch {
  max_bid_price_usd_hr?: number;
  cost_usd_per_hr?: number;
  currency?: CurrencyCode;
  hourly_rate?: HourlyRateSpec;
  preferred_region?: string;
  remote_vendor?: string;
  ssh_work_dir?: string;
  rental_expires_at?: string;
  clear_rental_expires_at?: boolean;
  auto_terminate_idle?: boolean;
}

export interface RemoteGPUSlot {
  index: number;
  name: string;
  tier: AcceleratorType;
  vram_total_mb: number;
  vram_used_mb: number;
  utilization_pct: number;
  temp_c: number;
  power_watts?: number;
  idle: boolean;
}

export interface RemoteDiskMount {
  mount_point: string;
  filesystem?: string;
  total_gb: number;
  used_gb: number;
  free_gb: number;
  used_pct: number;
  writable?: boolean;
  recommended?: boolean;
}

export interface LocalSSHKeyInfo {
  name: string;
  display_path: string;
  key_type?: string;
  encrypted: boolean;
  fingerprint?: string;
  size_bytes: number;
}

export interface LocalSSHConfigHost {
  alias: string;
  host: string;
  port: number;
  user: string;
  identity_file?: string;
  matched_key_name?: string;
}

export interface LocalSSHDiscovery {
  ssh_dir?: string;
  keys: LocalSSHKeyInfo[];
  config_hosts: LocalSSHConfigHost[];
}

export interface ProviderAccountMeta {
  username?: string;
  weekly_quota_hours?: number;
  weekly_used_hours?: number;
  weekly_reset_label?: string;
  max_bid_price_usd_hr?: number;
  balance_usd?: number;
  cost_usd_per_hr?: number;
  preferred_region?: string;
  default_gpu_name?: string;
  api_endpoint?: string;

  // v1.2 SSH GPU node connection & persisted hardware metadata
  ssh_host?: string;
  ssh_port?: number;
  ssh_user?: string;
  ssh_auth_mode?: SSHAuthMode;
  ssh_key_name?: string;
  ssh_host_key_fp?: string;
  ssh_work_dir?: string;
  gpu_count?: number;
  free_gpu_count?: number;
  gpu_slots?: RemoteGPUSlot[];
  rental_expires_at?: string;
  currency?: CurrencyCode;
  auto_terminate_idle?: boolean;
  remote_vendor?: string;
  hostname?: string;
  os_info?: string;
  arch?: string;
  cuda_version?: string;
  driver_version?: string;
  cpu_cores?: number;
  cpu_model?: string;
  load_avg_1m?: number;
  ram_total_gb?: number;
  ram_used_gb?: number;
  ram_free_gb?: number;
  disk_total_gb?: number;
  disk_used_gb?: number;
  disk_free_gb?: number;
  disks?: RemoteDiskMount[];
  recommended_work_dir?: string;
  python_path?: string;
  python_version?: string;
  has_jupyter?: boolean;
  has_pytorch?: boolean;
  has_uv?: boolean;
  has_docker?: boolean;
  has_ollama?: boolean;
  last_latency_ms?: number;
}

// ============================================================================
// v1.2 SSH Provider Onboarding, Probing & Privacy Wipe DTOs
// ============================================================================

export interface SSHConnectRequest {
  account_id?: string;
  ssh_command?: string;
  host?: string;
  port?: number;
  user?: string;
  auth_mode?: SSHAuthMode;
  password?: string;
  private_key?: string;
  private_key_path?: string;
  private_key_passphrase?: string;
  keep_existing_secret?: boolean;
  keep_existing_key?: boolean;
  keep_existing_password?: boolean;
  trust_new_host_key?: boolean;
  alias?: string;
  clear_alias?: boolean;
  notes?: string;
  clear_notes?: boolean;
  groups?: string[];
  tags?: string[];
  remote_vendor?: string;
  rental_expires_at?: string;
  clear_rental_expires_at?: boolean;
  price_per_hr?: number;
  currency?: CurrencyCode;
  work_dir?: string;
  auto_terminate_idle?: boolean;
  auto_terminate_idle_opt?: boolean;
  proxy_id?: string;
  clear_proxy?: boolean;
  expected_host_key_fp?: string;
}

export interface SSHProbeResult {
  reachable: boolean;
  host: string;
  port: number;
  user: string;
  auth_mode_used?: SSHAuthMode;
  host_key_fp?: string;
  expected_host_key_fp?: string;
  host_key_algo?: string;
  host_key_changed?: boolean;
  needs_passphrase?: boolean;
  hostname?: string;
  os_info?: string;
  arch?: string;
  cuda_version?: string;
  driver_version?: string;
  python_path?: string;
  python_version?: string;
  has_jupyter: boolean;
  has_pytorch?: boolean;
  has_uv?: boolean;
  has_docker?: boolean;
  has_ollama?: boolean;
  work_dir?: string;
  recommended_work_dir?: string;
  disk_free_gb?: number;
  disk_used_gb?: number;
  disk_total_gb?: number;
  disks?: RemoteDiskMount[];
  ram_total_gb?: number;
  ram_used_gb?: number;
  ram_free_gb?: number;
  cpu_cores?: number;
  cpu_model?: string;
  load_avg_1m?: number;
  gpu_count: number;
  free_gpu_count: number;
  gpus?: RemoteGPUSlot[];
  latency_ms: number;
  error?: string;
  checked_at: string;
}

export interface ProviderWipeResult {
  account_id: string;
  provider: ProviderType;
  success: boolean;
  terminated_instance?: boolean;
  instance_id?: string;
  wiped_paths?: string[];
  killed_processes?: number;
  bytes_freed?: number;
  warnings?: string[];
  error?: string;
  duration_ms: number;
  completed_at: string;
}
