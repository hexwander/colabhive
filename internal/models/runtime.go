package models

import (
	"errors"
	"time"
)

// ErrSessionNotFound is the canonical sentinel returned ONLY when a requested runtime session
// definitively does not exist (never for database I/O outages or account lookup failures).
var ErrSessionNotFound = errors.New("runtime session not found")

// Canonical runtime session reuse & ownership fencing sentinels (shared across runtime, appstore, llmgw, server).
var (
	ErrSessionNotReusable    = errors.New("runtime session cannot be reused")
	ErrSessionBusy           = errors.New("runtime session is actively computing")
	ErrSessionLeaseMismatch  = errors.New("runtime session lease ownership changed")
	ErrSessionCleanupPending = errors.New("runtime session cleanup is still pending")
)

// SessionStatus represents the lifecycle state of a Colab RuntimeSession.
type SessionStatus string

const (
	SessionProvisioning SessionStatus = "PROVISIONING"
	SessionIdle         SessionStatus = "IDLE"
	SessionBusy         SessionStatus = "BUSY"
	SessionReconnecting SessionStatus = "RECONNECTING"
	SessionDraining     SessionStatus = "DRAINING"
	SessionStopped      SessionStatus = "STOPPED"
	SessionLost         SessionStatus = "LOST"
	SessionZombieAlert  SessionStatus = "ZOMBIE_ALERT"
	SessionError        SessionStatus = "ERROR"
)

// LifetimeStage classifies how close a running VM is to Google Colab's hard runtime ceiling
// (12h on Free/PayG/Pro, 24h on Pro+/AI Ultra) or an SSH node's rental expiry.
type LifetimeStage string

const (
	LifetimeStageHealthy      LifetimeStage = "HEALTHY"
	LifetimeStageExpiringSoon LifetimeStage = "EXPIRING_SOON"
	LifetimeStageCritical     LifetimeStage = "CRITICAL"
)

// TerminationReason classifies why a RuntimeSession stopped or disappeared upstream.
type TerminationReason string

const (
	TerminationUserStopped          TerminationReason = "USER_STOPPED"
	TerminationWarmPoolTTL          TerminationReason = "WARM_POOL_TTL"
	TerminationGuardrailPreempted   TerminationReason = "GUARDRAIL_PREEMPTED"
	TerminationIdleAutoKill         TerminationReason = "IDLE_AUTO_KILL"
	TerminationMaxLifetimeReached   TerminationReason = "MAX_LIFETIME_REACHED"
	TerminationIdleTimeoutReclaimed TerminationReason = "IDLE_TIMEOUT_RECLAIMED"
	TerminationUpstreamPreempted    TerminationReason = "UPSTREAM_PREEMPTED"
)

// LeaseState represents exclusive multi-agent ownership of a live RuntimeSession.
type LeaseState string

const (
	LeaseStateFree          LeaseState = "FREE"
	LeaseStateLocked        LeaseState = "LOCKED"
	LeaseStateWarmAvailable LeaseState = "WARM_AVAILABLE"
)

// GrabTicketStatus represents the lifecycle of an asynchronous background GPU grab ticket.
type GrabTicketStatus string

const (
	GrabTicketQueued    GrabTicketStatus = "QUEUED"
	GrabTicketProbing   GrabTicketStatus = "PROBING"
	GrabTicketReady     GrabTicketStatus = "READY"
	GrabTicketExpired   GrabTicketStatus = "EXPIRED"
	GrabTicketCancelled GrabTicketStatus = "CANCELLED"
	GrabTicketFailed    GrabTicketStatus = "FAILED"
)

