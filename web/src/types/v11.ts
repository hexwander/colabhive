/**
 * ColabHive v1.1 Frontend Type Contracts (`web/src/types/v11.ts`)
 * Mirrors `internal/models/v11.go` JSON wire tags 1:1.
 */

import type { AcceleratorType, RoutingStrategy } from './index';
import type { ProviderAccountMeta, ProviderType } from './v12';

// ============================================================================
// Compute Provider Identity (re-exported from v12.ts for compatibility)
// ============================================================================

export type { ProviderAccountMeta, ProviderType };

// ============================================================================
// Pillar 1: Private AI Chat & Zero-Tunnel Local `/v1` + Ollama Gateway
// ============================================================================

export type LLMEngineType = 'ollama' | 'vllm' | 'llamacpp';

export type LLMGatewayState =
  | 'stopped'
  | 'starting'
  | 'pulling'
  | 'ready'
  | 'failover'
  | 'error';

export interface LLMModelSpec {
  id: string;
  display_name: string;
  display_name_zh: string;
  provider_family: string;
  summary: string;
  summary_zh: string;
  parameter_size: string;
  quantization: string;
  context_length: number;
  min_vram_gb: number;
  recommended_gpu: AcceleratorType;
  free_tier_ready: boolean;
  default_engine: LLMEngineType;
  ollama_tag: string;
  huggingface_repo?: string;
  tags: string[];
}

export interface LLMGatewayStatus {
  running: boolean;
  state: LLMGatewayState;
  status_step?: string;
  status_step_zh?: string;
  active_model_id?: string;
  active_model_name?: string;
  engine?: LLMEngineType;
  strategy?: RoutingStrategy;
  session_id?: string;
  account_id?: string;
  account_label?: string;
  provider?: ProviderType;
  assigned_gpu?: AcceleratorType;
  gpu_indices?: number[];
  hourly_cost_usd?: number;
  remote_gpu_name?: string;
  free_tier_active: boolean;
  auto_failover: boolean;
  failover_count: number;
  last_failover_note?: string;
  openai_base_url: string;
  anthropic_base_url: string;
  ollama_base_url: string;
  idle_auto_stop_min: number;
  requests_served: number;
  tokens_generated: number;
  avg_tokens_per_sec: number;
  started_at?: string;
  last_active_at?: string;
  error_message?: string;
  deploy_logs?: string[];
  reused_session?: boolean;
  lease_id?: string;
}

export interface LLMStartRequest {
  model_id: string;
  session_id?: string;
  preferred_gpu?: AcceleratorType;
  account_id?: string;
  strategy?: RoutingStrategy;
  engine?: LLMEngineType;
  auto_failover?: boolean;
  idle_auto_stop_min?: number;
  // v1.2 Multi-Provider & Hybrid Cloud Failover controls
  provider?: ProviderType;
  gpu_count?: number;
  gpu_indices?: number[];
  max_price_usd_hr?: number;
  allow_external_fallback?: boolean;
}

// ============================================================================
// Pillar 2: 1-Click AI App Store & Zero-Tunnel Private Local Port Bridge
// ============================================================================

export type AppCategory = 'video' | 'image' | 'audio' | 'workspace' | 'custom';

export type AppInstanceState =
  | 'starting'
  | 'running'
  | 'failover'
  | 'stopping'
  | 'stopped'
  | 'error';

export interface RecipeAsset {
  filename: string;
  category: string;
  url: string;
  size_gb?: number;
  sha256?: string;
  required: boolean;
  role_label?: string;
  role_label_zh?: string;
}

export interface AppModelOption {
  id: string;
  name: string;
  name_zh: string;
  summary?: string;
  summary_zh?: string;
  min_vram_gb: number;
  recommended_gpu: AcceleratorType;
  download_url?: string;
  target_subdir?: string;
  filename?: string;
  recipe_id?: string;
  recipe_revision?: string;
  workflow_title?: string;
  workflow_title_zh?: string;
  est_download_gb?: number;
  disk_required_gb?: number;
  has_verified_workflow?: boolean;
  assets?: RecipeAsset[];
}

export type PluginKind = 'engine' | 'ui' | 'bundle';

export interface PluginUIConfig {
  mode?: 'remote_proxy' | 'local_bundle' | 'builtin_route';
  bundle_dir?: string;
  entry?: string;
  route?: string;
}

