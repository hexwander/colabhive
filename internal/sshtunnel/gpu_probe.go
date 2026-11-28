package sshtunnel

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	idleMaxVRAMRatio  = 0.10
	idleMaxUtilPct    = 15
	nvidiaSMIProbeCmd = "nvidia-smi --query-gpu=index,name,memory.total,memory.used,utilization.gpu,temperature.gpu,power.draw,driver_version --format=csv,noheader,nounits"
	nvidiaSMIFallback = "nvidia-smi --query-gpu=index,name,memory.total,memory.used,utilization.gpu,temperature.gpu --format=csv,noheader,nounits"
)

// GPUSlot represents the telemetry snapshot of a single NVIDIA GPU on a remote SSH host.
type GPUSlot struct {
	Index          int    `json:"index"`
	Name           string `json:"name"`
	VRAMTotalMB    int    `json:"vram_total_mb"`
	VRAMUsedMB     int    `json:"vram_used_mb"`
	VRAMFreeMB     int    `json:"vram_free_mb"`
	UtilizationPct int    `json:"utilization_pct"`
	TempC          int    `json:"temp_c"`
	PowerWatts     int    `json:"power_watts,omitempty"`
	DriverVersion  string `json:"driver_version,omitempty"`
	Idle           bool   `json:"idle"`
}

// DiskMount summarizes a real writable or system filesystem mount on a remote SSH host
// (e.g. `/` system disk vs `/root/autodl-tmp` or `/workspace` large data disk).
type DiskMount struct {
	MountPoint  string  `json:"mount_point"`
	Filesystem  string  `json:"filesystem,omitempty"`
	TotalGB     float64 `json:"total_gb"`
	UsedGB      float64 `json:"used_gb"`
	FreeGB      float64 `json:"free_gb"`
	UsedPct     float64 `json:"used_pct"`
	Writable    bool    `json:"writable,omitempty"`
	Recommended bool    `json:"recommended,omitempty"`
}

// NodeProbeInfo summarizes hardware, OS, CPU, RAM, disks, runtime tooling, and GPU slots
// of an SSH compute node collected in a single SSH round-trip.
type NodeProbeInfo struct {
	Hostname           string      `json:"hostname"`
	OS                 string      `json:"os"`
	Arch               string      `json:"arch,omitempty"`
	CPUCores           int         `json:"cpu_cores,omitempty"`
	CPUModel           string      `json:"cpu_model,omitempty"`
	LoadAvg1m          float64     `json:"load_avg_1m,omitempty"`
	RAMTotalGB         float64     `json:"ram_total_gb,omitempty"`
	RAMUsedGB          float64     `json:"ram_used_gb,omitempty"`
	RAMFreeGB          float64     `json:"ram_free_gb,omitempty"`
	DiskTotalGB        float64     `json:"disk_total_gb,omitempty"`
	DiskUsedGB         float64     `json:"disk_used_gb,omitempty"`
	FreeDiskGB         float64     `json:"free_disk_gb"`
	Disks              []DiskMount `json:"disks,omitempty"`
	RecommendedWorkDir string      `json:"recommended_work_dir,omitempty"`
	CUDAVersion        string      `json:"cuda_version,omitempty"`
	DriverVersion      string      `json:"driver_version,omitempty"`
	PythonPath         string      `json:"python_path,omitempty"`
	PythonVersion      string      `json:"python_version,omitempty"`
	HasPython3         bool        `json:"has_python3"`
	HasJupyter         bool        `json:"has_jupyter,omitempty"`
	HasPyTorch         bool        `json:"has_pytorch,omitempty"`
	HasUV              bool        `json:"has_uv,omitempty"`
	HasDocker          bool        `json:"has_docker"`
	HasOllama          bool        `json:"has_ollama"`
	HasNvidiaSMI       bool        `json:"has_nvidia_smi"`
	GPUs               []GPUSlot   `json:"gpus"`
	FreeGPUCount       int         `json:"free_gpu_count"`
	HostKeyFP          string      `json:"host_key_fp,omitempty"`
}