// GPUGrabRequest submits an asynchronous, anti-ban, deduplicated background GPU grab ticket.
type GPUGrabRequest struct {
	Name                  string          `json:"name,omitempty"`
	Accelerator           AcceleratorType `json:"accelerator"`
	HighMem               bool            `json:"high_mem,omitempty"`
	MinVRAMGB             int             `json:"min_vram_gb,omitempty"` // Optional VRAM floor in GB (e.g. 80 enforces Colab A100-80GB shape=hm & blocks 40GB warm handoff)
	StrictGPU             bool            `json:"strict_gpu,omitempty"`
	AutoFallback          bool            `json:"auto_fallback,omitempty"`
	Strategy              RoutingStrategy `json:"strategy,omitempty"`
	AccountSelector       string          `json:"account_selector,omitempty"`
	PreferredAccount      string          `json:"preferred_account,omitempty"` // Soft Colab account preference (tried #1 when ready, auto-spills over to pool)
	StrictAccount         bool            `json:"strict_account,omitempty"`    // Hard-pin to AccountSelector without pool spillover
	AllowedGroups         []string        `json:"allowed_groups,omitempty"`
	Provider              ProviderType    `json:"provider,omitempty"`
	GPUCount              int             `json:"gpu_count,omitempty"`
	GPUIndices            []int           `json:"gpu_indices,omitempty"`
	MaxPriceUSDHr         float64         `json:"max_price_usd_hr,omitempty"`
	AllowExternalFallback bool            `json:"allow_external_fallback,omitempty"`
	MaxWaitMin            int             `json:"max_wait_min,omitempty"`
	HoldWarmMin           int             `json:"hold_warm_min,omitempty"`
	Priority              string          `json:"priority,omitempty"`     // "high" | "normal" | "low"
	CallerGroup           string          `json:"caller_group,omitempty"` // e.g. "antigravity", "orca", "codex"
	LeaseHolder           string          `json:"lease_holder,omitempty"`
	LeaseTask             string          `json:"lease_task,omitempty"`
	LeaseTTLMin           int             `json:"lease_ttl_min,omitempty"`
	SharedPool            bool            `json:"shared_pool,omitempty"` // Grab into public unlocked warm pool so any Agent can claim in 0ms
	StickyKey             string          `json:"sticky_key,omitempty"`
	APIKeyID              string          `json:"api_key_id,omitempty"`
	CallerName            string          `json:"caller_name,omitempty"`
	IdempotencyKey        string          `json:"idempotency_key,omitempty"`
}

// GPUGrabTicket tracks a single queued background GPU reservation in ColabHive's centralized poller.
type GPUGrabTicket struct {
	ID                      string           `json:"id"`
	Name                    string           `json:"name,omitempty"`
	Accelerator             AcceleratorType  `json:"accelerator"`
	HighMem                 bool             `json:"high_mem,omitempty"`
	MinVRAMGB               int              `json:"min_vram_gb,omitempty"`
	Provider                ProviderType     `json:"provider,omitempty"`
	Strategy                RoutingStrategy  `json:"strategy,omitempty"`
	AccountSelector         string           `json:"account_selector,omitempty"`
	PreferredAccount        string           `json:"preferred_account,omitempty"`
	StrictAccount           bool             `json:"strict_account,omitempty"`
	AllowExternalFallback   bool             `json:"allow_external_fallback,omitempty"`
	MaxPriceUSDHr           float64          `json:"max_price_usd_hr,omitempty"`
	StrictGPU               bool             `json:"strict_gpu,omitempty"`
	AutoFallback            bool             `json:"auto_fallback,omitempty"`
	Priority                string           `json:"priority,omitempty"`
	CallerGroup             string           `json:"caller_group,omitempty"`
	LeaseHolder             string           `json:"lease_holder,omitempty"`
	LeaseTask               string           `json:"lease_task,omitempty"`
	SharedPool              bool             `json:"shared_pool,omitempty"`
	Status                  GrabTicketStatus `json:"status"`
	StatusMessage           string           `json:"status_message,omitempty"`
	LastError               string           `json:"last_error,omitempty"`
	Attempts                int              `json:"attempts"`
	QueuePosition           int              `json:"queue_position,omitempty"`
	NextProbeAt             *time.Time       `json:"next_probe_at,omitempty"`
	NextProbeInSec          int64            `json:"next_probe_in_sec,omitempty"`
	RecommendedPollAfterSec int              `json:"recommended_poll_after_sec,omitempty"`
	SessionID               string           `json:"session_id,omitempty"`
	AssignedGPU             AcceleratorType  `json:"assigned_gpu,omitempty"`
	AssignedProvider        ProviderType     `json:"assigned_provider,omitempty"`
	WarmPoolHeld            bool             `json:"warm_pool_held,omitempty"`
	WarmPoolUntil           *time.Time       `json:"warm_pool_until,omitempty"`
	HoldWarmMin             int              `json:"hold_warm_min,omitempty"`
	MaxWaitMin              int              `json:"max_wait_min"`
	StickyKey               string           `json:"sticky_key,omitempty"`
	APIKeyID                string           `json:"api_key_id,omitempty"`
	CallerName              string           `json:"caller_name,omitempty"`
	IdempotencyKey          string           `json:"idempotency_key,omitempty"`
	CreatedAt               time.Time        `json:"created_at"`
	UpdatedAt               time.Time        `json:"updated_at"`
	ExpiresAt               time.Time        `json:"expires_at"`
	CompletedAt             *time.Time       `json:"completed_at,omitempty"`
}

