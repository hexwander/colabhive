package models

import (
	"context"
	"net"
	"time"
)

// ============================================================================
// v1.2 External SSH GPU Provider Driver Contracts
// ============================================================================

// SSHConnectRequest configures onboarding or probing a generic SSH GPU host
// (AutoDL, Xianyu/BYO, RunPod SSH, Vast.ai SSH, or private lab server).
// Callers may supply either a raw SSHCommand (e.g. "ssh -p 34567 root@connect.bjb1.seetacloud.com")
// OR explicit Host/Port/User fields alongside Password or PrivateKey credentials.
type SSHConnectRequest struct {
	AccountID            string     `json:"account_id,omitempty"` // optional: update existing SSH node in place
	SSHCommand           string     `json:"ssh_command,omitempty"`
	Host                 string     `json:"host,omitempty"`
	Port                 int        `json:"port,omitempty"`
	User                 string     `json:"user,omitempty"`
	AuthMode             string     `json:"auth_mode,omitempty"` // "password" | "key" | "both"
	Password             string     `json:"password,omitempty"`
	PrivateKey           string     `json:"private_key,omitempty"`
	PrivateKeyPath       string     `json:"private_key_path,omitempty"` // desktop/local mode only (~/.ssh/*)
	PrivateKeyPassphrase string     `json:"private_key_passphrase,omitempty"`
	KeepExistingSecret   bool       `json:"keep_existing_secret,omitempty"`   // when editing an existing node without re-entering credentials
	KeepExistingKey      bool       `json:"keep_existing_key,omitempty"`      // retain stored private key while rotating password (P2-3)
	KeepExistingPassword bool       `json:"keep_existing_password,omitempty"` // retain stored password while rotating private key (P2-3)
	TrustNewHostKey      bool       `json:"trust_new_host_key,omitempty"`     // explicit opt-in after OS reinstall rotates host key
	Alias                string     `json:"alias,omitempty"`
	ClearAlias           bool       `json:"clear_alias,omitempty"`
	Notes                string     `json:"notes,omitempty"`
	ClearNotes           bool       `json:"clear_notes,omitempty"`
	Groups               []string   `json:"groups,omitempty"`
	Tags                 []string   `json:"tags,omitempty"`
	RemoteVendor         string     `json:"remote_vendor,omitempty"` // e.g. "AutoDL", "Xianyu/BYO", "RunPod", "Vast.ai"
	RentalExpiresAt      *time.Time `json:"rental_expires_at,omitempty"`
	ClearRentalExpiresAt bool       `json:"clear_rental_expires_at,omitempty"`
	PricePerHr           float64    `json:"price_per_hr,omitempty"`
	Currency             string     `json:"currency,omitempty"` // "USD" | "CNY"
	WorkDir              string     `json:"work_dir,omitempty"`
	AutoTerminateIdle    bool       `json:"auto_terminate_idle,omitempty"`
	AutoTerminateIdleOpt *bool      `json:"auto_terminate_idle_opt,omitempty"`
	ProxyID              string     `json:"proxy_id,omitempty"`
	ClearProxy           bool       `json:"clear_proxy,omitempty"`
	ExpectedHostKeyFP    string     `json:"expected_host_key_fp,omitempty"`
}

// SSHProbeResult reports hardware, CPU/RAM/Disks, CUDA, Python/Jupyter readiness, TOFU host key fingerprint,
// and per-GPU slot telemetry collected during an SSH connectivity probe.
type SSHProbeResult struct {
	Reachable          bool              `json:"reachable"`
	Host               string            `json:"host"`
	Port               int               `json:"port"`
	User               string            `json:"user"`
	AuthModeUsed       string            `json:"auth_mode_used,omitempty"`
	HostKeyFP          string            `json:"host_key_fp,omitempty"`
	ExpectedHostKeyFP  string            `json:"expected_host_key_fp,omitempty"`
	HostKeyAlgo        string            `json:"host_key_algo,omitempty"`
	HostKeyChanged     bool              `json:"host_key_changed,omitempty"`
	NeedsPassphrase    bool              `json:"needs_passphrase,omitempty"`
	Hostname           string            `json:"hostname,omitempty"`
	OSInfo             string            `json:"os_info,omitempty"`
	Arch               string            `json:"arch,omitempty"`
	CUDAVersion        string            `json:"cuda_version,omitempty"`
	DriverVersion      string            `json:"driver_version,omitempty"`
	PythonPath         string            `json:"python_path,omitempty"`
	PythonVersion      string            `json:"python_version,omitempty"`
	HasJupyter         bool              `json:"has_jupyter"`
	HasPyTorch         bool              `json:"has_pytorch,omitempty"`
	HasUV              bool              `json:"has_uv,omitempty"`
	HasDocker          bool              `json:"has_docker,omitempty"`
	HasOllama          bool              `json:"has_ollama,omitempty"`
	WorkDir            string            `json:"work_dir,omitempty"`
	RecommendedWorkDir string            `json:"recommended_work_dir,omitempty"`
	DiskFreeGB         float64           `json:"disk_free_gb,omitempty"`
	DiskUsedGB         float64           `json:"disk_used_gb,omitempty"`
	DiskTotalGB        float64           `json:"disk_total_gb,omitempty"`
	Disks              []RemoteDiskMount `json:"disks,omitempty"`
	RAMTotalGB         float64           `json:"ram_total_gb,omitempty"`
	RAMUsedGB          float64           `json:"ram_used_gb,omitempty"`
	RAMFreeGB          float64           `json:"ram_free_gb,omitempty"`
	CPUCores           int               `json:"cpu_cores,omitempty"`
	CPUModel           string            `json:"cpu_model,omitempty"`
	LoadAvg1m          float64           `json:"load_avg_1m,omitempty"`
	GPUCount           int               `json:"gpu_count"`
	FreeGPUCount       int               `json:"free_gpu_count"`
	GPUs               []RemoteGPUSlot   `json:"gpus,omitempty"`
	LatencyMs          int64             `json:"latency_ms"`
	Error              string            `json:"error,omitempty"`
	CheckedAt          time.Time         `json:"checked_at"`
}

// RemoteTunnelDialer abstracts a multiplexed transport (e.g. an SSH client connection)
// capable of opening private loopback TCP streams into a remote GPU host without
// exposing any public ports.
type RemoteTunnelDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Close() error
}

// ProviderWipeResult summarizes privacy cleanup executed when releasing or
// disconnecting an SSH GPU host.
type ProviderWipeResult struct {
	AccountID          string       `json:"account_id"`
	Provider           ProviderType `json:"provider"`
	Success            bool         `json:"success"`
	TerminatedInstance bool         `json:"terminated_instance,omitempty"`
	InstanceID         string       `json:"instance_id,omitempty"`
	WipedPaths         []string     `json:"wiped_paths,omitempty"`
	KilledProcesses    int          `json:"killed_processes,omitempty"`
	BytesFreed         int64        `json:"bytes_freed,omitempty"`
	Warnings           []string     `json:"warnings,omitempty"`
	Error              string       `json:"error,omitempty"`
	DurationMs         int64        `json:"duration_ms"`
	CompletedAt        time.Time    `json:"completed_at"`
}