// buildProbeNodeScript constructs a single POSIX-sh script that collects full host telemetry
// (hostname, OS, arch, container-aware CPU/RAM, workdir & mounted disks, Python/Conda/PyTorch/CUDA,
// and per-GPU nvidia-smi slots) in one SSH exec round-trip.
func buildProbeNodeScript(workDir string) string {
	// Resolve workdir safely for `df` target without risking shell injection.
	wdExpr := "."
	trimmed := strings.TrimSpace(workDir)
	if trimmed != "" && !strings.ContainsAny(trimmed, "\r\n\x00$`*?;'\"|&<>(){}\\") {
		if strings.HasPrefix(trimmed, "~/") {
			rest := strings.TrimPrefix(trimmed, "~/")
			wdExpr = `"$HOME/"` + ShellQuote(rest)
		} else if strings.HasPrefix(trimmed, "/") {
			wdExpr = ShellQuote(trimmed)
		}
	}

	return `export PATH="$HOME/miniconda3/bin:$HOME/anaconda3/bin:$HOME/mambaforge/bin:$HOME/miniforge3/bin:/opt/conda/bin:$HOME/.local/bin:/usr/local/nvidia/bin:/usr/local/cuda/bin:$PATH"; ` +
		`_T=""; command -v timeout >/dev/null 2>&1 && _T="timeout 3"; ` +
		`printf '===HOST===\n'; hostname 2>/dev/null || uname -n; ` +
		`printf '===OS===\n'; OS=$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release 2>/dev/null | head -n1 | tr -d '"'); [ -n "$OS" ] && printf '%s\n' "$OS" || uname -sr; ` +
		`printf '===ARCH===\n'; uname -m 2>/dev/null || true; ` +
		`printf '===CPU===\n'; ` +
		`CORES=$(nproc 2>/dev/null || grep -c '^processor' /proc/cpuinfo 2>/dev/null || echo 0); ` +
		`CG_CORES=0; ` +
		`if [ -r /sys/fs/cgroup/cpu.max ]; then read -r Q P < /sys/fs/cgroup/cpu.max 2>/dev/null; case "$Q" in ''|max|*[!0-9]*) ;; *) [ "$P" -gt 0 ] 2>/dev/null && CG_CORES=$(( (Q + P - 1) / P ));; esac; ` +
		`elif [ -r /sys/fs/cgroup/cpu/cpu.cfs_quota_us ] && [ -r /sys/fs/cgroup/cpu/cpu.cfs_period_us ]; then Q=$(cat /sys/fs/cgroup/cpu/cpu.cfs_quota_us 2>/dev/null); P=$(cat /sys/fs/cgroup/cpu/cpu.cfs_period_us 2>/dev/null); case "$Q" in ''|-*|*[!0-9]*) ;; *) [ "$P" -gt 0 ] 2>/dev/null && CG_CORES=$(( (Q + P - 1) / P ));; esac; fi; ` +
		`[ "$CG_CORES" -gt 0 ] 2>/dev/null && [ "$CG_CORES" -lt "$CORES" ] 2>/dev/null && CORES=$CG_CORES; ` +
		`printf 'cores=%s\n' "$CORES"; ` +
		`MODEL=$(awk -F: '/model name|Model Name|Hardware/{gsub(/^[ \t]+/,"",$2); print $2; exit}' /proc/cpuinfo 2>/dev/null); ` +
		`[ -n "$MODEL" ] && printf 'model=%s\n' "$MODEL"; ` +
		`LOAD1=$(awk '{print $1}' /proc/loadavg 2>/dev/null); ` +
		`[ -n "$LOAD1" ] && printf 'load1=%s\n' "$LOAD1"; ` +
		`printf '===MEM===\n'; ` +
		`awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2} /^MemFree:/{f=$2} /^Buffers:/{b=$2} /^Cached:/{c=$2} END{if(a==0){a=f+b+c}; if(t>0) printf "host_total_kb=%d\nhost_avail_kb=%d\n", t, a}' /proc/meminfo 2>/dev/null || true; ` +
		`if [ -r /sys/fs/cgroup/memory.max ] && [ -r /sys/fs/cgroup/memory.current ]; then ` +
		`ML=$(cat /sys/fs/cgroup/memory.max 2>/dev/null); MU=$(cat /sys/fs/cgroup/memory.current 2>/dev/null); ` +
		`INACT=$(awk '/^inactive_file /{print $2; exit}' /sys/fs/cgroup/memory.stat 2>/dev/null || echo 0); ` +
		`case "$INACT" in ''|*[!0-9]*) INACT=0;; esac; case "$MU" in ''|*[!0-9]*) ;; *) [ "$MU" -gt "$INACT" ] 2>/dev/null && MU=$((MU - INACT));; esac; ` +
		`case "$ML" in ''|max|*[!0-9]*) ;; *) printf 'cg_limit_bytes=%s\ncg_used_bytes=%s\n' "$ML" "$MU";; esac; ` +
		`elif [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ] && [ -r /sys/fs/cgroup/memory/memory.usage_in_bytes ]; then ` +
		`ML=$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null); MU=$(cat /sys/fs/cgroup/memory/memory.usage_in_bytes 2>/dev/null); ` +
		`CACHE=$(awk '/^total_inactive_file /{print $2; exit}' /sys/fs/cgroup/memory/memory.stat 2>/dev/null || echo 0); ` +
		`case "$CACHE" in ''|*[!0-9]*) CACHE=0;; esac; case "$MU" in ''|*[!0-9]*) ;; *) [ "$MU" -gt "$CACHE" ] 2>/dev/null && MU=$((MU - CACHE));; esac; ` +
		`case "$ML" in ''|*[!0-9]*) ;; *) printf 'cg_limit_bytes=%s\ncg_used_bytes=%s\n' "$ML" "$MU";; esac; fi; ` +
		`printf '===DISK===\n'; ` +
		`WD=` + wdExpr + `; while [ ! -e "$WD" ] && [ "$WD" != "/" ] && [ "$WD" != "." ]; do WD=$(dirname "$WD"); done; [ -e "$WD" ] || WD=.; ` +
		`$_T df -Pk "$WD" 2>/dev/null | awk 'NR==2 {print $2, $3, $4, $6}'; ` +
		`printf '===DISKS===\n'; ` +
		`$_T df -PTlk 2>/dev/null | awk 'NR>1 && $2 !~ /^(tmpfs|devtmpfs|squashfs|proc|sysfs|cgroup|cgroup2|mqueue|hugetlbfs|debugfs|tracefs|fusectl|configfs|pstore|securityfs|autofs|nsfs|efivarfs|ramfs|shm|devpts|binfmt_misc|nfs|nfs4|cifs|smb|smb3|fuse\.sshfs|ceph|glusterfs)$/ && $3 ~ /^[0-9]+$/ && $3 >= 1048576 {print $1 "|" $2 "|" $3 "|" $4 "|" $5 "|" $7}'; ` +
		`for D in /root/autodl-tmp /root/autodl-fs /workspace /data /mnt/data /home; do ` +
		`if $_T test -d "$D" 2>/dev/null && $_T test -w "$D" 2>/dev/null; then $_T df -PTk "$D" 2>/dev/null | awk -v d="$D" 'NR==2 && $3 ~ /^[0-9]+$/ {print $1 "|" $2 "|" $3 "|" $4 "|" $5 "|" d "|writable"}'; fi; ` +
		`done; ` +
		`printf '===CUDA===\n'; ` +
		`if command -v nvidia-smi >/dev/null 2>&1; then ` +
		`CV=$($_T nvidia-smi 2>/dev/null | sed -n 's/.*CUDA Version:[[:space:]]*\([0-9][0-9.]*\).*/\1/p' | head -n1); ` +
		`[ -n "$CV" ] && printf 'cuda=%s\n' "$CV"; ` +
		`DV=$($_T nvidia-smi --query-gpu=driver_version --format=csv,noheader 2>/dev/null | head -n1 | tr -d ' \r'); ` +
		`[ -n "$DV" ] && printf 'driver=%s\n' "$DV"; fi; ` +
		`printf '===TOOLS===\n'; ` +
		`PY=$(command -v python3 2>/dev/null || true); ` +
		`if [ -n "$PY" ]; then echo 'python3=1'; printf 'python_path=%s\n' "$PY"; ` +
		`PV=$("$PY" -V 2>&1 | awk '{print $2}' | head -n1); [ -n "$PV" ] && printf 'python_ver=%s\n' "$PV"; ` +
		`PT=$($_T "$PY" -c 'import importlib.util; print(1 if importlib.util.find_spec("torch") else 0)' 2>/dev/null || echo 0); printf 'pytorch=%s\n' "$PT"; ` +
		`else echo 'python3=0'; fi; ` +
		`command -v jupyter >/dev/null 2>&1 && echo 'jupyter=1' || echo 'jupyter=0'; ` +
		`command -v uv >/dev/null 2>&1 && echo 'uv=1' || echo 'uv=0'; ` +
		`command -v docker >/dev/null 2>&1 && echo 'docker=1' || echo 'docker=0'; ` +
		`command -v ollama >/dev/null 2>&1 && echo 'ollama=1' || echo 'ollama=0'; ` +
		`command -v nvidia-smi >/dev/null 2>&1 && echo 'nvidia-smi=1' || echo 'nvidia-smi=0'; ` +
		`printf '===GPU===\n'; ` +
		`GPU_OUT=$($_T ` + nvidiaSMIProbeCmd + ` 2>/dev/null || $_T ` + nvidiaSMIFallback + ` 2>/dev/null) && [ -n "$GPU_OUT" ] && printf '%s\n' "$GPU_OUT" || true`
}