// BackendAPIType identifies which Google Colab backend provisioned a runtime.
type BackendAPIType string

const (
	BackendTunnelAPI BackendAPIType = "tunnel" // colab.research.google.com/tun/m/...
	BackendPublicAPI BackendAPIType = "public" // colaboratory.googleapis.com/v1beta/runtimes/...
)

// VMGPUTelemetry captures per-GPU utilization and VRAM metrics from /api/colab/resources or nvidia-smi.
type VMGPUTelemetry struct {
	Name              string  `json:"name"`
	MemoryUsedBytes   int64   `json:"memory_used_bytes"`
	MemoryTotalBytes  int64   `json:"memory_total_bytes"`
	GPUUtilization    float64 `json:"gpu_utilization"`    // 0.0 .. 1.0
	MemoryUtilization float64 `json:"memory_utilization"` // 0.0 .. 1.0
	TemperatureC      int     `json:"temperature_c,omitempty"`
	PowerWatts        int     `json:"power_watts,omitempty"`
	EverUsed          bool    `json:"ever_used"`
}

// VMResourceTelemetry matches Colab's Tornado `/api/colab/resources` out-of-band monitor
// and live SSH host telemetry (CPU, RAM, Disk, and GPUs).
type VMResourceTelemetry struct {
	MemoryTotalBytes int64            `json:"memory_total_bytes"`
	MemoryFreeBytes  int64            `json:"memory_free_bytes"`
	MemoryUsedBytes  int64            `json:"memory_used_bytes"`
	DiskTotalBytes   int64            `json:"disk_total_bytes"`
	DiskUsedBytes    int64            `json:"disk_used_bytes"`
	DiskFreeBytes    int64            `json:"disk_free_bytes,omitempty"`
	HFCacheBytes     int64            `json:"hf_cache_bytes,omitempty"`
	CPUCores         int              `json:"cpu_cores,omitempty"`
	CPUModel         string           `json:"cpu_model,omitempty"`
	LoadAvg1m        float64          `json:"load_avg_1m,omitempty"`
	GPUs             []VMGPUTelemetry `json:"gpus"`
	SampledAt        time.Time        `json:"sampled_at"`
}

// WorkerLiveness tracks the `/proc/{pid}/stat` anti-zombie probe for background jobs.
type WorkerLiveness struct {
	PID            int        `json:"pid,omitempty"`
	ProcState      string     `json:"proc_state,omitempty"` // "R", "S", "D", "Z"
	Alive          bool       `json:"alive"`
	ZombieDetected bool       `json:"zombie_detected"`
	HasFatalTrace  bool       `json:"has_fatal_trace"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	LogOffset      int64      `json:"log_offset"`
	LastCheckedAt  *time.Time `json:"last_checked_at,omitempty"`
}

// ExecutionStep represents one stage in the Workbench Execution Timeline & Waterfall.
type ExecutionStep struct {
	ID          string     `json:"id"`
	Label       string     `json:"label"`
	Status      string     `json:"status"` // "pending" | "running" | "completed" | "failed"
	DurationMs  int64      `json:"duration_ms"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	Detail      string     `json:"detail,omitempty"`
}

