package models

import (
	"errors"
	"strings"
	"time"
)

// ErrUnsupportedProvider is returned when an operation (such as workspace wipe) does not support an account's provider.
var ErrUnsupportedProvider = errors.New("unsupported provider")

// ============================================================================
// Compute Provider Identity (Google Colab + v1.2 SSH GPU Machines)
// ============================================================================

// ProviderType identifies the upstream GPU compute platform backing an account.
type ProviderType string

const (
	ProviderColab ProviderType = "colab" // Google Colab (Free T4 + Pro/Pro+/Ultra G4/A100/H100)
	ProviderSSH   ProviderType = "ssh"   // Generic BYO / AutoDL / Xianyu / Remote SSH GPU host
)

// NormalizeProviderType normalizes raw provider strings and known aliases into canonical
// ProviderType constants, defaulting empty values to ProviderColab.
// Any unknown legacy non-Colab string preserved in an existing SQLite DB is returned lowercased
// so callers checking `!= ProviderColab` safely distinguish legacy rows without misrouting them.
func NormalizeProviderType(raw string) ProviderType {
	clean := strings.ToLower(strings.TrimSpace(raw))
	switch clean {
	case "", "colab", "google", "google-colab", "google_colab":
		return ProviderColab
	case "ssh", "byo-ssh", "byo_ssh", "byo", "generic-ssh", "generic_ssh",
		"remote-ssh", "remote_ssh", "custom-ssh", "custom_ssh",
		"autodl", "autodl.com", "xianyu":
		return ProviderSSH
	default:
		return ProviderType(clean)
	}
}

// RemoteGPUSlot captures live per-card GPU telemetry and idle allocation state
// reported by an SSH GPU host.
type RemoteGPUSlot struct {
	Index          int             `json:"index"`
	Name           string          `json:"name"`
	Tier           AcceleratorType `json:"tier"`
	VRAMTotalMB    int             `json:"vram_total_mb"`
	VRAMUsedMB     int             `json:"vram_used_mb"`
	UtilizationPct int             `json:"utilization_pct"`
	TempC          int             `json:"temp_c"`
	PowerWatts     int             `json:"power_watts,omitempty"`
	Idle           bool            `json:"idle"`
}

// RemoteDiskMount captures capacity and free space for a mounted partition on an SSH host
// (e.g. `/` system disk vs `/root/autodl-tmp` or `/workspace` data disk).
type RemoteDiskMount struct {
	MountPoint  string  `json:"mount_point"`
	Filesystem  string  `json:"filesystem,omitempty"`
	TotalGB     float64 `json:"total_gb"`
	UsedGB      float64 `json:"used_gb"`
	FreeGB      float64 `json:"free_gb"`
	UsedPct     float64 `json:"used_pct"`
	Writable    bool    `json:"writable,omitempty"`
	Recommended bool    `json:"recommended,omitempty"`
}

// HourlyRateSpec carries an explicit amount + currency pair so currency changes can never
// silently re-interpret an existing numeric price in the wrong unit (K01).
type HourlyRateSpec struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"` // "USD" | "CNY"
}

// ProviderMetaPatch represents optional writable fields on ProviderAccountMeta (distinct from
// read-only probed hardware telemetry) so PATCH requests can distinguish omitted vs zero/false/clear (K02).
type ProviderMetaPatch struct {
	MaxBidPriceUSDHr     *float64        `json:"max_bid_price_usd_hr,omitempty"`
	CostUSDPerHr         *float64        `json:"cost_usd_per_hr,omitempty"`
	Currency             *string         `json:"currency,omitempty"`
	HourlyRate           *HourlyRateSpec `json:"hourly_rate,omitempty"`
	PreferredRegion      *string         `json:"preferred_region,omitempty"`
	RemoteVendor         *string         `json:"remote_vendor,omitempty"`
	SSHWorkDir           *string         `json:"ssh_work_dir,omitempty"`
	RentalExpiresAt      *time.Time      `json:"rental_expires_at,omitempty"`
	ClearRentalExpiresAt bool            `json:"clear_rental_expires_at,omitempty"`
	AutoTerminateIdle    *bool           `json:"auto_terminate_idle,omitempty"`
}