export interface AppTemplate {
  id: string;
  name: string;
  name_zh: string;
  tagline: string;
  tagline_zh: string;
  description: string;
  description_zh: string;
  category: AppCategory;
  icon: string;
  default_remote_port: number;
  default_local_port: number;
  min_vram_gb: number;
  recommended_gpu: AcceleratorType;
  free_tier_compatible: boolean;
  est_boot_sec: number;
  highlights: string[];
  highlights_zh: string[];
  supports_port_bridge: boolean;
  plugin_integration_tip_en?: string;
  plugin_integration_tip_zh?: string;
  author?: string;
  version?: string;
  is_plugin?: boolean;
  kind?: PluginKind;
  provides?: string[];
  consumes?: string[];
  optional_capabilities?: string[];
  permissions?: string[];
  media_api_base?: string;
  ui?: PluginUIConfig;
  model_options?: AppModelOption[];
  supports_custom_model_url?: boolean;
}

export interface AppPluginManifest {
  id: string;
  name: string;
  name_zh: string;
  tagline?: string;
  tagline_zh?: string;
  description?: string;
  description_zh?: string;
  category: AppCategory;
  icon?: string;
  repo_url?: string;
  start_command?: string;
  remote_port: number;
  local_port?: number;
  min_vram_gb?: number;
  recommended_gpu?: AcceleratorType;
  free_tier_compatible?: boolean;
  est_boot_sec?: number;
  highlights?: string[];
  highlights_zh?: string[];
  supports_port_bridge?: boolean;
  plugin_integration_tip_en?: string;
  plugin_integration_tip_zh?: string;
  author?: string;
  version?: string;
}

export type AppSessionLostPolicy = 'ask' | 'stop' | 'auto_resume';
export type AppReadinessLevel = '' | 'service_ready' | 'recipe_ready';

export type OperationKind = 'app_launch' | 'comfy_model_install';
export type OperationPhase =
  | 'accepted'
  | 'attaching'
  | 'allocating'
  | 'waiting'
  | 'preparing'
  | 'assets'
  | 'verifying'
  | 'awaiting_confirmation'
  | 'ready'
  | 'cancel_requested'
  | 'cleanup'
  | 'canceled'
  | 'cleanup_failed'
  | 'failed';

export interface OperationBinding {
  operation_id: string;
  instance_id?: string;
  session_id?: string;
  lease_id?: string;
  binding_generation: number;
  reused_session?: boolean;
  template_id?: string;
}

export interface OperationProgress {
  stage?: 'acquire_gpu' | 'setup_env' | 'download_models' | 'verify' | 'ready' | string;
  stage_index?: number;
  stage_total?: number;
  asset_index?: number;
  asset_total?: number;
  asset_name?: string;
  downloaded_bytes?: number;
  total_bytes?: number;
  speed_bps?: number;
  eta_seconds?: number;
  percent?: number | null;
  message?: string;
  message_zh?: string;
}

export interface OperationCleanup {
  status: 'none' | 'detached' | 'released' | 'cleanup_pending' | 'cleanup_failed' | string;
  message?: string;
  message_zh?: string;
  retained_gpu?: boolean;
  still_billing?: boolean;
  error?: string;
}

export interface ComfyModelInstallInputItem {
  filename?: string;
  category?: string;
  url?: string;
}

export interface ComfyModelInstallRequest {
  instance_id: string;
  workflow_name?: string;
  items: ComfyModelInstallInputItem[];
}

export interface ComfyModelInstallItem {
  filename: string;
  category: string;
  url: string;
  source_host: string;
  size_bytes?: number;
  size_known: boolean;
  already_present?: boolean;
  status: 'pending' | 'present' | 'downloading' | 'installed' | 'failed' | 'skipped' | string;
  error?: string;
}

export interface ComfyModelUnknownItem {
  name: string;
  category?: string;
  reason: string;
  reason_zh?: string;
}

export interface ComfyModelInstallPlan {
  plan_version: string;
  instance_id: string;
  session_id: string;
  workflow_name?: string;
  target_dir: string;
  items: ComfyModelInstallItem[];
  unknown_items?: ComfyModelUnknownItem[];
  total_download_bytes: number;
  unknown_size_count?: number;
  disk_free_bytes?: number;
  disk_known: boolean;
  disk_sufficient: boolean;
  required_vram_gb?: number;
  session_vram_gb?: number;
  vram_sufficient: boolean;
  created_at: string;
  expires_at: string;
}

export interface AppOperation {
  id: string;
  kind: OperationKind;
  phase: OperationPhase;
  revision: number;
  control_generation: number;
  idempotency_key?: string;
  instance_id?: string;
  template_id?: string;
  target_label?: string;
  binding?: OperationBinding;
  progress?: OperationProgress;
  cleanup?: OperationCleanup;
  plan?: ComfyModelInstallPlan;
  instance?: AppInstance;
  error?: string;
  error_code?: string;
  logs?: string[];
  log_total?: number;
  created_at: string;
  updated_at: string;
  completed_at?: string;
}

export interface CreateOperationRequest {
  kind: OperationKind;
  launch?: AppLaunchRequest;
  comfy_model?: ComfyModelInstallRequest;
}