// buildLightweightTelemetryScript collects ONLY fast GPU/RAM/CPU-load telemetry (no `df`,
// no python/torch/docker scans) so periodic background polling never stalls on NFS or burns MaxSessions.
func buildLightweightTelemetryScript() string {
	return `export PATH="/usr/local/nvidia/bin:/usr/local/cuda/bin:$PATH"; ` +
		`_T=""; command -v timeout >/dev/null 2>&1 && _T="timeout 3"; ` +
		`printf '===CPU===\n'; ` +
		`CORES=$(nproc 2>/dev/null || echo 0); printf 'cores=%s\n' "$CORES"; ` +
		`LOAD1=$(awk '{print $1}' /proc/loadavg 2>/dev/null); [ -n "$LOAD1" ] && printf 'load1=%s\n' "$LOAD1"; ` +
		`printf '===MEM===\n'; ` +
		`awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2} /^MemFree:/{f=$2} /^Buffers:/{b=$2} /^Cached:/{c=$2} END{if(a==0){a=f+b+c}; if(t>0) printf "host_total_kb=%d\nhost_avail_kb=%d\n", t, a}' /proc/meminfo 2>/dev/null || true; ` +
		`printf '===GPU===\n'; ` +
		`GPU_OUT=$($_T ` + nvidiaSMIProbeCmd + ` 2>/dev/null || $_T ` + nvidiaSMIFallback + ` 2>/dev/null) && [ -n "$GPU_OUT" ] && printf '%s\n' "$GPU_OUT" || true`
}