// ProviderAccountMeta stores optional platform metadata on an Account row
// (including v1.2 SSH GPU node metadata and persisted live hardware specs).
type ProviderAccountMeta struct {
	Username         string  `json:"username,omitempty"`
	WeeklyQuotaHours float64 `json:"weekly_quota_hours,omitempty"`
	WeeklyUsedHours  float64 `json:"weekly_used_hours,omitempty"`
	WeeklyResetLabel string  `json:"weekly_reset_label,omitempty"`
	MaxBidPriceUSDHr float64 `json:"max_bid_price_usd_hr,omitempty"`
	BalanceUSD       float64 `json:"balance_usd,omitempty"`
	CostUSDPerHr     float64 `json:"cost_usd_per_hr,omitempty"`
	PreferredRegion  string  `json:"preferred_region,omitempty"`
	DefaultGPUName   string  `json:"default_gpu_name,omitempty"`
	APIEndpoint      string  `json:"api_endpoint,omitempty"`

	// v1.2 SSH GPU node connection & hardware metadata (backward-compatible omitempty)
	SSHHost            string            `json:"ssh_host,omitempty"`
	SSHPort            int               `json:"ssh_port,omitempty"`
	SSHUser            string            `json:"ssh_user,omitempty"`
	SSHAuthMode        string            `json:"ssh_auth_mode,omitempty"` // "password" | "key" | "both"
	SSHKeyName         string            `json:"ssh_key_name,omitempty"`  // display label only (never secret)
	SSHHostKeyFP       string            `json:"ssh_host_key_fp,omitempty"`
	SSHHostKeyAlgo     string            `json:"ssh_host_key_algo,omitempty"`
	SSHWorkDir         string            `json:"ssh_work_dir,omitempty"`
	GPUCount           int               `json:"gpu_count,omitempty"`
	FreeGPUCount       int               `json:"free_gpu_count,omitempty"`
	GPUSlots           []RemoteGPUSlot   `json:"gpu_slots,omitempty"`
	RentalExpiresAt    *time.Time        `json:"rental_expires_at,omitempty"`
	Currency           string            `json:"currency,omitempty"` // "USD" | "CNY"
	AutoTerminateIdle  bool              `json:"auto_terminate_idle,omitempty"`
	RemoteVendor       string            `json:"remote_vendor,omitempty"` // e.g. "AutoDL", "Xianyu/BYO", "RunPod", "Vast.ai"
	Hostname           string            `json:"hostname,omitempty"`
	OSInfo             string            `json:"os_info,omitempty"`
	Arch               string            `json:"arch,omitempty"`
	CUDAVersion        string            `json:"cuda_version,omitempty"`
	DriverVersion      string            `json:"driver_version,omitempty"`
	CPUCores           int               `json:"cpu_cores,omitempty"`
	CPUModel           string            `json:"cpu_model,omitempty"`
	LoadAvg1m          float64           `json:"load_avg_1m,omitempty"`
	RAMTotalGB         float64           `json:"ram_total_gb,omitempty"`
	RAMUsedGB          float64           `json:"ram_used_gb,omitempty"`
	RAMFreeGB          float64           `json:"ram_free_gb,omitempty"`
	DiskTotalGB        float64           `json:"disk_total_gb,omitempty"`
	DiskUsedGB         float64           `json:"disk_used_gb,omitempty"`
	DiskFreeGB         float64           `json:"disk_free_gb,omitempty"`
	Disks              []RemoteDiskMount `json:"disks,omitempty"`
	RecommendedWorkDir string            `json:"recommended_work_dir,omitempty"`
	PythonPath         string            `json:"python_path,omitempty"`
	PythonVersion      string            `json:"python_version,omitempty"`
	HasJupyter         bool              `json:"has_jupyter,omitempty"`
	HasPyTorch         bool              `json:"has_pytorch,omitempty"`
	HasUV              bool              `json:"has_uv,omitempty"`
	HasDocker          bool              `json:"has_docker,omitempty"`
	HasOllama          bool              `json:"has_ollama,omitempty"`
	LastLatencyMs      int64             `json:"last_latency_ms,omitempty"`
}

// ============================================================================
// v1.1 Pillar 1: Private AI Chat & Zero-Tunnel Local `/v1` + Ollama Gateway
// ============================================================================

// LLMEngineType identifies the inference engine booted inside a pooled GPU VM.
type LLMEngineType string

const (
	LLMEngineOllama   LLMEngineType = "ollama"
	LLMEngineVLLM     LLMEngineType = "vllm"
	LLMEngineLlamaCpp LLMEngineType = "llamacpp"
)

// LLMGatewayState represents the lifecycle state of the local `/v1` & Ollama gateway.
type LLMGatewayState string

const (
	LLMStateStopped  LLMGatewayState = "stopped"
	LLMStateStarting LLMGatewayState = "starting"
	LLMStatePulling  LLMGatewayState = "pulling"
	LLMStateReady    LLMGatewayState = "ready"
	LLMStateFailover LLMGatewayState = "failover"
	LLMStateError    LLMGatewayState = "error"
)

// LLMModelSpec defines a curated open-source LLM in the 1-click Private AI Chat catalog.
type LLMModelSpec struct {
	ID              string          `json:"id"`
	DisplayName     string          `json:"display_name"`
	DisplayNameZh   string          `json:"display_name_zh"`
	ProviderFamily  string          `json:"provider_family"` // e.g. "Qwen", "DeepSeek", "Gemma", "Llama"
	Summary         string          `json:"summary"`
	SummaryZh       string          `json:"summary_zh"`
	ParameterSize   string          `json:"parameter_size"` // e.g. "8B", "14B", "32B", "72B"
	Quantization    string          `json:"quantization"`   // e.g. "Q4_K_M", "BF16", "AWQ"
	ContextLength   int             `json:"context_length"`
	MinVRAMGB       int             `json:"min_vram_gb"`
	RecommendedGPU  AcceleratorType `json:"recommended_gpu"`
	FreeTierReady   bool            `json:"free_tier_ready"` // True if runs smoothly on 16GB Free Colab T4!
	DefaultEngine   LLMEngineType   `json:"default_engine"`
	OllamaTag       string          `json:"ollama_tag"`
	HuggingFaceRepo string          `json:"huggingface_repo,omitempty"`
	Tags            []string        `json:"tags"`
}