export interface PatchOperationRequest {
  action: 'confirm' | 'cancel';
  plan_version?: string;
  expected_control_generation?: number;
  release_gpu?: boolean;
}

export interface AppInstance {
  id: string;
  template_id: string;
  name: string;
  name_zh: string;
  category: AppCategory;
  state: AppInstanceState;
  status_step?: string;
  status_step_zh?: string;
  progress_pct: number;
  progress?: OperationProgress;
  session_id?: string;
  account_id?: string;
  account_label?: string;
  provider?: ProviderType;
  assigned_gpu?: AcceleratorType;
  gpu_indices?: number[];
  hourly_cost_usd?: number;
  remote_gpu_name?: string;
  free_tier_active: boolean;
  remote_port: number;
  local_port?: number;
  local_bridge_active: boolean;
  local_url?: string;
  web_proxy_url: string;
  idle_auto_stop_min: number;
  auto_resume_enabled: boolean;
  on_session_lost?: AppSessionLostPolicy;
  cleanup_status?: 'none' | 'detached' | 'released' | 'cleanup_pending' | 'cleanup_failed' | string;
  readiness_level?: AppReadinessLevel;
  recipe_id?: string;
  recipe_revision?: string;
  recipe_title?: string;
  recipe_workflow_file?: string;
  binding_generation?: number;
  failover_count: number;
  last_failover_note?: string;
  selected_model_id?: string;
  selected_model_name?: string;
  model_download_url?: string;
  checkpoint_dir?: string;
  custom_repo_url?: string;
  custom_command?: string;
  provides?: string[];
  media_api_base?: string;
  studio_route?: string;
  launch_mode?: 'headless' | 'native_webui';
  error_message?: string;
  deploy_logs?: string[];
  reused_session?: boolean;
  launch_op_id?: string;
  lease_id?: string;
  started_at: string;
  last_active_at: string;
}

export interface AppLaunchRequest {
  template_id: string;
  name?: string;
  session_id?: string;
  launch_op_id?: string;
  preferred_gpu?: AcceleratorType;
  account_id?: string;
  strategy?: RoutingStrategy;
  selected_model_id?: string;
  model_download_url?: string;
  preferred_local_port?: number;
  idle_auto_stop_min?: number;
  auto_resume_enabled?: boolean;
  on_session_lost?: AppSessionLostPolicy;
  ignore_vram_warning?: boolean;
  custom_repo_url?: string;
  custom_command?: string;
  custom_remote_port?: number;
  launch_mode?: 'headless' | 'native_webui';
  auto_fallback?: boolean;
  queue_retry_enabled?: boolean;
  queue_max_wait_sec?: number;
  // v1.2 Multi-Provider & Hybrid Cloud Failover controls
  provider?: ProviderType;
  gpu_count?: number;
  gpu_indices?: number[];
  max_price_usd_hr?: number;
  allow_external_fallback?: boolean;
}

// ============================================================================
// Plugin Platform v2 Host SDK (`/sdk/v1/*`)
// ============================================================================

export type AssetKind = 'image' | 'video' | 'audio';

export interface MediaAsset {
  id: string;
  kind: AssetKind;
  mime_type: string;
  filename: string;
  size_bytes: number;
  prompt?: string;
  negative_prompt?: string;
  model_id?: string;
  model_name?: string;
  mode?: string;
  resolution?: string;
  steps?: number;
  seed?: number;
  duration_sec?: number;
  generation_ms?: number;
  engine_id?: string;
  instance_id?: string;
  job_id?: string;
  source_plugin_id?: string;
  parent_asset_id?: string;
  file_url: string;
  created_at: string;
}

export interface CapabilityProvider {
  capability: string;
  plugin_id: string;
  instance_id?: string;
  name: string;
  name_zh: string;
  state: string;
  gpu?: string;
  account_label?: string;
  media_api_base?: string;
  native_url?: string;
}

export interface UIPluginDescriptor {
  id: string;
  name: string;
  name_zh: string;
  author?: string;
  version?: string;
  description?: string;
  description_zh?: string;
  mode: 'builtin_route' | 'local_bundle' | 'remote_proxy';
  route?: string;
  consumes?: string[];
  optional_capabilities?: string[];
  permissions?: string[];
  builtin: boolean;
}

export interface CapabilitiesSnapshot {
  sdk_version: string;
  providers: CapabilityProvider[];
  ui_plugins: UIPluginDescriptor[];
  ui_preferences: Record<string, string>;
  llm_ready: boolean;
  llm_model_name?: string;
}

export interface SandboxSession {
  plugin_id: string;
  name: string;
  name_zh: string;
  origin: string;
  url: string;
  permissions: string[];
}