// ProbeNodeTelemetry runs the lightweight telemetry probe (GPU + RAM + CPU load only)
// intended for periodic background runtime polling.
func ProbeNodeTelemetry(ctx context.Context, client *Client) (*NodeProbeInfo, error) {
	if client == nil {
		return nil, errors.New("sshtunnel: nil ssh client")
	}
	res, err := client.Exec(ctx, buildLightweightTelemetryScript(), nil)
	if err != nil {
		return nil, fmt.Errorf("sshtunnel: lightweight telemetry probe: %w", err)
	}
	info, err := ParseNodeProbeOutput(res.Stdout)
	if err != nil {
		return nil, err
	}
	info.HostKeyFP = client.ObservedHostKeyFP()
	return info, nil
}

// ProbeGPUs inspects the remote host over SSH in a single round-trip, collecting hostname,
// OS, CPU, RAM, disk space & mounts, python/conda/jupyter/docker/ollama/nvidia-smi availability,
// CUDA/driver versions, and live GPU slots.
func ProbeGPUs(ctx context.Context, client *Client) (*NodeProbeInfo, error) {
	return ProbeNode(ctx, client, "")
}

// ProbeNode inspects the remote SSH host with awareness of a target workspace directory so
// workdir disk capacity is measured on the exact mount holding workDir.
func ProbeNode(ctx context.Context, client *Client, workDir string) (*NodeProbeInfo, error) {
	if client == nil {
		return nil, errors.New("sshtunnel: nil ssh client")
	}
	res, err := client.Exec(ctx, buildProbeNodeScript(workDir), nil)
	if err != nil {
		return nil, fmt.Errorf("sshtunnel: probe remote node: %w", err)
	}
	info, err := ParseNodeProbeOutput(res.Stdout)
	if err != nil {
		return nil, err
	}
	info.HostKeyFP = client.ObservedHostKeyFP()
	return info, nil
}