// LLMGatewayStatus reports live state of the Private AI Chat & `/v1` Gateway.
type LLMGatewayStatus struct {
	Running          bool            `json:"running"`
	State            LLMGatewayState `json:"state"`
	StatusStep       string          `json:"status_step,omitempty"`
	StatusStepZh     string          `json:"status_step_zh,omitempty"`
	ActiveModelID    string          `json:"active_model_id,omitempty"`
	ActiveModelName  string          `json:"active_model_name,omitempty"`
	Engine           LLMEngineType   `json:"engine,omitempty"`
	Strategy         RoutingStrategy `json:"strategy,omitempty"`
	SessionID        string          `json:"session_id,omitempty"`
	LeaseID          string          `json:"lease_id,omitempty"`
	ReusedSession    bool            `json:"reused_session,omitempty"`
	AccountID        string          `json:"account_id,omitempty"`
	AccountLabel     string          `json:"account_label,omitempty"`
	Provider         ProviderType    `json:"provider,omitempty"`
	AssignedGPU      AcceleratorType `json:"assigned_gpu,omitempty"`
	GPUIndices       []int           `json:"gpu_indices,omitempty"`
	HourlyCostUSD    float64         `json:"hourly_cost_usd,omitempty"`
	RemoteGPUName    string          `json:"remote_gpu_name,omitempty"`
	FreeTierActive   bool            `json:"free_tier_active"`
	AutoFailover     bool            `json:"auto_failover"`
	FailoverCount    int             `json:"failover_count"`
	LastFailoverNote string          `json:"last_failover_note,omitempty"`
	OpenAIBaseURL    string          `json:"openai_base_url"`
	AnthropicBaseURL string          `json:"anthropic_base_url"`
	OllamaBaseURL    string          `json:"ollama_base_url"`
	IdleAutoStopMin  int             `json:"idle_auto_stop_min"`
	RequestsServed   int64           `json:"requests_served"`
	TokensGenerated  int64           `json:"tokens_generated"`
	AvgTokensPerSec  float64         `json:"avg_tokens_per_sec"`
	StartedAt        *time.Time      `json:"started_at,omitempty"`
	LastActiveAt     *time.Time      `json:"last_active_at,omitempty"`
	ErrorMessage     string          `json:"error_message,omitempty"`
	DeployLogs       []string        `json:"deploy_logs,omitempty"`
}

// LLMStartRequest configures 1-click startup or hot-switching of the Private AI Chat gateway.
type LLMStartRequest struct {
	ModelID         string          `json:"model_id"`
	SessionID       string          `json:"session_id,omitempty"` // Optional: 0ms attach to an existing idle/workbench-grabbed GPU session
	PreferredGPU    AcceleratorType `json:"preferred_gpu,omitempty"`
	AccountID       string          `json:"account_id,omitempty"`
	Strategy        RoutingStrategy `json:"strategy,omitempty"`
	Engine          LLMEngineType   `json:"engine,omitempty"`
	AutoFailover    *bool           `json:"auto_failover,omitempty"`
	IdleAutoStopMin int             `json:"idle_auto_stop_min,omitempty"`

	// v1.2 Multi-provider & multi-GPU allocation controls (backward-compatible omitempty)
	Provider              ProviderType `json:"provider,omitempty"`
	GPUCount              int          `json:"gpu_count,omitempty"`
	GPUIndices            []int        `json:"gpu_indices,omitempty"`
	MaxPriceUSDHr         float64      `json:"max_price_usd_hr,omitempty"`
	AllowExternalFallback bool         `json:"allow_external_fallback,omitempty"`
}

// ============================================================================
// v1.1 Pillar 2: 1-Click AI App Store & Zero-Tunnel Private Local Port Bridge
// ============================================================================

// AppCategory classifies 1-Click AI App templates for non-technical users.
type AppCategory string

const (
	AppCategoryVideo     AppCategory = "video"
	AppCategoryImage     AppCategory = "image"
	AppCategoryAudio     AppCategory = "audio"
	AppCategoryWorkspace AppCategory = "workspace"
	AppCategoryCustom    AppCategory = "custom"
)

// RecipeAsset describes a single versioned model weight file belonging to a verified Recipe.
type RecipeAsset struct {
	Filename   string  `json:"filename"`
	Category   string  `json:"category"` // e.g. "diffusion_models" | "text_encoders" | "vae" | "loras" | "checkpoints"
	URL        string  `json:"url"`
	SizeGB     float64 `json:"size_gb,omitempty"`
	SHA256     string  `json:"sha256,omitempty"`
	Required   bool    `json:"required"`
	RoleLabel  string  `json:"role_label,omitempty"`
	RoleLabelZh string `json:"role_label_zh,omitempty"`
}