// KernelExecError matches Google's ExecutionError & Jupyter iopub `error` wire frame.
type KernelExecError struct {
	Name      string   `json:"name"`
	Value     string   `json:"value"`
	Traceback []string `json:"traceback"`
	ExitCode  *int     `json:"exit_code,omitempty"` // Populated when Name == "SystemExit"
}

// KernelRichOutput matches Google's `RichOutput` (`colab-api.json` rev 20260913)
// so large base64 plots are stored out-of-band unless InlineImages is requested.
type KernelRichOutput struct {
	Index        int      `json:"index"`
	MimeTypes    []string `json:"mimeTypes"`
	FilePath     string   `json:"filePath,omitempty"`
	ArtifactURL  string   `json:"artifactUrl,omitempty"`
	Title        string   `json:"title,omitempty"`
	SizeBytes    int64    `json:"sizeBytes"`
	InlineBase64 string   `json:"inlineBase64,omitempty"`
	TextData     string   `json:"textData,omitempty"`
}

// KernelExecResult matches Google's official `ExecuteCodeResult` contract.
type KernelExecResult struct {
	Session         string             `json:"session"`
	ExecutionID     string             `json:"executionId"`
	ExecutionCount  int                `json:"executionCount"`
	Status          string             `json:"status"` // "ok" | "error" | "abort"
	Stdout          string             `json:"stdout"`
	Stderr          string             `json:"stderr"`
	OutputTruncated bool               `json:"outputTruncated"`
	Result          string             `json:"result,omitempty"`
	ExecutionError  *KernelExecError   `json:"executionError,omitempty"`
	RichOutputs     []KernelRichOutput `json:"richOutputs,omitempty"`
	DurationMs      int64              `json:"durationMs"`
}

// KernelExecRequest describes a Python/IPython cell execution against a Colab runtime.
type KernelExecRequest struct {
	SessionID               string             `json:"session_id"`
	Code                    string             `json:"code"`
	LocalFilePath           string             `json:"local_file_path,omitempty"`
	Env                     map[string]string  `json:"env,omitempty"`
	IdleTimeoutSec          float64            `json:"idle_timeout_sec"` // 0 = unlimited
	Silent                  bool               `json:"silent,omitempty"`
	StoreHistory            bool               `json:"store_history"`
	AllowStdin              bool               `json:"allow_stdin,omitempty"`
	InlineImages            bool               `json:"inline_images,omitempty"`
	AutoProvisionGPU        AcceleratorType    `json:"auto_provision_gpu,omitempty"`
	StickyKey               string             `json:"sticky_key,omitempty"`
	CallerName              string             `json:"caller_name,omitempty"`
	LeaseHolder             string             `json:"lease_holder,omitempty"`
	APIKeyID                string             `json:"api_key_id,omitempty"`
	Strategy                RoutingStrategy    `json:"strategy,omitempty"`
	AccountSelector         string             `json:"account_selector,omitempty"`
	ExcludedAccountIDs      []string           `json:"excluded_account_ids,omitempty"`
	SuppressOutputBroadcast bool               `json:"-"`
	OnStdout                func(chunk string) `json:"-"`
}

// NotebookCell backs ColabHive's headless virtual `.ipynb` notebook for `googlecolab/colab-mcp` tools.
type NotebookCell struct {
	CellID         string             `json:"cell_id"`
	Index          int                `json:"index"`
	CellType       string             `json:"cell_type"` // "code" | "markdown"
	Source         string             `json:"source"`
	ExecutionCount int                `json:"execution_count,omitempty"`
	Outputs        []KernelRichOutput `json:"outputs,omitempty"`
}

// CellMutationRequest encapsulates `add_code_cell`, `add_text_cell`, `update_cell`, `run_code_cell`, `delete_cell`, `move_cell`.
type CellMutationRequest struct {
	Operation  string  `json:"operation"` // "add_code" | "add_text" | "update" | "run" | "delete" | "move"
	CellID     string  `json:"cell_id,omitempty"`
	Content    string  `json:"content,omitempty"`
	Index      *int    `json:"index,omitempty"`
	RunOnAdd   bool    `json:"run_on_add,omitempty"`
	TimeoutSec float64 `json:"timeout_sec,omitempty"`
}