// ParseNodeProbeOutput parses the structured output emitted by ProbeNode / ProbeGPUs.
// Backward-compatible with legacy mock outputs (single-column DISK KB & 6-column GPU CSV).
func ParseNodeProbeOutput(raw string) (*NodeProbeInfo, error) {
	sections := map[string][]string{}
	current := ""
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "===") && strings.HasSuffix(trimmed, "===") && len(trimmed) > 6 {
			current = trimmed[3 : len(trimmed)-3]
			continue
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}

	info := &NodeProbeInfo{}
	if lines := sections["HOST"]; len(lines) > 0 {
		for _, l := range lines {
			if s := strings.TrimSpace(l); s != "" {
				info.Hostname = s
				break
			}
		}
	}
	if lines := sections["OS"]; len(lines) > 0 {
		for _, l := range lines {
			if s := strings.TrimSpace(l); s != "" {
				info.OS = s
				break
			}
		}
	}
	if lines := sections["ARCH"]; len(lines) > 0 {
		for _, l := range lines {
			if s := strings.TrimSpace(l); s != "" {
				info.Arch = s
				break
			}
		}
	}

	// CPU
	for _, l := range sections["CPU"] {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		switch k {
		case "cores":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				info.CPUCores = n
			}
		case "model":
			info.CPUModel = cleanCPUModel(v)
		case "load1":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
				info.LoadAvg1m = round2Float(f)
			}
		}
	}

	// Memory (container cgroup-aware)
	var hostTotalKB, hostAvailKB float64
	var cgLimitBytes, cgUsedBytes float64
	for _, l := range sections["MEM"] {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		val, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			continue
		}
		switch k {
		case "host_total_kb":
			hostTotalKB = val
		case "host_avail_kb":
			hostAvailKB = val
		case "cg_limit_bytes":
			cgLimitBytes = val
		case "cg_used_bytes":
			cgUsedBytes = val
		}
	}
	if hostTotalKB > 0 {
		hostTotalBytes := hostTotalKB * 1024
		hostAvailBytes := hostAvailKB * 1024
		if hostAvailBytes > hostTotalBytes {
			hostAvailBytes = hostTotalBytes
		}
		effectiveTotalBytes := hostTotalBytes
		effectiveUsedBytes := hostTotalBytes - hostAvailBytes
		// Use container cgroup memory cap if strictly finite and below physical host RAM
		// (ignores sentinel 2^63-4096 values emitted by unconfined cgroup v1 containers).
		if cgLimitBytes > 64*1024*1024 && cgLimitBytes < hostTotalBytes*0.995 {
			effectiveTotalBytes = cgLimitBytes
			if cgUsedBytes >= 0 && cgUsedBytes <= cgLimitBytes {
				effectiveUsedBytes = cgUsedBytes
			} else if effectiveUsedBytes > effectiveTotalBytes {
				effectiveUsedBytes = effectiveTotalBytes
			}
		}
		if effectiveUsedBytes < 0 {
			effectiveUsedBytes = 0
		}
		effectiveFreeBytes := effectiveTotalBytes - effectiveUsedBytes
		if effectiveFreeBytes < 0 {
			effectiveFreeBytes = 0
		}
		const gbDiv = 1024.0 * 1024.0 * 1024.0
		info.RAMTotalGB = round1Float(effectiveTotalBytes / gbDiv)
		info.RAMUsedGB = round1Float(effectiveUsedBytes / gbDiv)
		info.RAMFreeGB = round1Float(effectiveFreeBytes / gbDiv)
	}

	// Active workdir Disk (`total_kb used_kb avail_kb [mount]` OR legacy single-column `avail_kb`)
	if lines := sections["DISK"]; len(lines) > 0 {
		for _, l := range lines {
			fields := strings.Fields(strings.TrimSpace(l))
			if len(fields) == 0 {
				continue
			}
			if len(fields) >= 3 {
				totKB, e1 := strconv.ParseFloat(fields[0], 64)
				usedKB, e2 := strconv.ParseFloat(fields[1], 64)
				availKB, e3 := strconv.ParseFloat(fields[2], 64)
				if e1 == nil && e2 == nil && e3 == nil && totKB >= 0 && availKB >= 0 {
					info.DiskTotalGB = round2Float(totKB / (1024.0 * 1024.0))
					info.DiskUsedGB = round2Float(usedKB / (1024.0 * 1024.0))
					info.FreeDiskGB = round2Float(availKB / (1024.0 * 1024.0))
					break
				}
			} else if kb, err := strconv.ParseFloat(fields[0], 64); err == nil && kb >= 0 {
				info.FreeDiskGB = round2Float(kb / (1024.0 * 1024.0))
				break
			}
		}
	}

	// Mounted Disks breakdown (System disk + Data disks like /root/autodl-tmp, /workspace, /data)
	info.Disks, info.RecommendedWorkDir = parseDiskMounts(sections["DISKS"])

	// CUDA & Driver
	for _, l := range sections["CUDA"] {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "cuda":
			if v != "" {
				info.CUDAVersion = v
			}
		case "driver":
			if v != "" {
				info.DriverVersion = v
			}
		}
	}

	// Tools & Python runtime
	for _, l := range sections["TOOLS"] {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		present := v == "1"
		switch k {
		case "python3":
			info.HasPython3 = present
		case "python_path":
			info.PythonPath = v
		case "python_ver":
			info.PythonVersion = v
		case "pytorch":
			info.HasPyTorch = present
		case "jupyter":
			info.HasJupyter = present
		case "uv":
			info.HasUV = present
		case "docker":
			info.HasDocker = present
		case "ollama":
			info.HasOllama = present
		case "nvidia-smi":
			info.HasNvidiaSMI = present
		}
	}
	if info.HasPython3 && info.PythonPath == "" {
		info.PythonPath = "python3"
	}

	gpuRaw := strings.TrimSpace(strings.Join(sections["GPU"], "\n"))
	if gpuRaw != "" {
		slots, err := ParseNvidiaSMICSV(gpuRaw)
		if err != nil {
			return nil, err
		}
		info.GPUs = slots
		if len(slots) > 0 {
			info.HasNvidiaSMI = true
			if info.DriverVersion == "" && slots[0].DriverVersion != "" {
				info.DriverVersion = slots[0].DriverVersion
			}
		}
		for _, s := range slots {
			if s.Idle {
				info.FreeGPUCount++
			}
		}
	}

	return info, nil
}