// AppModelOption declares an explicit selectable model/weight preset for an App Store template or plugin.
type AppModelOption struct {
	ID                  string          `json:"id"`
	Name                string          `json:"name"`
	NameZh              string          `json:"name_zh"`
	Summary             string          `json:"summary,omitempty"`
	SummaryZh           string          `json:"summary_zh,omitempty"`
	MinVRAMGB           int             `json:"min_vram_gb"`
	RecommendedGPU      AcceleratorType `json:"recommended_gpu"`
	DownloadURL         string          `json:"download_url,omitempty"`
	TargetSubdir        string          `json:"target_subdir,omitempty"`
	Filename            string          `json:"filename,omitempty"`
	RecipeID            string          `json:"recipe_id,omitempty"`
	RecipeRevision      string          `json:"recipe_revision,omitempty"`
	WorkflowTitle       string          `json:"workflow_title,omitempty"`
	WorkflowTitleZh     string          `json:"workflow_title_zh,omitempty"`
	EstDownloadGB       float64         `json:"est_download_gb,omitempty"`
	DiskRequiredGB      float64         `json:"disk_required_gb,omitempty"`
	HasVerifiedWorkflow bool            `json:"has_verified_workflow,omitempty"`
	Assets              []RecipeAsset   `json:"assets,omitempty"`
}

// PluginKind classifies orthogonal Plugin Platform v2 plugins:
// - "engine": runs on a cloud GPU VM and implements capability protocols (e.g. media.image.v1)
// - "ui": runs locally (0ms instant load in an isolated loopback origin) consuming capabilities
// - "bundle": ships both a cloud engine and a companion local UI bundle
type PluginKind string

const (
	PluginKindEngine PluginKind = "engine"
	PluginKindUI     PluginKind = "ui"
	PluginKindBundle PluginKind = "bundle"
)

// PluginUIConfig declares how a plugin's user interface is rendered by ColabHive.
type PluginUIConfig struct {
	Mode      string `json:"mode,omitempty"`       // "remote_proxy" | "local_bundle" | "builtin_route"
	BundleDir string `json:"bundle_dir,omitempty"` // Relative dir inside plugin folder (e.g. "ui/dist")
	Entry     string `json:"entry,omitempty"`      // Default "index.html"
	Route     string `json:"route,omitempty"`      // Built-in SPA route (e.g. "/studio/media")
}

// AppTemplate defines a 1-click cloud GPU application card (built-in core app or JSON plugin).
type AppTemplate struct {
	ID                     string           `json:"id"`
	Name                   string           `json:"name"`
	NameZh                 string           `json:"name_zh"`
	Tagline                string           `json:"tagline"`
	TaglineZh              string           `json:"tagline_zh"`
	Description            string           `json:"description"`
	DescriptionZh          string           `json:"description_zh"`
	Category               AppCategory      `json:"category"`
	Icon                   string           `json:"icon"`
	DefaultRemotePort      int              `json:"default_remote_port"`
	DefaultLocalPort       int              `json:"default_local_port"`
	MinVRAMGB              int              `json:"min_vram_gb"`
	RecommendedGPU         AcceleratorType  `json:"recommended_gpu"`
	FreeTierCompatible     bool             `json:"free_tier_compatible"`
	EstBootSec             int              `json:"est_boot_sec"`
	Highlights             []string         `json:"highlights"`
	HighlightsZh           []string         `json:"highlights_zh"`
	SupportsPortBridge     bool             `json:"supports_port_bridge"`
	PluginIntegrationTipEn string           `json:"plugin_integration_tip_en,omitempty"`
	PluginIntegrationTipZh string           `json:"plugin_integration_tip_zh,omitempty"`
	IsPlugin               bool             `json:"is_plugin,omitempty"`
	Author                 string           `json:"author,omitempty"`
	Version                string           `json:"version,omitempty"`
	Kind                   PluginKind       `json:"kind,omitempty"`
	Provides               []string         `json:"provides,omitempty"`
	Consumes               []string         `json:"consumes,omitempty"`
	OptionalCapabilities   []string         `json:"optional_capabilities,omitempty"`
	Permissions            []string         `json:"permissions,omitempty"`
	MediaAPIBase           string           `json:"media_api_base,omitempty"`
	UI                     *PluginUIConfig  `json:"ui,omitempty"`
	ModelOptions           []AppModelOption `json:"model_options,omitempty"`
	SupportsCustomModelURL bool             `json:"supports_custom_model_url,omitempty"`
	BootstrapScript        string           `json:"-"`
}

// AppInstanceState tracks the live status of a launched 1-Click AI App.
type AppInstanceState string

const (
	AppStateStarting AppInstanceState = "starting"
	AppStateRunning  AppInstanceState = "running"
	AppStateFailover AppInstanceState = "failover"
	AppStateStopping AppInstanceState = "stopping"
	AppStateStopped  AppInstanceState = "stopped"
	AppStateError    AppInstanceState = "error"
)