// RuntimeSession represents an allocated Google Colab VM and its persistent Jupyter kernel.
type RuntimeSession struct {
	ID                   string               `json:"id"`
	Name                 string               `json:"name"`
	AccountID            string               `json:"account_id"`
	AccountEmail         string               `json:"account_email"`
	Backend              BackendAPIType       `json:"backend"`
	RuntimeName          string               `json:"runtime_name,omitempty"` // runtimes/{id} on Public API
	Endpoint             string               `json:"endpoint"`               // gpu-g4-s-... on Tunnel API
	NotebookHash         string               `json:"notebook_hash"`          // 44-char nbh
	ProxyURL             string               `json:"proxy_url"`
	ProxyToken           string               `json:"-"` // Never expose capability token in UI responses
	ProxyTokenExpiresAt  *time.Time           `json:"proxy_token_expires_at,omitempty"`
	Variant              RuntimeVariant       `json:"variant"`
	RequestedAccelerator AcceleratorType      `json:"requested_accelerator"`
	Accelerator          AcceleratorType      `json:"accelerator"`
	FallbackApplied      bool                 `json:"fallback_applied"`
	Shape                MachineShape         `json:"shape"`
	Status               SessionStatus        `json:"status"`
	StatusMessage        string               `json:"status_message,omitempty"`
	KernelID             string               `json:"kernel_id,omitempty"`
	JupyterSessionID     string               `json:"jupyter_session_id,omitempty"`
	BurnRateCUHr         float64              `json:"burn_rate_cu_hr"`
	AccumulatedCU        float64              `json:"accumulated_cu"`
	ColabWebURL          string               `json:"colab_web_url"`
	ExperimentID         string               `json:"experiment_id,omitempty"`
	ShardIndex           *int                 `json:"shard_index,omitempty"`
	StickyKey            string               `json:"sticky_key,omitempty"`
	APIKeyID             string               `json:"api_key_id,omitempty"`
	KeepaliveHealthy     bool                 `json:"keepalive_healthy"`
	LastKeepaliveAt      *time.Time           `json:"last_keepalive_at,omitempty"`
	ZMQReconnectCount    int                  `json:"zmq_reconnect_count"`
	Resources            *VMResourceTelemetry `json:"resources,omitempty"`
	Worker               *WorkerLiveness      `json:"worker,omitempty"`
	Timeline             []ExecutionStep      `json:"timeline,omitempty"`
	Cells                []NotebookCell       `json:"cells,omitempty"`
	AdoptedExternal      bool                 `json:"adopted_external"`
	NotebookName         string               `json:"notebook_name,omitempty"`
	RecentLogs           []string             `json:"recent_logs,omitempty"`
	LastExecutionFile    string               `json:"last_execution_file,omitempty"`
	LastExecutionAt      *time.Time           `json:"last_execution_at,omitempty"`
	UptimeSec            int64                `json:"uptime_sec"`
	CreatedAt            time.Time            `json:"created_at"`
	UpdatedAt            time.Time            `json:"updated_at"`
	StoppedAt            *time.Time           `json:"stopped_at,omitempty"`

	// v1.2 Multi-provider / SSH & Cloud GPU session metadata (backward-compatible omitempty)
	Provider           ProviderType `json:"provider,omitempty"`
	ExternalInstanceID string       `json:"external_instance_id,omitempty"`
	GPUIndices         []int        `json:"gpu_indices,omitempty"`
	SSHHost            string       `json:"ssh_host,omitempty"`
	SSHPort            int          `json:"ssh_port,omitempty"`
	RemoteWorkDir      string       `json:"remote_work_dir,omitempty"`
	HourlyCostUSD      float64      `json:"hourly_cost_usd,omitempty"`
	HourlyCostNative   float64      `json:"hourly_cost_native,omitempty"`
	HourlyCostCurrency string       `json:"hourly_cost_currency,omitempty"`
	RemoteGPUName      string       `json:"remote_gpu_name,omitempty"`

	// v1.2 Scarce Flagship GPU Warm Pool (backward-compatible omitempty)
	WarmPoolHeld        bool       `json:"warm_pool_held,omitempty"`
	WarmPoolUntil       *time.Time `json:"warm_pool_until,omitempty"`
	WarmPoolReusedCount int        `json:"warm_pool_reused_count,omitempty"`

	// v1.2 Google Colab VM lifetime awareness & upstream reclaim attribution (backward-compatible omitempty)
	MaxLifetimeSec       int64             `json:"max_lifetime_sec,omitempty"`
	RemainingLifetimeSec int64             `json:"remaining_lifetime_sec,omitempty"`
	IdleSec              int64             `json:"idle_sec,omitempty"`
	LifetimeStage        LifetimeStage     `json:"lifetime_stage,omitempty"`
	TerminationReason    TerminationReason `json:"termination_reason,omitempty"`

	// v1.2 Exclusive Multi-Agent Lease Lock (Antigravity Swarm / Orca conflict prevention)
	LeaseID          string     `json:"lease_id,omitempty"`
	LeaseHolder      string     `json:"lease_holder,omitempty"`
	LeaseTask        string     `json:"lease_task,omitempty"`
	LeaseAcquiredAt  *time.Time `json:"lease_acquired_at,omitempty"`
	LeaseExpiresAt   *time.Time `json:"lease_expires_at,omitempty"`
	LeaseState       LeaseState `json:"lease_state,omitempty"`
	ReuseEligible    *bool      `json:"reuse_eligible,omitempty"`
	ReuseBlockReason string     `json:"reuse_block_reason,omitempty"`
}