func parseDiskMounts(lines []string) ([]DiskMount, string) {
	if len(lines) == 0 {
		return nil, ""
	}
	byMount := make(map[string]DiskMount)
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parts := strings.Split(trimmed, "|")
		if len(parts) < 6 {
			continue
		}
		fsName := strings.TrimSpace(parts[1])
		totKB, e1 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
		usedKB, e2 := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
		availKB, e3 := strconv.ParseFloat(strings.TrimSpace(parts[4]), 64)
		mount := strings.TrimSpace(parts[5])
		writable := len(parts) >= 7 && strings.TrimSpace(parts[6]) == "writable"
		if e1 != nil || e2 != nil || e3 != nil || totKB <= 0 || mount == "" || !strings.HasPrefix(mount, "/") {
			continue
		}
		// Skip internal container/system mounts that users never store models on.
		if strings.HasPrefix(mount, "/boot") ||
			strings.HasPrefix(mount, "/snap") ||
			strings.HasPrefix(mount, "/etc/") ||
			strings.HasPrefix(mount, "/var/lib/docker") ||
			strings.HasPrefix(mount, "/run") ||
			strings.HasPrefix(mount, "/dev") ||
			strings.HasPrefix(mount, "/proc") ||
			strings.HasPrefix(mount, "/sys") {
			continue
		}

		totGB := round1Float(totKB / (1024.0 * 1024.0))
		usedGB := round1Float(usedKB / (1024.0 * 1024.0))
		freeGB := round1Float(availKB / (1024.0 * 1024.0))
		usedPct := 0.0
		if totKB > 0 {
			usedPct = round1Float((usedKB / totKB) * 100.0)
			if usedPct > 100 {
				usedPct = 100
			}
		}

		if existing, exists := byMount[mount]; exists {
			if writable {
				existing.Writable = true
				byMount[mount] = existing
			}
			continue
		}
		byMount[mount] = DiskMount{
			MountPoint: mount,
			Filesystem: fsName,
			TotalGB:    totGB,
			UsedGB:     usedGB,
			FreeGB:     freeGB,
			UsedPct:    usedPct,
			Writable:   writable,
		}
	}
	if len(byMount) == 0 {
		return nil, ""
	}

	// Deduplicate alias data mounts that share identical capacity with "/" unless explicitly a known data mount.
	rootDisk, hasRoot := byMount["/"]
	knownDataMounts := map[string]int{
		"/root/autodl-tmp": 1,
		"/workspace":       2,
		"/data":            3,
		"/mnt/data":        4,
		"/root/autodl-fs":  5,
		"/home":            6,
	}

	// Shared network filesystems (e.g. AutoDL cross-instance `/root/autodl-fs`, NFS, SMB)
	// may be displayed for visibility, but MUST NEVER be recommended as a wipeable workdir!
	isSharedNetworkMount := func(m DiskMount) bool {
		if m.MountPoint == "/root/autodl-fs" || m.MountPoint == "/autodl-fs" {
			return true
		}
		fs := strings.ToLower(strings.TrimSpace(m.Filesystem))
		return strings.HasPrefix(fs, "nfs") ||
			strings.HasPrefix(fs, "cifs") ||
			strings.HasPrefix(fs, "smb") ||
			strings.Contains(fs, "sshfs") ||
			strings.Contains(fs, "ceph") ||
			strings.Contains(fs, "gluster")
	}

	mounts := make([]DiskMount, 0, len(byMount))
	for _, m := range byMount {
		if m.MountPoint != "/" && hasRoot {
			_, isKnownData := knownDataMounts[m.MountPoint]
			// If a probed known folder (like /home) sits on the exact same root filesystem, skip duplicate noise.
			if isKnownData &&
				math.Abs(m.TotalGB-rootDisk.TotalGB) < 0.2 &&
				math.Abs(m.FreeGB-rootDisk.FreeGB) < 0.2 &&
				m.MountPoint != "/root/autodl-tmp" &&
				m.MountPoint != "/workspace" {
				continue
			}
		}
		mounts = append(mounts, m)
	}

	// Pick best recommended data disk workdir when a dedicated writable local data disk has substantially
	// more free space than root `/` (classic AutoDL 30GB `/` vs 50GB-2TB `/root/autodl-tmp` layout).
	bestIdx := -1
	bestFree := 0.0
	for i, m := range mounts {
		if m.MountPoint == "/" || isSharedNetworkMount(m) {
			continue
		}
		_, isKnown := knownDataMounts[m.MountPoint]
		if !m.Writable && !isKnown {
			continue
		}
		candidateWorkDir := path.Join(m.MountPoint, ".colabhive_work")
		if ValidateSafeWorkDir(candidateWorkDir) != nil {
			continue
		}
		// Must have at least 15 GB free and beat root free space (or be a dedicated AutoDL/workspace mount with >= 10 GB more).
		if m.FreeGB >= 15 && (!hasRoot || m.FreeGB > rootDisk.FreeGB+10 || (rootDisk.FreeGB < 20 && m.FreeGB > rootDisk.FreeGB)) {
			if m.FreeGB > bestFree {
				bestFree = m.FreeGB
				bestIdx = i
			}
		}
	}

	recommendedWorkDir := ""
	if bestIdx >= 0 {
		mounts[bestIdx].Recommended = true
		recommendedWorkDir = path.Join(mounts[bestIdx].MountPoint, ".colabhive_work")
	}

	sort.Slice(mounts, func(i, j int) bool {
		if mounts[i].Recommended != mounts[j].Recommended {
			return mounts[i].Recommended
		}
		if mounts[i].MountPoint == "/" {
			return true
		}
		if mounts[j].MountPoint == "/" {
			return false
		}
		if mounts[i].FreeGB != mounts[j].FreeGB {
			return mounts[i].FreeGB > mounts[j].FreeGB
		}
		return mounts[i].MountPoint < mounts[j].MountPoint
	})

	// Keep top 6 most relevant mounts to keep metadata crisp.
	if len(mounts) > 6 {
		mounts = mounts[:6]
	}
	return mounts, recommendedWorkDir
}

func cleanCPUModel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip verbose Intel/AMD trademark fluff for concise UI rendering.
	replacer := strings.NewReplacer(
		"(R)", "",
		"(TM)", "",
		"CPU @ ", "@ ",
		"  ", " ",
	)
	for i := 0; i < 3; i++ {
		s = strings.TrimSpace(replacer.Replace(s))
	}
	if len(s) > 64 {
		s = strings.TrimSpace(s[:64])
	}
	return s
}