// AppSessionLostPolicy governs what happens when the underlying GPU session disconnects mid-run.
type AppSessionLostPolicy string

const (
	OnSessionLostAsk        AppSessionLostPolicy = "ask"
	OnSessionLostStop       AppSessionLostPolicy = "stop"
	OnSessionLostAutoResume AppSessionLostPolicy = "auto_resume"
)

// AppReadinessLevel separates service port readiness from verified workflow readiness.
type AppReadinessLevel string

const (
	AppReadinessNone         AppReadinessLevel = ""
	AppReadinessServiceReady AppReadinessLevel = "service_ready"
	AppReadinessRecipeReady  AppReadinessLevel = "recipe_ready"
)

// AppInstance represents a running or recently launched 1-Click AI App backed by a pooled GPU VM.
type AppInstance struct {
	ID                 string               `json:"id"`
	TemplateID         string               `json:"template_id"`
	Name               string               `json:"name"`
	NameZh             string               `json:"name_zh"`
	Category           AppCategory          `json:"category"`
	State              AppInstanceState     `json:"state"`
	StatusStep         string               `json:"status_step,omitempty"`
	StatusStepZh       string               `json:"status_step_zh,omitempty"`
	ProgressPct        int                  `json:"progress_pct"`
	Progress           *OperationProgress   `json:"progress,omitempty"`
	SessionID          string               `json:"session_id,omitempty"`
	LeaseID            string               `json:"lease_id,omitempty"`
	ReusedSession      bool                 `json:"reused_session,omitempty"`
	LaunchOpID         string               `json:"launch_op_id,omitempty"`
	BindingGeneration  int64                `json:"binding_generation,omitempty"`
	OnSessionLost      AppSessionLostPolicy `json:"on_session_lost,omitempty"`
	CleanupStatus      string               `json:"cleanup_status,omitempty"` // "none" | "detached" | "released" | "cleanup_pending" | "cleanup_failed"
	ReadinessLevel     AppReadinessLevel    `json:"readiness_level,omitempty"`
	RecipeID           string               `json:"recipe_id,omitempty"`
	RecipeRevision     string               `json:"recipe_revision,omitempty"`
	RecipeTitle        string               `json:"recipe_title,omitempty"`
	RecipeWorkflowFile string               `json:"recipe_workflow_file,omitempty"`
	AccountID          string               `json:"account_id,omitempty"`
	AccountLabel       string               `json:"account_label,omitempty"`
	Provider           ProviderType         `json:"provider,omitempty"`
	AssignedGPU        AcceleratorType      `json:"assigned_gpu,omitempty"`
	GPUIndices         []int                `json:"gpu_indices,omitempty"`
	HourlyCostUSD      float64              `json:"hourly_cost_usd,omitempty"`
	RemoteGPUName      string               `json:"remote_gpu_name,omitempty"`
	FreeTierActive     bool                 `json:"free_tier_active"`
	RemotePort         int                  `json:"remote_port"`
	LocalPort          int                  `json:"local_port,omitempty"`
	LocalBridgeActive  bool                 `json:"local_bridge_active"`
	LocalURL           string               `json:"local_url,omitempty"`
	WebProxyURL        string               `json:"web_proxy_url"`
	IdleAutoStopMin    int                  `json:"idle_auto_stop_min"`
	AutoResumeEnabled  bool                 `json:"auto_resume_enabled"`
	FailoverCount      int                  `json:"failover_count"`
	LastFailoverNote   string               `json:"last_failover_note,omitempty"`
	SelectedModelID    string               `json:"selected_model_id,omitempty"`
	SelectedModelName  string               `json:"selected_model_name,omitempty"`
	ModelDownloadURL   string               `json:"model_download_url,omitempty"`
	CheckpointDir      string               `json:"checkpoint_dir,omitempty"`
	CustomRepoURL      string               `json:"custom_repo_url,omitempty"`
	CustomCommand      string               `json:"custom_command,omitempty"`
	Provides           []string             `json:"provides,omitempty"`
	MediaAPIBase       string               `json:"media_api_base,omitempty"`
	StudioRoute        string               `json:"studio_route,omitempty"`
	LaunchMode         string               `json:"launch_mode,omitempty"`
	ErrorMessage       string               `json:"error_message,omitempty"`
	DeployLogs         []string             `json:"deploy_logs,omitempty"`
	StartedAt          time.Time            `json:"started_at"`
	LastActiveAt       time.Time            `json:"last_active_at"`
}