// SessionAllocRequest specifies parameters for allocating a new runtime via the pool router.
type SessionAllocRequest struct {
	Name                 string                      `json:"name,omitempty"`
	Accelerator          AcceleratorType             `json:"accelerator"`
	HighMem              bool                        `json:"high_mem"`
	MinVRAMGB            int                         `json:"min_vram_gb,omitempty"`
	RequireLargeVRAM     bool                        `json:"require_large_vram,omitempty"`
	Strategy             RoutingStrategy             `json:"strategy,omitempty"`
	AccountSelector      string                      `json:"account_selector,omitempty"` // ID, email, or tag:<name>
	AllowedGroups        []string                    `json:"allowed_groups,omitempty"`
	ExcludedAccountIDs   []string                    `json:"excluded_account_ids,omitempty"`
	ExcludedAccountTiers []string                    `json:"excluded_account_tiers,omitempty"`
	AutoFallback         bool                        `json:"auto_fallback"`
	FallbackChain        []AcceleratorType           `json:"fallback_chain,omitempty"`
	StickyKey            string                      `json:"sticky_key,omitempty"`
	APIKeyID             string                      `json:"api_key_id,omitempty"`
	CallerName           string                      `json:"caller_name,omitempty"`
	ExperimentID         string                      `json:"experiment_id,omitempty"`
	ShardIndex           *int                        `json:"shard_index,omitempty"`
	OnProgress           func(stepEn, stepZh string) `json:"-"`

	// v1.2 Multi-provider & multi-GPU allocation controls (backward-compatible omitempty)
	Provider              ProviderType `json:"provider,omitempty"`
	GPUCount              int          `json:"gpu_count,omitempty"`
	GPUIndices            []int        `json:"gpu_indices,omitempty"`
	MaxPriceUSDHr         float64      `json:"max_price_usd_hr,omitempty"`
	AllowExternalFallback bool         `json:"allow_external_fallback,omitempty"`

	// v1.2 Exclusive Multi-Agent Lease Lock controls (backward-compatible omitempty)
	LeaseHolder                string   `json:"lease_holder,omitempty"`
	LeaseTask                  string   `json:"lease_task,omitempty"`
	LeaseTTLMin                int      `json:"lease_ttl_min,omitempty"`
	FromGrabQueue              bool     `json:"-"`
	SkipWarmPool               bool     `json:"-"`                           // Used by SharedPool producer grabs so they always acquire a fresh GPU instead of re-claiming an existing warm-pool card
	MaxSlowAttempts            int      `json:"max_slow_attempts,omitempty"` // When >0, stop after N slow (503/timeout) account probes instead of serially stalling across all accounts.
	NotebookHash               string   `json:"-"`                           // Stable 44-char nbh reused across retries / tier fallback within one allocation (browser/CLI behavior).
	HighTierOccupiedAccountIDs []string `json:"-"`                           // Accounts already holding a live G4/H100/A100 session; CreateSession skips high-tier tiers on them (warm-pool reuse still allowed).
	BrowserConnectedAccountIDs []string `json:"-"`                           // Accounts with a live Browser Bridge connector; prioritized for G4/H100/A100 allocation.
}