func round1Float(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2Float(v float64) float64 {
	return math.Round(v*100) / 100
}

// ParseNvidiaSMICSV parses CSV output from:
//
//	nvidia-smi --query-gpu=index,name,memory.total,memory.used,utilization.gpu,temperature.gpu[,power.draw,driver_version] --format=csv,noheader,nounits
//
// Tolerates "[N/A]", "[Not Supported]", "[Unknown Error]", and unit suffixes commonly emitted
// in virtualized, MIG, or containerized AutoDL / Xianyu environments.
func ParseNvidiaSMICSV(raw string) ([]GPUSlot, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	slots := make([]GPUSlot, 0, len(lines))

	var firstErr error
	for lineNum, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Skip header line if a caller passed output generated without noheader.
		if strings.HasPrefix(strings.ToLower(trimmed), "index,") {
			continue
		}

		r := csv.NewReader(strings.NewReader(trimmed))
		r.TrimLeadingSpace = true
		r.LazyQuotes = true
		fields, err := r.Read()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("sshtunnel: parse nvidia-smi line %d: %w", lineNum+1, err)
			}
			continue
		}
		if len(fields) < 6 {
			if firstErr == nil {
				firstErr = fmt.Errorf("sshtunnel: nvidia-smi line %d has %d columns, expected at least 6", lineNum+1, len(fields))
			}
			continue
		}

		idx, ok := parseNvidiaInt(fields[0])
		if !ok || idx < 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("sshtunnel: nvidia-smi line %d has invalid GPU index %q", lineNum+1, fields[0])
			}
			continue
		}
		name := strings.TrimSpace(fields[1])
		if name == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("sshtunnel: nvidia-smi line %d has empty GPU name", lineNum+1)
			}
			continue
		}

		vramTotal, _ := parseNvidiaInt(fields[2])
		vramUsed, _ := parseNvidiaInt(fields[3])
		utilPct, _ := parseNvidiaInt(fields[4])
		tempC, _ := parseNvidiaInt(fields[5])
		powerW := 0
		driverVer := ""
		if len(fields) >= 7 {
			powerW, _ = parseNvidiaInt(fields[6])
		}
		if len(fields) >= 8 {
			dv := strings.TrimSpace(fields[7])
			lowDV := strings.ToLower(dv)
			if dv != "" && lowDV != "[n/a]" && lowDV != "n/a" && lowDV != "[not supported]" {
				driverVer = dv
			}
		}

		if vramTotal < 0 {
			vramTotal = 0
		}
		if vramUsed < 0 {
			vramUsed = 0
		}
		if utilPct < 0 {
			utilPct = 0
		}
		if tempC < 0 {
			tempC = 0
		}
		if powerW < 0 {
			powerW = 0
		}

		vramFree := vramTotal - vramUsed
		if vramFree < 0 {
			vramFree = 0
		}

		slot := GPUSlot{
			Index:          idx,
			Name:           name,
			VRAMTotalMB:    vramTotal,
			VRAMUsedMB:     vramUsed,
			VRAMFreeMB:     vramFree,
			UtilizationPct: utilPct,
			TempC:          tempC,
			PowerWatts:     powerW,
			DriverVersion:  driverVer,
		}
		slot.Idle = IsGPUSlotIdle(slot)
		slots = append(slots, slot)
	}

	sort.Slice(slots, func(i, j int) bool {
		return slots[i].Index < slots[j].Index
	})
	if len(slots) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return slots, nil
}

func parseNvidiaInt(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	low := strings.ToLower(s)
	if low == "[n/a]" || low == "n/a" ||
		low == "[not supported]" || low == "not supported" ||
		low == "[unknown error]" || low == "unknown" ||
		strings.HasPrefix(low, "[") && strings.HasSuffix(low, "]") {
		return 0, false
	}
	// Strip optional unit suffixes if caller omitted nounits (e.g. "81920 MiB", "12 %", "45 C", "245 W").
	for _, suffix := range []string{" mib", " mb", " gib", " gb", " %", "%", " c", " w"} {
		if strings.HasSuffix(low, suffix) {
			s = strings.TrimSpace(s[:len(s)-len(suffix)])
			low = strings.ToLower(s)
			break
		}
	}
	if v, err := strconv.Atoi(s); err == nil {
		return v, true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return int(math.Round(f)), true
	}
	return 0, false
}

// IsGPUSlotIdle reports whether a GPU is considered idle (<10% VRAM used and <15% compute utilization).
func IsGPUSlotIdle(s GPUSlot) bool {
	if s.VRAMTotalMB <= 0 {
		return false
	}
	usedRatio := float64(s.VRAMUsedMB) / float64(s.VRAMTotalMB)
	return usedRatio < idleMaxVRAMRatio && s.UtilizationPct < idleMaxUtilPct
}

func effectiveFreeMB(s GPUSlot) int {
	if s.VRAMFreeMB > 0 {
		return s.VRAMFreeMB
	}
	if s.VRAMTotalMB > s.VRAMUsedMB {
		return s.VRAMTotalMB - s.VRAMUsedMB
	}
	return 0
}