// AppLaunchRequest launches a curated AI App template or community JSON plugin with explicit GPU & model config.
type AppLaunchRequest struct {
	TemplateID         string               `json:"template_id"`
	Name               string               `json:"name,omitempty"`
	SessionID          string               `json:"session_id,omitempty"`    // Optional: 0ms attach to an existing idle/workbench-grabbed GPU session
	LaunchOpID         string               `json:"launch_op_id,omitempty"`  // Optional client-correlated launch operation ID for safe cancel fencing
	PreferredGPU       AcceleratorType      `json:"preferred_gpu,omitempty"`
	AccountID          string               `json:"account_id,omitempty"`
	Strategy           RoutingStrategy      `json:"strategy,omitempty"`
	SelectedModelID    string               `json:"selected_model_id,omitempty"`
	ModelDownloadURL   string               `json:"model_download_url,omitempty"`
	PreferredLocalPort int                  `json:"preferred_local_port,omitempty"`
	IdleAutoStopMin    int                  `json:"idle_auto_stop_min,omitempty"`
	AutoResumeEnabled  *bool                `json:"auto_resume_enabled,omitempty"`
	OnSessionLost      AppSessionLostPolicy `json:"on_session_lost,omitempty"`      // "ask" | "stop" | "auto_resume"
	IgnoreVRAMWarning  bool                 `json:"ignore_vram_warning,omitempty"`  // Explicit user override when chosen GPU has less VRAM than model minimum
	CustomRepoURL      string               `json:"custom_repo_url,omitempty"`
	CustomCommand      string               `json:"custom_command,omitempty"`
	CustomRemotePort   int                  `json:"custom_remote_port,omitempty"`
	LaunchMode         string               `json:"launch_mode,omitempty"`        // "headless" (default for media.v1 engines) | "native_webui"
	AutoFallback       *bool                `json:"auto_fallback,omitempty"`      // Allow falling back to another GPU tier if requested tier is out of stock
	QueueRetryEnabled  bool                 `json:"queue_retry_enabled,omitempty"` // Enable safe polite-backoff GPU waitlist when Colab returns 412/503 or pool is busy
	QueueMaxWaitSec    int                  `json:"queue_max_wait_sec,omitempty"` // Waitlist deadline in seconds (default 600, max 1800)

	// v1.2 Multi-provider & multi-GPU allocation controls (backward-compatible omitempty)
	Provider              ProviderType `json:"provider,omitempty"`
	GPUCount              int          `json:"gpu_count,omitempty"`
	GPUIndices            []int        `json:"gpu_indices,omitempty"`
	MaxPriceUSDHr         float64      `json:"max_price_usd_hr,omitempty"`
	AllowExternalFallback bool         `json:"allow_external_fallback,omitempty"`
}

// AppStopOptions controls app instance teardown semantics for owned vs borrowed/reused GPUs
// and optional launch-operation fencing.
type AppStopOptions struct {
	Force              bool   `json:"force,omitempty"`
	ReleaseGPU         bool   `json:"release_gpu,omitempty"`
	ExpectedLaunchOpID string `json:"expected_launch_op_id,omitempty"`
}

// ============================================================================
// v1.1 Pillar 4: Auto-Checkpoint Preemption Relay & Shareable Savings Receipt
// ============================================================================