export interface MediaEngineSummary {
  instance_id: string;
  template_id: string;
  name: string;
  name_zh: string;
  state: string;
  launch_mode: 'headless' | 'native_webui' | string;
  media_api_ready: boolean;
  provides: string[];
  assigned_gpu: string;
  account_label: string;
  free_tier_active: boolean;
  idle_auto_stop_min: number;
  native_url?: string;
  studio_route?: string;
  powered_by?: string;
  started_at: string;
}

export interface MediaModelInfo {
  id: string;
  name: string;
  family?: string;
  family_label?: string;
  description?: string;
  main_output?: string[];
  outputs?: string[];
  inputs?: string[];
  capabilities?: Record<string, boolean>;
  cached: boolean;
  featured?: boolean;
  default_resolution?: string;
  default_steps?: number;
}

export type MediaJobState = 'queued' | 'running' | 'done' | 'error' | 'canceled';

export interface MediaJobRequest {
  instance_id: string;
  model_id: string;
  model_name?: string;
  mode?: 't2i' | 'i2i' | 't2v' | 'i2v' | 'audio';
  prompt: string;
  negative_prompt?: string;
  resolution?: string;
  steps?: number;
  seed?: number;
  guidance_scale?: number;
  video_length?: number;
  duration_sec?: number;
  fps?: number;
  input_asset_id?: string;
  source_plugin_id?: string;
  extra_settings?: Record<string, unknown>;
}

export interface MediaJob {
  id: string;
  remote_job_id?: string;
  instance_id: string;
  engine_id: string;
  model_id: string;
  model_name?: string;
  mode: string;
  prompt: string;
  negative_prompt?: string;
  resolution?: string;
  steps?: number;
  seed?: number;
  input_asset_id?: string;
  source_plugin_id?: string;
  state: MediaJobState;
  phase?: string;
  status_text?: string;
  progress: number;
  current_step?: number;
  total_steps?: number;
  preview_data_url?: string;
  logs?: string[];
  error?: string;
  asset_ids?: string[];
  assets?: MediaAsset[];
  duration_ms?: number;
  created_at: string;
  updated_at: string;
  completed_at?: string;
}

export interface MediaJobEvent {
  type: 'snapshot' | 'progress' | 'preview' | 'log' | 'done' | 'error' | 'canceled';
  job_id: string;
  state?: MediaJobState;
  phase?: string;
  status?: string;
  progress?: number;
  current_step?: number;
  total_steps?: number;
  preview_data_url?: string;
  log_line?: string;
  error?: string;
  assets?: MediaAsset[];
  timestamp: string;
}

export interface EnhancePromptResponse {
  enhanced_prompt: string;
  model_id: string;
  model_name: string;
}

// ============================================================================
// Pillar 4: Auto-Checkpoint Preemption Relay & Shareable Savings Receipt
// ============================================================================

export interface CheckpointPolicy {
  auto_resume_enabled: boolean;
  sync_interval_sec: number;
  watch_paths: string[];
  max_snapshots_per_job: number;
  updated_at: string;
}

export interface CheckpointRecord {
  id: string;
  job_id: string;
  job_title: string;
  job_kind: 'app' | 'experiment' | 'session' | 'llm';
  source_session_id: string;
  source_account_label: string;
  resumed_session_id?: string;
  resumed_account_label?: string;
  assigned_gpu?: AcceleratorType;
  remote_path: string;
  local_snapshot_dir?: string;
  file_count: number;
  total_bytes: number;
  progress_pct: number;
  relay_count: number;
  status: 'synced' | 'relaying' | 'resumed' | 'failed';
  last_relay_note_en?: string;
  last_relay_note_zh?: string;
  resume_command?: string;
  created_at: string;
  updated_at: string;
}

export interface CheckpointSyncRequest {
  session_id: string;
  job_id?: string;
  job_title?: string;
  job_kind?: string;
  remote_path?: string;
  progress_pct?: number;
  resume_command?: string;
}

export interface CheckpointResumeRequest {
  preferred_gpu?: AcceleratorType;
  strategy?: RoutingStrategy;
  resume_command?: string;
}

export interface SavingsReceiptStats {
  generated_at: string;
  pool_title: string;
  total_accounts: number;
  providers_connected: string[];
  total_gpu_hours: number;
  free_gpu_hours_harvested: number;
  g4_equivalent_hours: number;
  total_cu_burned: number;
  saved_idle_waste_cu: number;
  waste_zero_efficiency_pct: number;
  auto_resume_relays: number;
  auto_teardowns: number;
  zombie_aborts: number;
  estimated_saved_usd: number;
  estimated_saved_cny: number;
  top_gpus_used: string[];
  rank_badge_en: string;
  rank_badge_zh: string;
  share_copy_en: string;
  share_copy_zh: string;
}