// PickFreeGPUs selects count GPU indices from slots meeting minFreeMB, strictly prioritizing
// idle GPUs (<10% VRAM used & <15% utilization) so multi-tenant 8x GPU rentals never collide
// with busy tenants. Within the same idle tier, preferred indices are honored in order,
// followed by highest free VRAM, lowest utilization, and lowest GPU index.
func PickFreeGPUs(slots []GPUSlot, count int, minFreeMB int, preferred []int) ([]int, error) {
	if count <= 0 {
		return nil, fmt.Errorf("sshtunnel: requested GPU count must be positive, got %d", count)
	}
	if len(slots) == 0 {
		return nil, errors.New("sshtunnel: no GPUs available on remote node")
	}
	if count > len(slots) {
		return nil, fmt.Errorf("sshtunnel: requested %d GPUs but node only has %d", count, len(slots))
	}

	prefRank := make(map[int]int, len(preferred))
	for i, idx := range preferred {
		if _, exists := prefRank[idx]; !exists {
			prefRank[idx] = i
		}
	}

	type candidate struct {
		slot    GPUSlot
		idle    bool
		freeMB  int
		prefPos int // len(preferred) if not preferred
	}

	seen := make(map[int]struct{}, len(slots))
	candidates := make([]candidate, 0, len(slots))
	notPreferred := len(preferred) + 1

	for _, s := range slots {
		if _, dup := seen[s.Index]; dup {
			continue
		}
		seen[s.Index] = struct{}{}

		free := effectiveFreeMB(s)
		if minFreeMB > 0 && free < minFreeMB {
			continue
		}
		pos := notPreferred
		if p, ok := prefRank[s.Index]; ok {
			pos = p
		}
		candidates = append(candidates, candidate{
			slot:    s,
			idle:    IsGPUSlotIdle(s),
			freeMB:  free,
			prefPos: pos,
		})
	}

	if len(candidates) < count {
		return nil, fmt.Errorf("sshtunnel: only %d GPU(s) meet minFreeMB=%d, need %d", len(candidates), minFreeMB, count)
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		// 1. Idle GPUs ALWAYS precede busy GPUs (protects multi-tenant nodes).
		if a.idle != b.idle {
			return a.idle
		}
		// 2. Caller preference order within the same tier.
		if a.prefPos != b.prefPos {
			return a.prefPos < b.prefPos
		}
		// 3. Most free VRAM first.
		if a.freeMB != b.freeMB {
			return a.freeMB > b.freeMB
		}
		// 4. Lowest compute utilization first.
		if a.slot.UtilizationPct != b.slot.UtilizationPct {
			return a.slot.UtilizationPct < b.slot.UtilizationPct
		}
		// 5. Lowest GPU index for deterministic tie-breaking.
		return a.slot.Index < b.slot.Index
	})

	picked := make([]int, count)
	for i := 0; i < count; i++ {
		picked[i] = candidates[i].slot.Index
	}
	return picked, nil
}

// PickFreeGPUsWithExclusions selects GPUs while strictly excluding any index already reserved
// by another managed session on the same SSH host. When pinnedIndices is non-empty, it enforces
// strict pinning (refusing to silently steal a different GPU if a pinned index is reserved/missing).
func PickFreeGPUsWithExclusions(
	slots []GPUSlot,
	count int,
	minFreeMB int,
	pinnedIndices []int,
	excluded map[int]bool,
) ([]int, error) {
	if count <= 0 {
		count = 1
	}
	available := make([]GPUSlot, 0, len(slots))
	byIdx := make(map[int]GPUSlot, len(slots))
	for _, s := range slots {
		byIdx[s.Index] = s
		if excluded != nil && excluded[s.Index] {
			continue
		}
		available = append(available, s)
	}

	if len(pinnedIndices) > 0 {
		pinned := make([]int, 0, len(pinnedIndices))
		seen := make(map[int]bool, len(pinnedIndices))
		for _, idx := range pinnedIndices {
			if seen[idx] {
				continue
			}
			seen[idx] = true
			if excluded != nil && excluded[idx] {
				return nil, fmt.Errorf("sshtunnel: requested GPU index %d is already reserved by another active session", idx)
			}
			slot, ok := byIdx[idx]
			if !ok {
				return nil, fmt.Errorf("sshtunnel: requested GPU index %d does not exist on host", idx)
			}
			if minFreeMB > 0 && effectiveFreeMB(slot) < minFreeMB {
				return nil, fmt.Errorf("sshtunnel: requested GPU index %d has %d MiB free, below required %d MiB", idx, effectiveFreeMB(slot), minFreeMB)
			}
			pinned = append(pinned, idx)
		}
		if len(pinned) < count {
			return nil, fmt.Errorf("sshtunnel: requested %d pinned GPU(s), but need %d", len(pinned), count)
		}
		return pinned[:count], nil
	}

	return PickFreeGPUs(available, count, minFreeMB, nil)
}