// CheckpointPolicy governs automatic progress snapshots and cross-account preemption resume.
type CheckpointPolicy struct {
	AutoResumeEnabled  bool      `json:"auto_resume_enabled"`
	SyncIntervalSec    int       `json:"sync_interval_sec"`
	WatchPaths         []string  `json:"watch_paths"`
	MaxSnapshotsPerJob int       `json:"max_snapshots_per_job"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// DefaultCheckpointPolicy returns default checkpoint & auto-resume settings.
func DefaultCheckpointPolicy() CheckpointPolicy {
	return CheckpointPolicy{
		AutoResumeEnabled:  true,
		SyncIntervalSec:    60,
		WatchPaths:         []string{"/content/checkpoints", "/content/outputs"},
		MaxSnapshotsPerJob: 3,
		UpdatedAt:          time.Now().UTC(),
	}
}

// CheckpointRecord tracks a synced workspace snapshot and any automatic cross-account relay.
type CheckpointRecord struct {
	ID                  string          `json:"id"`
	JobID               string          `json:"job_id"`
	JobTitle            string          `json:"job_title"`
	JobKind             string          `json:"job_kind"` // "app" | "experiment" | "session" | "llm"
	SourceSessionID     string          `json:"source_session_id"`
	SourceAccountLabel  string          `json:"source_account_label"`
	ResumedSessionID    string          `json:"resumed_session_id,omitempty"`
	ResumedAccountLabel string          `json:"resumed_account_label,omitempty"`
	AssignedGPU         AcceleratorType `json:"assigned_gpu,omitempty"`
	RemotePath          string          `json:"remote_path"`
	LocalSnapshotDir    string          `json:"local_snapshot_dir,omitempty"`
	FileCount           int             `json:"file_count"`
	TotalBytes          int64           `json:"total_bytes"`
	ProgressPct         float64         `json:"progress_pct"`
	RelayCount          int             `json:"relay_count"`
	Status              string          `json:"status"` // "synced" | "relaying" | "resumed" | "failed"
	LastRelayNoteEn     string          `json:"last_relay_note_en,omitempty"`
	LastRelayNoteZh     string          `json:"last_relay_note_zh,omitempty"`
	ResumeCommand       string          `json:"resume_command,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

// CheckpointSyncRequest triggers an immediate progress snapshot from a running session.
type CheckpointSyncRequest struct {
	SessionID     string  `json:"session_id"`
	JobID         string  `json:"job_id,omitempty"`
	JobTitle      string  `json:"job_title,omitempty"`
	JobKind       string  `json:"job_kind,omitempty"`
	RemotePath    string  `json:"remote_path,omitempty"`
	ProgressPct   float64 `json:"progress_pct,omitempty"`
	ResumeCommand string  `json:"resume_command,omitempty"`
}

// CheckpointResumeRequest triggers cross-account restoration & continuation on a fresh GPU VM.
type CheckpointResumeRequest struct {
	PreferredGPU  AcceleratorType `json:"preferred_gpu,omitempty"`
	Strategy      RoutingStrategy `json:"strategy,omitempty"`
	ResumeCommand string          `json:"resume_command,omitempty"`
	AutoFallback  *bool           `json:"auto_fallback,omitempty"`
}

// ============================================================================
// v1.2.1 Persistent Async Operations (`/api/v1/operations`) & Cloud Model Installer
// ============================================================================

type OperationKind string

const (
	OperationKindAppLaunch         OperationKind = "app_launch"
	OperationKindComfyModelInstall OperationKind = "comfy_model_install"
)

type OperationPhase string

const (
	OpPhaseAccepted             OperationPhase = "accepted"
	OpPhaseAttaching            OperationPhase = "attaching"
	OpPhaseAllocating           OperationPhase = "allocating"
	OpPhaseWaiting              OperationPhase = "waiting"
	OpPhasePreparing            OperationPhase = "preparing"
	OpPhaseAssets               OperationPhase = "assets"
	OpPhaseVerifying            OperationPhase = "verifying"
	OpPhaseAwaitingConfirmation OperationPhase = "awaiting_confirmation"
	OpPhaseReady                OperationPhase = "ready"
	OpPhaseCancelRequested      OperationPhase = "cancel_requested"
	OpPhaseCleanup              OperationPhase = "cleanup"
	OpPhaseCanceled             OperationPhase = "canceled"
	OpPhaseCleanupFailed        OperationPhase = "cleanup_failed"
	OpPhaseFailed               OperationPhase = "failed"
)

type OperationBinding struct {
	OperationID       string `json:"operation_id"`
	InstanceID        string `json:"instance_id,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	LeaseID           string `json:"lease_id,omitempty"`
	BindingGeneration int64  `json:"binding_generation"`
	ReusedSession     bool   `json:"reused_session,omitempty"`
	TemplateID        string `json:"template_id,omitempty"`
}

type OperationProgress struct {
	Stage           string  `json:"stage,omitempty"` // "acquire_gpu" | "setup_env" | "download_models" | "verify" | "ready"
	StageIndex      int     `json:"stage_index,omitempty"`
	StageTotal      int     `json:"stage_total,omitempty"`
	AssetIndex      int     `json:"asset_index,omitempty"`
	AssetTotal      int     `json:"asset_total,omitempty"`
	AssetName       string  `json:"asset_name,omitempty"`
	DownloadedBytes int64   `json:"downloaded_bytes,omitempty"`
	TotalBytes      int64   `json:"total_bytes,omitempty"`
	SpeedBps        float64 `json:"speed_bps,omitempty"`
	ETASeconds      int     `json:"eta_seconds,omitempty"`
	Percent         *int    `json:"percent,omitempty"` // nil when total length is unknown
	Message         string  `json:"message,omitempty"`
	MessageZh       string  `json:"message_zh,omitempty"`
}

type OperationCleanup struct {
	Status      string `json:"status"` // "none" | "detached" | "released" | "cleanup_pending" | "cleanup_failed"
	Message     string `json:"message,omitempty"`
	MessageZh   string `json:"message_zh,omitempty"`
	RetainedGPU bool   `json:"retained_gpu,omitempty"`
	StillBilling bool  `json:"still_billing,omitempty"`
	Error       string `json:"error,omitempty"`
}

type ComfyModelInstallInputItem struct {
	Filename string `json:"filename,omitempty"`
	Category string `json:"category,omitempty"`
	URL      string `json:"url,omitempty"`
}

type ComfyModelInstallRequest struct {
	InstanceID   string                       `json:"instance_id"`
	WorkflowName string                       `json:"workflow_name,omitempty"`
	Items        []ComfyModelInstallInputItem `json:"items"`
}

type ComfyModelInstallItem struct {
	Filename       string `json:"filename"`
	Category       string `json:"category"`
	URL            string `json:"url"`
	SourceHost     string `json:"source_host"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	SizeKnown      bool   `json:"size_known"`
	AlreadyPresent bool   `json:"already_present,omitempty"`
	Status         string `json:"status"` // "pending" | "present" | "downloading" | "installed" | "failed" | "skipped"
	Error          string `json:"error,omitempty"`
}

type ComfyModelUnknownItem struct {
	Name     string `json:"name"`
	Category string `json:"category,omitempty"`
	Reason   string `json:"reason"`
	ReasonZh string `json:"reason_zh,omitempty"`
}

type ComfyModelInstallPlan struct {
	PlanVersion        string                  `json:"plan_version"`
	InstanceID         string                  `json:"instance_id"`
	SessionID          string                  `json:"session_id"`
	WorkflowName       string                  `json:"workflow_name,omitempty"`
	TargetDir          string                  `json:"target_dir"`
	Items              []ComfyModelInstallItem `json:"items"`
	UnknownItems       []ComfyModelUnknownItem `json:"unknown_items,omitempty"`
	TotalDownloadBytes int64                   `json:"total_download_bytes"`
	UnknownSizeCount   int                     `json:"unknown_size_count,omitempty"`
	DiskFreeBytes      int64                   `json:"disk_free_bytes,omitempty"`
	DiskKnown          bool                    `json:"disk_known"`
	DiskSufficient     bool                    `json:"disk_sufficient"`
	RequiredVRAMGB     int                     `json:"required_vram_gb,omitempty"`
	SessionVRAMGB      int                     `json:"session_vram_gb,omitempty"`
	VRAMSufficient     bool                    `json:"vram_sufficient"`
	CreatedAt          time.Time               `json:"created_at"`
	ExpiresAt          time.Time               `json:"expires_at"`
}

type Operation struct {
	ID                string                 `json:"id"`
	Kind              OperationKind          `json:"kind"`
	Phase             OperationPhase         `json:"phase"`
	Revision          int64                  `json:"revision"`
	ControlGeneration int64                  `json:"control_generation"`
	IdempotencyKey    string                 `json:"idempotency_key,omitempty"`
	InstanceID        string                 `json:"instance_id,omitempty"`
	TemplateID        string                 `json:"template_id,omitempty"`
	TargetLabel       string                 `json:"target_label,omitempty"`
	Binding           *OperationBinding      `json:"binding,omitempty"`
	Progress          *OperationProgress     `json:"progress,omitempty"`
	Cleanup           *OperationCleanup      `json:"cleanup,omitempty"`
	Plan              *ComfyModelInstallPlan `json:"plan,omitempty"`
	Instance          *AppInstance           `json:"instance,omitempty"`
	Error             string                 `json:"error,omitempty"`
	ErrorCode         string                 `json:"error_code,omitempty"`
	Logs              []string               `json:"logs,omitempty"`
	LogTotal          int                    `json:"log_total,omitempty"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
	CompletedAt       *time.Time             `json:"completed_at,omitempty"`
}

type CreateOperationRequest struct {
	Kind       OperationKind             `json:"kind"`
	Launch     *AppLaunchRequest         `json:"launch,omitempty"`
	ComfyModel *ComfyModelInstallRequest `json:"comfy_model,omitempty"`
}

type PatchOperationRequest struct {
	Action                    string `json:"action"` // "confirm" | "cancel"
	PlanVersion               string `json:"plan_version,omitempty"`
	ExpectedControlGeneration int64  `json:"expected_control_generation,omitempty"`
	ReleaseGPU                bool   `json:"release_gpu,omitempty"`
}

// SavingsReceiptStats powers the 1-click Shareable Compute Savings Poster (100% PII-redacted).
type SavingsReceiptStats struct {
	GeneratedAt              time.Time `json:"generated_at"`
	PoolTitle                string    `json:"pool_title"`
	TotalAccounts            int       `json:"total_accounts"`
	ProvidersConnected       []string  `json:"providers_connected"`
	TotalGPUHours            float64   `json:"total_gpu_hours"`
	FreeGPUHoursHarvested    float64   `json:"free_gpu_hours_harvested"`
	G4EquivalentHours        float64   `json:"g4_equivalent_hours"`
	TotalCUBurned            float64   `json:"total_cu_burned"`
	SavedIdleWasteCU         float64   `json:"saved_idle_waste_cu"`
	WasteZeroEfficiencyPct   float64   `json:"waste_zero_efficiency_pct"`
	AutoResumeRelays         int       `json:"auto_resume_relays"`
	AutoTeardowns            int       `json:"auto_teardowns"`
	ZombieAborts             int       `json:"zombie_aborts"`
	EstimatedSavedUSD        float64   `json:"estimated_saved_usd"`
	EstimatedSavedCNY        float64   `json:"estimated_saved_cny"`
	TopGPUsUsed              []string  `json:"top_gpus_used"`
	RankBadgeEn              string    `json:"rank_badge_en"`
	RankBadgeZh              string    `json:"rank_badge_zh"`
	ShareCopyEn              string    `json:"share_copy_en"`
	ShareCopyZh              string    `json:"share_copy_zh"`
}

// v1.1 Real-Time WebSocket Event Types.
const (
	WSEventLLMGateway      WSEventType = "llm_gateway_updated"
	WSEventAppInstance     WSEventType = "app_instance_updated"
	WSEventCheckpointRelay WSEventType = "checkpoint_relay"
	WSEventOperation       WSEventType = "operation_updated"
)