// SessionFilter filters active/historical RuntimeSessions.
type SessionFilter struct {
	AccountID    string `json:"account_id,omitempty"`
	ExperimentID string `json:"experiment_id,omitempty"`
	ActiveOnly   bool   `json:"active_only,omitempty"`
	SyncBackend  bool   `json:"sync_backend,omitempty"`
	// HistoryLimit bounds how many STOPPED/LOST historical rows are loaded alongside all active sessions (0 = unlimited).
	HistoryLimit int `json:"history_limit,omitempty"`
}

// SessionSyncResult is returned by POST /api/v1/sessions/sync and SyncRemoteAssignments.
type SessionSyncResult struct {
	Sessions     []*RuntimeSession `json:"sessions"`
	AdoptedCount int               `json:"adopted_count"`
	ActiveCount  int               `json:"active_count"`
}

// RemoteFileEntry describes a file or directory under `/content` on a Colab VM.
type RemoteFileEntry struct {
	Name         string     `json:"name"`
	Path         string     `json:"path"`
	Type         string     `json:"type"` // "file" | "directory"
	SizeBytes    int64      `json:"size_bytes"`
	LastModified *time.Time `json:"last_modified,omitempty"`
	Synced       bool       `json:"synced,omitempty"`
}

// ExperimentStatus represents the aggregate state of a multi-shard parallel experiment.
type ExperimentStatus string

const (
	ExperimentPending        ExperimentStatus = "PENDING"
	ExperimentProvisioning   ExperimentStatus = "PROVISIONING"
	ExperimentRunning        ExperimentStatus = "RUNNING"
	ExperimentCompleted      ExperimentStatus = "COMPLETED"
	ExperimentPartialFailure ExperimentStatus = "PARTIAL_FAILURE"
	ExperimentFailed         ExperimentStatus = "FAILED"
	ExperimentCancelled      ExperimentStatus = "CANCELLED"
)

// ExperimentFileSpec maps a local file to upload to each shard VM before launch.
type ExperimentFileSpec struct {
	LocalPath     string `json:"local_path"`
	RemotePath    string `json:"remote_path"`
	ContentBase64 string `json:"content_base64,omitempty"`
}

// ExperimentShard represents one parallel GPU worker inside a sharded Experiment.
type ExperimentShard struct {
	ShardID              int             `json:"shard_id"`
	SessionID            string          `json:"session_id"`
	SessionName          string          `json:"session_name"`
	AccountID            string          `json:"account_id"`
	AccountEmail         string          `json:"account_email"`
	Accelerator          AcceleratorType `json:"accelerator"`
	Status               string          `json:"status"` // "PROVISIONING" | "RUNNING" | "COMPLETED" | "COMPLETED_AND_UNASSIGNED" | "FAILED" | "ZOMBIE_ABORTED"
	PID                  int             `json:"pid,omitempty"`
	ProcState            string          `json:"proc_state,omitempty"`
	ZombieDetected       bool            `json:"zombie_detected"`
	ExitCode             *int            `json:"exit_code,omitempty"`
	ProgressPct          float64         `json:"progress_pct"`
	SyncedRecords        int             `json:"synced_records"`
	TargetRecords        int             `json:"target_records,omitempty"`
	CheckpointExpected   bool            `json:"checkpoint_expected,omitempty"`
	FinalCheckpointSaved bool            `json:"final_checkpoint_saved,omitempty"`
	VRAMUsedGB           float64         `json:"vram_used_gb,omitempty"`
	VRAMTotalGB          float64         `json:"vram_total_gb,omitempty"`
	SMUtilPct            float64         `json:"sm_util_pct,omitempty"`
	TempC                int             `json:"temp_c,omitempty"`
	CUBurned             float64         `json:"cu_burned"`
	StartupSelfCheck     string          `json:"startup_self_check,omitempty"` // "PENDING" | "PASSED" | "FAILED"
	LogTail              string          `json:"log_tail,omitempty"`
	StartedAt            *time.Time      `json:"started_at,omitempty"`
	CompletedAt          *time.Time      `json:"completed_at,omitempty"`
}

// ExperimentLaunchRequest launches `NumShards` parallel GPU VMs across pooled accounts.
type ExperimentLaunchRequest struct {
	ExperimentID         string               `json:"experiment_id"`
	Title                string               `json:"title,omitempty"`
	ScriptPath           string               `json:"script_path"`
	ScriptCode           string               `json:"script_code,omitempty"`
	ScriptArgs           []string             `json:"script_args,omitempty"`
	UploadFiles          []ExperimentFileSpec `json:"upload_files,omitempty"`
	Packages             []string             `json:"packages,omitempty"`
	Accelerator          AcceleratorType      `json:"accelerator"`
	HighMem              bool                 `json:"high_mem"`
	NumShards            int                  `json:"num_shards"`
	Strategy             RoutingStrategy      `json:"strategy"`
	RemoteCheckpointGlob string               `json:"remote_checkpoint_glob,omitempty"`
	LocalOutputDir       string               `json:"local_output_dir,omitempty"`
	AutoStopOnComplete   bool                 `json:"auto_stop_on_complete"`
	Env                  map[string]string    `json:"env,omitempty"`
	APIKeyID             string               `json:"api_key_id,omitempty"`
}

// Experiment aggregates multi-account sharded runs for the Live Experiment Workbench (`/exp`).
type Experiment struct {
	ID                    string             `json:"id"`
	Title                 string             `json:"title"`
	APIKeyID              string             `json:"api_key_id,omitempty"`
	Status                ExperimentStatus   `json:"status"`
	ScriptPath            string             `json:"script_path"`
	Accelerator           AcceleratorType    `json:"accelerator"`
	HighMem               bool               `json:"high_mem"`
	NumShards             int                `json:"num_shards"`
	Strategy              RoutingStrategy    `json:"strategy"`
	CompletedShards       int                `json:"completed_shards"`
	RunningShards         int                `json:"running_shards"`
	FailedShards          int                `json:"failed_shards"`
	SyncedRecordsTotal    int                `json:"synced_records_total"`
	TargetRecordsTotal    int                `json:"target_records_total,omitempty"`
	AggregateBurnRateCUHr float64            `json:"aggregate_burn_rate_cu_hr"`
	CUBurnedSoFar         float64            `json:"cu_burned_so_far"`
	EstimatedTotalCU      float64            `json:"estimated_total_cu,omitempty"`
	AutoStopOnComplete    bool               `json:"auto_stop_on_complete"`
	LocalOutputDir        string             `json:"local_output_dir,omitempty"`
	MergedJSONLPath       string             `json:"merged_jsonl_path,omitempty"`
	Artifacts             []KernelRichOutput `json:"artifacts,omitempty"`
	Shards                []ExperimentShard  `json:"shards"`
	CreatedAt             time.Time          `json:"created_at"`
	UpdatedAt             time.Time          `json:"updated_at"`
	CompletedAt           *time.Time         `json:"completed_at,omitempty"`
}

// ExperimentTeardownResult summarizes final JSONL merge and zero-leak VM unassignment.
type ExperimentTeardownResult struct {
	ExperimentID       string   `json:"experiment_id"`
	AllVMsUnassigned   bool     `json:"all_vms_unassigned"`
	ActiveVMsRemaining int      `json:"active_vms_remaining"`
	MergedJSONLPath    string   `json:"merged_jsonl_path,omitempty"`
	MergedRecordsCount int      `json:"merged_records_count"`
	ExportedNotebooks  []string `json:"exported_notebooks,omitempty"`
	TotalCUConsumed    float64  `json:"total_cu_consumed"`
}
