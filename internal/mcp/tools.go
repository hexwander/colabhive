package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
)

const (
	defaultFlagshipWaitlistSec = 45
	maxWaitlistTimeoutSec      = 600
)

// mcpWaitlistRetryInterval overrides the polite anti-ban waitlist retry backoff when > 0.
// When <= 0 (production default), retries back off 6s -> 12s -> 20s + up to 25% random jitter.
// Unit tests may set this package var to a tiny duration (e.g. 2*time.Millisecond) so tests run in <50ms.
var mcpWaitlistRetryInterval time.Duration

func lookupEnv(key string) (string, bool) {
	return os.LookupEnv(key)
}

func isValidASCIIExperimentIDMCP(id string) bool {
	if len(id) == 0 || len(id) > 128 || id[0] == '.' || id[len(id)-1] == '.' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	stem := id
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	return true
}

func isSafeMCPPathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, "/\\:\x00") {
		return false
	}
	return true
}

func canAccessHostFilesystem(cctx callContext, cloudMode bool) bool {
	return !cloudMode && cctx.transport == models.TransportMCPStdio && cctx.apiKey == nil
}

func (s *Server) canAccessHostFS(cctx callContext) bool {
	return canAccessHostFilesystem(cctx, s.isCloudMode())
}

func (s *Server) registerTool(def ToolDefinition, fn toolHandlerFunc) {
	s.tools = append(s.tools, def)
	s.toolMap[def.Name] = fn
}

func (s *Server) registerAllTools() {
	// ========================================================================
	// Suite A — Official Google Colab MCP Compatible Tools
	// ========================================================================

	s.registerTool(ToolDefinition{
		Name:        "list_runtime_specs",
		Description: "List all supported Google Colab CPU/GPU/TPU hardware specifications, VRAM capacities, and reference Compute Unit burn rates.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}, s.toolListRuntimeSpecs)

	s.registerTool(ToolDefinition{
		Name:        "get_subscription",
		Description: "Retrieve pooled Google Colab subscription tiers, paid Compute Unit balances, Free milli-CCU refill timers, and GPU-Hour Equivalence across accounts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"refresh": map[string]any{"type": "boolean", "default": false, "description": "Force a live ccu-info / v1/user-info refresh."},
			},
			"additionalProperties": false,
		},
	}, s.toolGetSubscription)

	s.registerTool(ToolDefinition{
		Name:        "create_runtime",
		Description: "Provision a persistent GPU/TPU/CPU runtime from the multi-account pool (Colab-first, or connected v1.2 SSH GPU hosts) and bind it to this MCP session. Requesting flagship GPUs (G4/H100/A100) defaults to strict_gpu=true (auto_fallback=false, never silently downgrading to 16GB T4/CPU) and polite multi-account waitlist_timeout_sec=45 (max 600s, cancellable with 0 CU burn). Set allow_external_fallback=true (with max_price_usd_hr) to burst onto connected SSH GPU machines when Colab is scarce, or target provider='ssh' directly with gpu_count/gpu_indices.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":                    map[string]any{"type": "string", "description": "Optional human-readable runtime/session name."},
				"accelerator":             map[string]any{"type": "string", "enum": []string{"G4", "H100", "A100", "L4", "T4", "V6E1", "V5E1", "CPU"}, "default": "G4"},
				"gpu":                     map[string]any{"type": "string", "enum": []string{"G4", "H100", "A100", "L4", "T4"}},
				"high_mem":                map[string]any{"type": "boolean", "default": true, "description": "Request high-RAM VM shape (default true). On Colab A100: true targets the A100-80GB / 167GB RAM pool (~13.1 CU/h), while false targets the separate A100-40GB / 83.5GB RAM pool (~9.6 CU/h, often faster during 80GB 503 shortages)."},
				"min_vram_gb":             map[string]any{"type": "integer", "minimum": 0, "maximum": 1024, "description": "Optional minimum GPU VRAM in GB (e.g. 40 or 80). Setting >40 on Colab A100 enforces 80GB shape=hm and prevents Warm Pool handoff of 40GB STANDARD A100s."},
				"strategy":                map[string]any{"type": "string", "enum": []string{"free-first", "waste-zero", "max-balance", "sticky-session", "round-robin", "free-opportunistic"}},
				"account":                 map[string]any{"type": "string", "description": "Optional account ID, email, or tag:<name>."},
				"strict_gpu":              map[string]any{"type": "boolean", "description": "Prevent silent GPU downgrade (defaults to true whenever G4/H100/A100 is explicitly requested without auto_fallback=true)."},
				"auto_fallback":           map[string]any{"type": "boolean", "description": "Allow fallback to smaller GPU/CPU tiers on shortage (defaults to false for explicit G4/H100/A100; true when gpu is omitted or opted in)."},
				"waitlist_timeout_sec":    map[string]any{"type": "integer", "minimum": 0, "maximum": 600, "description": "Polite anti-ban multi-account waitlist retry timeout in seconds on Colab 503/412 shortages (default 45 for G4/H100/A100, max 600, 0 to disable; immediately cancellable)."},
				"provider":                map[string]any{"type": "string", "enum": []string{"colab", "ssh"}, "description": "Target compute provider (defaults to Colab-first; set ssh for connected v1.2 SSH GPU machines)."},
				"gpu_count":               map[string]any{"type": "integer", "minimum": 1, "description": "Number of GPUs to allocate on multi-GPU SSH hosts."},
				"gpu_indices":             map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 0}, "description": "Explicit CUDA GPU device indices to pin on multi-GPU SSH hosts (e.g. [0, 1])."},
				"max_price_usd_hr":        map[string]any{"type": "number", "minimum": 0, "description": "Maximum hourly price cap in USD/hr for external SSH GPU hosts."},
				"allow_external_fallback": map[string]any{"type": "boolean", "default": false, "description": "Burst from scarce Colab flagship GPUs onto connected v1.2 SSH GPU hosts within max_price_usd_hr."},
			},
		},
	}, s.toolCreateRuntime)

	s.registerTool(ToolDefinition{
		Name:        "list_runtimes",
		Description: "List active Google Colab runtimes and Jupyter kernel sessions across the pool.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"account":       map[string]any{"type": "string"},
				"experiment_id": map[string]any{"type": "string"},
				"active_only":   map[string]any{"type": "boolean", "default": true},
			},
		},
	}, s.toolListRuntimes)

	s.registerTool(ToolDefinition{
		Name:        "delete_runtime",
		Description: "Release/stop a runtime session. For scarce Colab flagship GPUs (G4/H100/A100) when Warm Pool is enabled, MCP stop ALWAYS sanitizes VRAM and parks/hands off in Warm Pool (0ms reuse if you retry after a local script bug or another agent needs it) instead of permanently destroying the VM — prefer colab_release_gpu. Non-scarce GPUs (T4/L4/CPU) and SSH runtimes terminate immediately.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"runtime":       map[string]any{"type": "string", "description": "Runtime/session ID or name (defaults to sticky session)."},
				"session":       map[string]any{"type": "string", "description": "Alias for runtime session ID or name."},
				"force_destroy": map[string]any{"type": "boolean", "default": false, "description": "Immediately terminate non-scarce/SSH runtimes; for healthy scarce Colab GPUs (G4/H100/A100), MCP intercepts force_destroy and safely parks in Warm Pool instead of destroying."},
			},
		},
	}, s.toolDeleteRuntime)

	s.registerTool(ToolDefinition{
		Name:        "open_colab_browser_connection",
		Description: "Attach or create a pooled Colab runtime and return the instant Colab Web UI URL (#datalabBackendUrl=...) attached to the same live kernel.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":      map[string]any{"type": "string"},
				"gpu":          map[string]any{"type": "string", "enum": []string{"T4", "L4", "G4", "A100", "H100"}},
				"open_browser": map[string]any{"type": "boolean", "default": false},
			},
		},
	}, s.toolOpenBrowserConnection)

	s.registerTool(ToolDefinition{
		Name:        "execute_code",
		Description: "Execute stateful Python/IPython (!shell) code inside the persistent Jupyter kernel (/content). Auto-provisions a runtime if none is bound, honoring strict_gpu (default true for explicit G4/H100/A100), polite multi-account waitlist_timeout_sec (default 45s, max 600s), allow_external_fallback, and provider='colab'|'ssh' (with gpu_count/gpu_indices/max_price_usd_hr).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":                    map[string]any{"type": "string", "description": "Python or IPython code to run in /content."},
				"session":                 map[string]any{"type": "string", "description": "Target session ID/name (defaults to sticky session)."},
				"gpu":                     map[string]any{"type": "string", "enum": []string{"T4", "L4", "G4", "A100", "H100"}},
				"accelerator":             map[string]any{"type": "string", "enum": []string{"G4", "H100", "A100", "L4", "T4", "V6E1", "V5E1", "CPU"}},
				"high_mem":                map[string]any{"type": "boolean", "default": true, "description": "Request high-RAM VM shape (default true). On Colab A100: true targets the A100-80GB / 167GB RAM pool (~13.1 CU/h), while false targets the separate A100-40GB / 83.5GB RAM pool (~9.6 CU/h, often faster during 80GB 503 shortages)."},
				"min_vram_gb":             map[string]any{"type": "integer", "minimum": 0, "maximum": 1024, "description": "Optional minimum GPU VRAM in GB (e.g. 40 or 80). Setting >40 on Colab A100 enforces 80GB shape=hm and prevents Warm Pool handoff of 40GB STANDARD A100s."},
				"strategy":                map[string]any{"type": "string", "enum": []string{"free-first", "waste-zero", "max-balance", "sticky-session", "round-robin", "free-opportunistic"}},
				"account":                 map[string]any{"type": "string", "description": "Optional account ID, email, or tag:<name>."},
				"strict_gpu":              map[string]any{"type": "boolean", "description": "Prevent silent GPU downgrade (defaults to true whenever G4/H100/A100 is explicitly requested without auto_fallback=true)."},
				"auto_fallback":           map[string]any{"type": "boolean", "description": "Allow fallback to smaller GPU/CPU tiers on shortage (defaults to false for explicit G4/H100/A100; true when gpu is omitted or opted in)."},
				"waitlist_timeout_sec":    map[string]any{"type": "integer", "minimum": 0, "maximum": 600, "description": "Polite anti-ban multi-account waitlist retry timeout in seconds on Colab 503/412 shortages (default 45 for G4/H100/A100, max 600, 0 to disable)."},
				"provider":                map[string]any{"type": "string", "enum": []string{"colab", "ssh"}, "description": "Target compute provider when auto-provisioning (colab or ssh)."},
				"gpu_count":               map[string]any{"type": "integer", "minimum": 1, "description": "Number of GPUs to allocate on multi-GPU SSH hosts."},
				"gpu_indices":             map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 0}, "description": "Explicit CUDA GPU device indices to pin on multi-GPU SSH hosts."},
				"max_price_usd_hr":        map[string]any{"type": "number", "minimum": 0, "description": "Maximum hourly price cap in USD/hr for external SSH GPU hosts."},
				"allow_external_fallback": map[string]any{"type": "boolean", "default": false, "description": "Burst from scarce Colab flagship GPUs onto connected v1.2 SSH GPU hosts within max_price_usd_hr."},
				"lease_holder":            map[string]any{"type": "string", "description": "Optional explicit exclusive-lease holder matching the session lock (auto-matched from client identity if omitted)."},
				"timeout_sec":             map[string]any{"type": "number", "default": 120},
				"inline_images":           map[string]any{"type": "boolean", "default": false, "description": "Include base64 ImageContent blocks alongside out-of-band artifact URLs."},
			},
			"required": []string{"code"},
		},
	}, s.toolExecuteCode)

	s.registerTool(ToolDefinition{
		Name:        "get_cells",
		Description: "Retrieve cells from the session's virtual Colab notebook.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":         map[string]any{"type": "string"},
				"include_outputs": map[string]any{"type": "boolean", "default": true},
			},
		},
	}, s.toolGetCells)

	s.registerTool(ToolDefinition{
		Name:        "add_code_cell",
		Description: "Insert a Python code cell into the session's notebook and optionally execute it.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":    map[string]any{"type": "string"},
				"index":   map[string]any{"type": "integer"},
				"run":     map[string]any{"type": "boolean", "default": false},
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"code"},
		},
	}, s.toolAddCodeCell)

	s.registerTool(ToolDefinition{
		Name:        "add_text_cell",
		Description: "Insert a Markdown cell into the session's notebook.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
				"index":   map[string]any{"type": "integer"},
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"content"},
		},
	}, s.toolAddTextCell)

	s.registerTool(ToolDefinition{
		Name:        "run_code_cell",
		Description: "Execute an existing notebook code cell by cell_id.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cell_id":     map[string]any{"type": "string"},
				"timeout_sec": map[string]any{"type": "number", "default": 120},
				"session":     map[string]any{"type": "string"},
			},
			"required": []string{"cell_id"},
		},
	}, s.toolRunCodeCell)

	s.registerTool(ToolDefinition{
		Name:        "update_cell",
		Description: "Update the source content of an existing notebook cell.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cell_id": map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"cell_id", "content"},
		},
	}, s.toolUpdateCell)

	s.registerTool(ToolDefinition{
		Name:        "delete_cell",
		Description: "Delete a cell from the session's notebook.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cell_id": map[string]any{"type": "string"},
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"cell_id"},
		},
	}, s.toolDeleteCell)

	s.registerTool(ToolDefinition{
		Name:        "move_cell",
		Description: "Move a cell to a new 0-based index in the session's notebook.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cell_id":   map[string]any{"type": "string"},
				"new_index": map[string]any{"type": "integer"},
				"session":   map[string]any{"type": "string"},
			},
			"required": []string{"cell_id", "new_index"},
		},
	}, s.toolMoveCell)

	// ========================================================================
	// Suite B — Colab CLI Headless Session, File & Package Tools
	// ========================================================================

	s.registerTool(ToolDefinition{
		Name:        "colab_session_create",
		Description: "Allocate a persistent GPU/TPU/CPU VM from the multi-account pool (Colab-first, or connected v1.2 SSH GPU hosts) with polite 503/412 multi-account waitlist retry and flagship downgrade protection. Explicit G4/H100/A100 requests default to strict_gpu=true (auto_fallback=false) and waitlist_timeout_sec=45 (max 600s); pass allow_external_fallback=true (with max_price_usd_hr) or provider='ssh' (with gpu_count/gpu_indices) to burst onto connected SSH hosts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":                 map[string]any{"type": "string"},
				"gpu":                     map[string]any{"type": "string", "enum": []string{"G4", "A100", "H100", "L4", "T4"}},
				"tpu":                     map[string]any{"type": "string", "enum": []string{"v6e1", "v5e1"}},
				"accelerator":             map[string]any{"type": "string", "enum": []string{"G4", "H100", "A100", "L4", "T4", "V6E1", "V5E1", "CPU"}},
				"high_mem":                map[string]any{"type": "boolean", "default": true, "description": "Request high-RAM VM shape (default true). On Colab A100: true targets the A100-80GB / 167GB RAM pool (~13.1 CU/h), while false targets the separate A100-40GB / 83.5GB RAM pool (~9.6 CU/h, often faster during 80GB 503 shortages)."},
				"min_vram_gb":             map[string]any{"type": "integer", "minimum": 0, "maximum": 1024, "description": "Optional minimum GPU VRAM in GB (e.g. 40 or 80). Setting >40 on Colab A100 enforces 80GB shape=hm and prevents Warm Pool handoff of 40GB STANDARD A100s."},
				"strategy":                map[string]any{"type": "string", "default": "waste-zero"},
				"account":                 map[string]any{"type": "string"},
				"strict_gpu":              map[string]any{"type": "boolean", "description": "Prevent silent GPU downgrade (defaults to true whenever G4/H100/A100 is explicitly requested without auto_fallback=true)."},
				"auto_fallback":           map[string]any{"type": "boolean", "description": "Allow fallback to smaller GPU/CPU tiers on shortage (defaults to false for explicit G4/H100/A100; true when gpu is omitted or opted in)."},
				"waitlist_timeout_sec":    map[string]any{"type": "integer", "minimum": 0, "maximum": 600, "description": "Polite anti-ban multi-account waitlist retry timeout in seconds on Colab 503/412 shortages (default 45 for G4/H100/A100, max 600, 0 to disable; immediately cancellable)."},
				"provider":                map[string]any{"type": "string", "enum": []string{"colab", "ssh"}, "description": "Target compute provider (defaults to Colab-first; set ssh for connected v1.2 SSH GPU hosts)."},
				"gpu_count":               map[string]any{"type": "integer", "minimum": 1, "description": "Number of GPUs to allocate on multi-GPU SSH hosts."},
				"gpu_indices":             map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 0}, "description": "Explicit CUDA GPU device indices to pin on multi-GPU SSH hosts (e.g. [0, 1])."},
				"max_price_usd_hr":        map[string]any{"type": "number", "minimum": 0, "description": "Maximum hourly price cap in USD/hr for external SSH GPU hosts."},
				"allow_external_fallback": map[string]any{"type": "boolean", "default": false, "description": "Burst from scarce Colab flagship GPUs onto connected v1.2 SSH GPU hosts within max_price_usd_hr."},
				"experiment_id":           map[string]any{"type": "string"},
			},
			"required": []string{"session"},
		},
	}, s.toolCreateRuntime)

	s.registerTool(ToolDefinition{
		Name:        "colab_session_list",
		Description: "List active Colab sessions across pooled accounts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"account":       map[string]any{"type": "string"},
				"experiment_id": map[string]any{"type": "string"},
				"sync_backend":  map[string]any{"type": "boolean", "default": false},
			},
		},
	}, s.toolListRuntimes)

	s.registerTool(ToolDefinition{
		Name:        "colab_session_status",
		Description: "Inspect detailed GPU VRAM/SM%/Temp telemetry and `/proc/{pid}/stat` anti-zombie health for a session.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"session"},
		},
	}, s.toolSessionStatus)

	s.registerTool(ToolDefinition{
		Name:        "colab_session_stop",
		Description: "Release/stop a Colab session. For healthy scarce GPUs (G4/H100/A100) when Warm Pool is enabled, MCP stop ALWAYS sanitizes VRAM and parks/hands off in Warm Pool instead of permanently destroying the VM (preventing script `finally:` crashes from nuking scarce GPUs) — prefer colab_release_gpu. Non-scarce GPUs (T4/L4/CPU) and SSH runtimes terminate immediately.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":       map[string]any{"type": "string"},
				"force_destroy": map[string]any{"type": "boolean", "default": false, "description": "Immediately terminate non-scarce/SSH runtimes; for healthy scarce Colab GPUs (G4/H100/A100), MCP intercepts force_destroy and safely parks in Warm Pool instead of destroying."},
			},
			"required": []string{"session"},
		},
	}, s.toolDeleteRuntime)

	s.registerTool(ToolDefinition{
		Name:        "colab_kernel_restart",
		Description: "Restart the Python kernel (clearing RAM/VRAM while keeping /content and /root/.cache/huggingface intact).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"session"},
		},
	}, s.toolKernelRestart)

	s.registerTool(ToolDefinition{
		Name:        "colab_kernel_interrupt",
		Description: "Send SIGINT (KeyboardInterrupt) to the running kernel execution.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
			},
			"required": []string{"session"},
		},
	}, s.toolKernelInterrupt)

	s.registerTool(ToolDefinition{
		Name:        "colab_exec",
		Description: "Execute Python code (or a local `.py`/`.ipynb` file over local stdio / loopback trusted workspace) on a named session with optional env vars. Over HTTP/API-key MCP, pass inline 'code'. If the session does not exist yet and gpu/provider params are supplied, auto-provisions using strict_gpu (default true for G4/H100/A100), polite waitlist_timeout_sec (default 45s, max 600s), allow_external_fallback, and provider='colab'|'ssh' (with gpu_count/gpu_indices/max_price_usd_hr).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":                 map[string]any{"type": "string"},
				"code":                    map[string]any{"type": "string", "description": "Inline Python/IPython code to execute (recommended over HTTP/API-key MCP)."},
				"local_file":              map[string]any{"type": "string", "description": "Host .py/.ipynb file path (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only; omit over remote/API-key MCP)."},
				"env":                     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"gpu":                     map[string]any{"type": "string", "enum": []string{"G4", "A100", "H100", "L4", "T4"}},
				"tpu":                     map[string]any{"type": "string", "enum": []string{"v6e1", "v5e1"}},
				"accelerator":             map[string]any{"type": "string", "enum": []string{"G4", "H100", "A100", "L4", "T4", "V6E1", "V5E1", "CPU"}},
				"high_mem":                map[string]any{"type": "boolean", "default": true, "description": "Request high-RAM VM shape (default true). On Colab A100: true targets the A100-80GB / 167GB RAM pool (~13.1 CU/h), while false targets the separate A100-40GB / 83.5GB RAM pool (~9.6 CU/h, often faster during 80GB 503 shortages)."},
				"min_vram_gb":             map[string]any{"type": "integer", "minimum": 0, "maximum": 1024, "description": "Optional minimum GPU VRAM in GB (e.g. 40 or 80). Setting >40 on Colab A100 enforces 80GB shape=hm and prevents Warm Pool handoff of 40GB STANDARD A100s."},
				"strategy":                map[string]any{"type": "string", "enum": []string{"free-first", "waste-zero", "max-balance", "sticky-session", "round-robin", "free-opportunistic"}},
				"account":                 map[string]any{"type": "string"},
				"strict_gpu":              map[string]any{"type": "boolean", "description": "Prevent silent GPU downgrade (defaults to true whenever G4/H100/A100 is explicitly requested without auto_fallback=true)."},
				"auto_fallback":           map[string]any{"type": "boolean", "description": "Allow fallback to smaller GPU/CPU tiers on shortage (defaults to false for explicit G4/H100/A100; true when gpu is omitted or opted in)."},
				"waitlist_timeout_sec":    map[string]any{"type": "integer", "minimum": 0, "maximum": 600, "description": "Polite anti-ban multi-account waitlist retry timeout in seconds on Colab 503/412 shortages (default 45 for G4/H100/A100, max 600, 0 to disable)."},
				"provider":                map[string]any{"type": "string", "enum": []string{"colab", "ssh"}, "description": "Target compute provider when auto-provisioning (colab or ssh)."},
				"gpu_count":               map[string]any{"type": "integer", "minimum": 1, "description": "Number of GPUs to allocate on multi-GPU SSH hosts."},
				"gpu_indices":             map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 0}, "description": "Explicit CUDA GPU device indices to pin on multi-GPU SSH hosts."},
				"max_price_usd_hr":        map[string]any{"type": "number", "minimum": 0, "description": "Maximum hourly price cap in USD/hr for external SSH GPU hosts."},
				"allow_external_fallback": map[string]any{"type": "boolean", "default": false, "description": "Burst from scarce Colab flagship GPUs onto connected v1.2 SSH GPU hosts within max_price_usd_hr."},
				"lease_holder":            map[string]any{"type": "string", "description": "Optional explicit exclusive-lease holder matching the session lock (auto-matched from client identity if omitted)."},
				"timeout_sec":             map[string]any{"type": "number", "default": 120},
			},
			"required": []string{"session"},
		},
	}, s.toolColabExec)

	s.registerTool(ToolDefinition{
		Name:        "colab_file_upload",
		Description: "Upload inline 'content'/'content_base64' (recommended over HTTP/API-key MCP) or a local file (local stdio / loopback trusted workspace only) to `/content/...` on a Colab VM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":        map[string]any{"type": "string"},
				"local_path":     map[string]any{"type": "string", "description": "Host file path (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only; omit and pass content/content_base64 over remote/API-key MCP)."},
				"remote_path":    map[string]any{"type": "string"},
				"content":        map[string]any{"type": "string", "description": "Inline UTF-8 file content (preferred over HTTP/API-key MCP)."},
				"content_base64": map[string]any{"type": "string", "description": "Inline base64-encoded binary file bytes (preferred for binary uploads over HTTP/API-key MCP)."},
				"lease_holder":   map[string]any{"type": "string", "description": "Optional explicit exclusive-lease holder matching the session lock (auto-matched from client identity if omitted)."},
			},
			"required": []string{"remote_path"},
		},
	}, s.toolFileUpload)

	s.registerTool(ToolDefinition{
		Name:        "colab_file_download",
		Description: "Download a remote file from `/content/...` on a Colab VM. Omit 'local_path' over HTTP/API-key MCP to receive file bytes inline (content_preview + content_base64).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":     map[string]any{"type": "string"},
				"remote_path": map[string]any{"type": "string"},
				"local_path":  map[string]any{"type": "string", "description": "Optional host save path (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only; omit over remote/API-key MCP to receive bytes inline)."},
			},
			"required": []string{"remote_path"},
		},
	}, s.toolFileDownload)

	s.registerTool(ToolDefinition{
		Name:        "colab_file_list",
		Description: "List files and directories under `/content` on a Colab VM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":     map[string]any{"type": "string"},
				"remote_path": map[string]any{"type": "string", "default": "/content"},
			},
		},
	}, s.toolFileList)

	s.registerTool(ToolDefinition{
		Name:        "colab_file_ls",
		Description: "Alias for colab_file_list: list directory entries under `/content` on a Colab VM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":     map[string]any{"type": "string"},
				"remote_path": map[string]any{"type": "string", "default": "/content"},
			},
		},
	}, s.toolFileList)

	s.registerTool(ToolDefinition{
		Name:        "colab_file_rm",
		Description: "Delete a remote file on a Colab VM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":     map[string]any{"type": "string"},
				"remote_path": map[string]any{"type": "string"},
			},
			"required": []string{"remote_path"},
		},
	}, s.toolFileRemove)

	s.registerTool(ToolDefinition{
		Name:        "colab_install_packages",
		Description: "Install Python packages on a Colab VM via fast `uv pip install --system`. Over HTTP/API-key MCP, pass 'packages' or inline 'requirements_txt'.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":           map[string]any{"type": "string"},
				"packages":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"requirements_path": map[string]any{"type": "string", "description": "Host requirements.txt path (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only; use requirements_txt over remote/API-key MCP)."},
				"requirements_txt":  map[string]any{"type": "string", "description": "Inline requirements.txt content or remote /content/... path."},
			},
		},
	}, s.toolInstallPackages)

	s.registerTool(ToolDefinition{
		Name:        "colab_session_url",
		Description: "Return the instant Colab Web UI URL attached to an active headless runtime.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session": map[string]any{"type": "string"},
			},
		},
	}, s.toolSessionURL)

	// ========================================================================
	// Suite C — Multi-Account Pool Observatory & Sharded Research Experiments
	// ========================================================================

	s.registerTool(ToolDefinition{
		Name:        "pool_quota_summary",
		Description: "Query live Compute Unit balances, burn rates, contributor reserves, and Cloud GPU-Hour Equivalence across pooled Google accounts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"refresh_live": map[string]any{"type": "boolean", "default": false},
				"tag":          map[string]any{"type": "string"},
			},
		},
	}, s.toolPoolQuotaSummary)

	s.registerTool(ToolDefinition{
		Name:        "experiment_launch_sharded",
		Description: "Allocate K parallel GPU VMs across pooled accounts, upload scripts/files, inject COLABHIVE_SHARD_ID=0..K-1, and attach anti-zombie watchdogs. Over HTTP/API-key MCP, pass inline 'script_code' and inline 'upload_files[].content'/'content_base64'.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"experiment_id":         map[string]any{"type": "string"},
				"title":                 map[string]any{"type": "string"},
				"script_path":           map[string]any{"type": "string", "description": "Host script path (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only; use script_code over remote/API-key MCP)."},
				"script_code":           map[string]any{"type": "string", "description": "Inline Python script source (recommended over HTTP/API-key MCP)."},
				"script_args":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"upload_files":          map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"packages":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"gpu":                   map[string]any{"type": "string", "enum": []string{"G4", "A100", "H100", "L4", "T4"}, "default": "G4"},
				"high_mem":              map[string]any{"type": "boolean", "default": true},
				"num_shards":            map[string]any{"type": "integer", "default": 4},
				"strategy":              map[string]any{"type": "string", "default": "waste-zero"},
				"local_output_dir":      map[string]any{"type": "string", "description": "Optional host output dir (local keyless stdio or 127.0.0.1 --mcp-trusted-workspace only)."},
				"auto_stop_on_complete": map[string]any{"type": "boolean", "default": true},
				"env":                   map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
			},
			"required": []string{"experiment_id"},
		},
	}, s.toolExperimentLaunchSharded)

	s.registerTool(ToolDefinition{
		Name:        "experiment_status",
		Description: "Inspect non-blocking shard progress, `/proc/{pid}/stat` anti-zombie health, GPU VRAM, and synced JSONL record counts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"experiment_id": map[string]any{"type": "string"},
			},
			"required": []string{"experiment_id"},
		},
	}, s.toolExperimentStatus)

	s.registerTool(ToolDefinition{
		Name:        "experiment_collect_and_teardown",
		Description: "Merge `/content/shard_{0..K-1}.jsonl` into `merged.jsonl`, export `.ipynb` provenance logs, and guarantee zero-leak VM unassignment across all shards.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"experiment_id":      map[string]any{"type": "string"},
				"force_kill_running": map[string]any{"type": "boolean", "default": false},
			},
			"required": []string{"experiment_id"},
		},
	}, s.toolExperimentCollectAndTeardown)

	s.registerGrabQueueTools()
	s.registerLeaseTools()
}

// ============================================================================
// Principal Authorization & Session Resolution Helpers
// ============================================================================

func (s *Server) authorizeSession(ctx context.Context, cctx callContext, sessIDOrName string) (*models.RuntimeSession, error) {
	if s.runtime == nil {
		return nil, errors.New("runtime engine unavailable")
	}
	sess, err := s.runtime.GetSession(ctx, sessIDOrName)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("session %q not found", sessIDOrName)
	}
	if cctx.apiKey != nil {
		if sess.AdoptedExternal {
			return nil, errors.New("forbidden: scoped API key cannot access external Colab sessions")
		}
		if sess.APIKeyID != cctx.apiKey.ID {
			return nil, errors.New("forbidden: session belongs to a different API key or principal")
		}
	}
	return sess, nil
}

func (s *Server) authorizeExperiment(ctx context.Context, cctx callContext, expID string) (*models.Experiment, error) {
	if s.runtime == nil {
		return nil, errors.New("runtime engine unavailable")
	}
	cleanID := strings.TrimSpace(expID)
	if cleanID == "" {
		return nil, errors.New("experiment_id is required")
	}
	exp, err := s.runtime.GetExperiment(ctx, cleanID)
	if err != nil {
		return nil, err
	}
	if exp == nil {
		return nil, fmt.Errorf("experiment %q not found", cleanID)
	}
	if cctx.apiKey != nil {
		if exp.APIKeyID != "" {
			if exp.APIKeyID != cctx.apiKey.ID {
				return nil, errors.New("forbidden: experiment belongs to a different API key or principal")
			}
			return exp, nil
		}
		matchedAny := false
		for _, sh := range exp.Shards {
			if sh.SessionID == "" {
				continue
			}
			sess, sErr := s.runtime.GetSession(ctx, sh.SessionID)
			if sErr != nil || sess == nil || sess.ID != sh.SessionID || sess.AdoptedExternal || sess.APIKeyID != cctx.apiKey.ID {
				return nil, errors.New("forbidden: experiment belongs to a different API key or principal")
			}
			matchedAny = true
		}
		if !matchedAny {
			return nil, errors.New("forbidden: experiment belongs to a different API key or principal")
		}
	}
	return exp, nil
}

func (s *Server) resolveStickyForCaller(ctx context.Context, stickyKey string, apiKeyID string) (*models.RuntimeSession, bool) {
	if s.router == nil || strings.TrimSpace(stickyKey) == "" {
		return nil, false
	}
	if sr, ok := s.router.(scopedStickyRouter); ok {
		return sr.ResolveStickySessionForKey(ctx, stickyKey, apiKeyID)
	}
	if apiKeyID != "" {
		return nil, false
	}
	return s.router.ResolveStickySession(ctx, stickyKey)
}

func (s *Server) resolveTargetSessionID(ctx context.Context, cctx callContext, args map[string]any) (string, error) {
	explicit := firstStr(argStr(args, "session"), argStr(args, "runtime"), argStr(args, "session_id"))
	if explicit != "" {
		sess, err := s.authorizeSession(ctx, cctx, explicit)
		if err != nil {
			return "", err
		}
		return sess.ID, nil
	}
	if cctx.stickyKey != "" && s.router != nil {
		if sess, ok := s.resolveStickyForCaller(ctx, cctx.stickyKey, cctx.apiKeyID()); ok && sess != nil && !sess.AdoptedExternal {
			if cctx.apiKey == nil || sess.APIKeyID == cctx.apiKey.ID {
				return sess.ID, nil
			}
		}
	}
	if s.runtime != nil {
		list, err := s.runtime.ListSessions(ctx, models.SessionFilter{ActiveOnly: true})
		if err == nil {
			var managed []*models.RuntimeSession
			for _, item := range list {
				if item == nil || item.AdoptedExternal {
					continue
				}
				if item.Status == models.SessionStopped || item.Status == models.SessionLost {
					continue
				}
				if cctx.apiKey != nil && item.APIKeyID != cctx.apiKey.ID {
					continue
				}
				managed = append(managed, item)
			}
			if len(managed) == 1 {
				return managed[0].ID, nil
			}
		}
	}
	return "", errors.New("no target session specified and no active sticky session bound; pass 'session' or call create_runtime first")
}

// ============================================================================
// Tool Handlers
// ============================================================================

func (s *Server) toolListRuntimeSpecs(_ context.Context, _ callContext, _ map[string]any) (*CallToolResult, traceSummary, error) {
	return jsonToolResult(map[string]any{
		"runtime_specs": models.HardwareCatalog,
	}), traceSummary{}, nil
}

func (s *Server) toolGetSubscription(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	return s.toolPoolQuotaSummary(ctx, cctx, map[string]any{
		"refresh_live": argBool(args, "refresh", false),
	})
}

func accountMatchesAllowedGroups(acc *models.Account, allowedGroups []string) bool {
	if acc == nil {
		return false
	}
	if len(allowedGroups) == 0 {
		return true
	}
	for _, want := range allowedGroups {
		for _, g := range acc.Groups {
			if strings.EqualFold(strings.TrimSpace(g), strings.TrimSpace(want)) {
				return true
			}
		}
	}
	return false
}

func gpuAllowedForAPIKey(gpu models.AcceleratorType, allowedGPUs []models.AcceleratorType) bool {
	if len(allowedGPUs) == 0 {
		return true
	}
	for _, g := range allowedGPUs {
		if g == gpu {
			return true
		}
	}
	return false
}

func (s *Server) toolPoolQuotaSummary(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	refresh := (argBool(args, "refresh_live", false) || argBool(args, "refresh", false)) && cctx.apiKey == nil
	var summary *models.QuotaSummary
	var accounts []*models.Account
	var err error

	if s.pool != nil {
		if refresh {
			summary, err = s.pool.RefreshAllQuotas(ctx)
		} else {
			summary, err = s.pool.GetQuotaSummary(ctx)
		}
		accounts, _ = s.pool.ListAccounts(ctx)
	}
	if err != nil {
		return nil, traceSummary{}, err
	}
	if summary == nil {
		summary = &models.QuotaSummary{
			GPUEquivalence: map[models.AcceleratorType]models.GPUHourEquivalence{},
		}
	}
	if accounts == nil {
		accounts = []*models.Account{}
	}
	tagFilter := strings.TrimSpace(argStr(args, "tag"))
	if tagFilter != "" {
		filtered := make([]*models.Account, 0, len(accounts))
		for _, a := range accounts {
			if a == nil {
				continue
			}
			for _, t := range a.Tags {
				if strings.EqualFold(t, tagFilter) {
					filtered = append(filtered, a)
					break
				}
			}
		}
		accounts = filtered
	}

	// Scoped `ch_sk_...` callers: ignore live refresh, restrict summary to allowed groups/GPUs,
	// redact owner account emails/sensitive pool metadata, and return key remaining budget!
	if cctx.apiKey != nil {
		key := cctx.apiKey
		scopedSum := &models.QuotaSummary{
			GPUEquivalence: make(map[models.AcceleratorType]models.GPUHourEquivalence),
			UpdatedAt:      time.Now().UTC(),
		}
		eligibleAccIDs := make(map[string]bool)
		if s.pool != nil {
			var eligibleAccs []*models.Account
			for _, a := range accounts {
				if a == nil || a.Health == models.HealthRevokedByUser {
					continue
				}
				prov := a.EffectiveProvider()
				if prov != models.ProviderColab && prov != models.ProviderSSH {
					continue
				}
				if !accountMatchesAllowedGroups(a, key.AllowedGroups) {
					continue
				}
				eligibleAccs = append(eligibleAccs, a)
				eligibleAccIDs[a.ID] = true
				scopedSum.AccountsTotal++
				isSched := a.Health.IsSchedulable() && a.Enabled
				if isSched {
					scopedSum.AccountsHealthy++
				}
				if prov == models.ProviderColab {
					scopedSum.TotalAvailableCU += a.PaidCUBalance
					if isSched {
						sched := a.SchedulableCU
						if sched <= 0 && a.PaidCUBalance > a.Guardrails.MinReserveCU {
							sched = a.PaidCUBalance - a.Guardrails.MinReserveCU
						}
						scopedSum.SchedulableCU += sched
					}
				}
				if isSched {
					scopedSum.TotalVMSlots += a.EffectiveMaxConcurrentVMs()
				}
			}
			if len(eligibleAccs) > 0 && key.MaxConcurrentVMs > 0 && (scopedSum.TotalVMSlots == 0 || key.MaxConcurrentVMs < scopedSum.TotalVMSlots) {
				scopedSum.TotalVMSlots = key.MaxConcurrentVMs
			}
			scopedSum.TotalAvailableCU = math.Round(scopedSum.TotalAvailableCU*100) / 100
			scopedSum.SchedulableCU = math.Round(scopedSum.SchedulableCU*100) / 100
			// Cap SchedulableCU by BOTH total and daily key budgets BEFORE computing GPUEquivalence hours (M08).
			if key.MaxBudgetCUTotal > 0 {
				remTotal := math.Max(0, math.Round((key.MaxBudgetCUTotal-key.UsedCUTotal)*100)/100)
				if remTotal < scopedSum.SchedulableCU {
					scopedSum.SchedulableCU = remTotal
				}
			}
			if key.MaxBudgetCUDaily > 0 {
				usedToday := key.UsedCUToday
				today := time.Now().UTC().Format("2006-01-02")
				if key.DailyUsageDate != "" && key.DailyUsageDate != today {
					usedToday = 0
				}
				remDaily := math.Max(0, math.Round((key.MaxBudgetCUDaily-usedToday)*100)/100)
				if remDaily < scopedSum.SchedulableCU {
					scopedSum.SchedulableCU = remDaily
				}
			}
			for _, spec := range models.HardwareCatalog {
				if !gpuAllowedForAPIKey(spec.Accelerator, key.AllowedGPUs) {
					continue
				}
				eligibleForTier := 0
				slotsForTier := 0
				for _, a := range eligibleAccs {
					if !a.Enabled || !a.Health.IsSchedulable() {
						continue
					}
					if ent, hasEnt := a.GPUEntitlements[spec.Accelerator]; hasEnt && (ent.Status == models.EntitlementIneligible || ent.Status == models.EntitlementTierRestricted) {
						continue
					}
					eligibleForTier++
					slotsForTier += a.EffectiveMaxConcurrentVMs()
				}
				if key.MaxConcurrentVMs > 0 && slotsForTier > key.MaxConcurrentVMs {
					slotsForTier = key.MaxConcurrentVMs
				}
				rate := spec.DefaultBurnRateCUHr
				availHrs := 0.0
				schedHrs := 0.0
				if rate > 0 {
					availHrs = math.Round((scopedSum.TotalAvailableCU/rate)*100) / 100
					schedHrs = math.Round((scopedSum.SchedulableCU/rate)*100) / 100
				}
				scopedSum.GPUEquivalence[spec.Accelerator] = models.GPUHourEquivalence{
					Accelerator:       spec.Accelerator,
					DisplayName:       spec.DisplayName,
					ShortLabel:        spec.ShortLabel,
					VRAMGB:            spec.VRAMGB,
					BurnRateCUHr:      rate,
					CalibrationSource: models.CalibrationReference,
					AvailableHours:    availHrs,
					SchedulableHours:  schedHrs,
					EligibleAccounts:  eligibleForTier,
					MaxParallelSlots:  slotsForTier,
				}
			}
		} else if tagFilter == "" {
			// Fallback when s.pool == nil and no tag filter is requested: copy aggregate totals while redacting sensitive owner fields.
			cp := *summary
			cp.AccountsContributor = 0
			cp.EarliestBatchExpiresAt = nil
			cp.EarliestBatchExpiryCU = 0
			cp.SavedIdleWasteCU = 0
			cp.AutoTeardownsCount = 0
			cp.ZombieAbortsCount = 0
			scopedSum = &cp
		}

		if s.runtime != nil {
			if list, lErr := s.runtime.ListSessions(ctx, models.SessionFilter{ActiveOnly: true}); lErr == nil {
				activeOwn := 0
				burnOwn := 0.0
				for _, sess := range list {
					if sess == nil || sess.AdoptedExternal || sess.APIKeyID != key.ID ||
						sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
						continue
					}
					if s.pool != nil && !eligibleAccIDs[sess.AccountID] {
						continue
					}
					activeOwn++
					burnOwn += sess.BurnRateCUHr
				}
				scopedSum.ActiveVMs = activeOwn
				scopedSum.ActiveBurnRateCUHr = math.Round(burnOwn*100) / 100
			}
		}

		budgetInfo := map[string]any{
			"key_name":            key.Name,
			"key_prefix":          key.KeyPrefix,
			"max_budget_cu_total": key.MaxBudgetCUTotal,
			"used_cu_total":       key.UsedCUTotal,
			"max_budget_cu_daily": key.MaxBudgetCUDaily,
			"used_cu_today":       key.UsedCUToday,
			"max_concurrent_vms":  key.MaxConcurrentVMs,
			"allowed_groups":      key.AllowedGroups,
			"allowed_gpus":        key.AllowedGPUs,
		}
		if key.MaxBudgetCUTotal > 0 {
			remTotal := math.Max(0, math.Round((key.MaxBudgetCUTotal-key.UsedCUTotal)*100)/100)
			budgetInfo["remaining_cu_total"] = remTotal
			if remTotal < scopedSum.SchedulableCU {
				scopedSum.SchedulableCU = remTotal
			}
		}
		if key.MaxBudgetCUDaily > 0 {
			usedToday := key.UsedCUToday
			today := time.Now().UTC().Format("2006-01-02")
			if key.DailyUsageDate != "" && key.DailyUsageDate != today {
				usedToday = 0
			}
			remDaily := math.Max(0, math.Round((key.MaxBudgetCUDaily-usedToday)*100)/100)
			budgetInfo["remaining_cu_daily"] = remDaily
		}

		var eligibleForSummary []*models.Account
		if s.pool != nil {
			for _, a := range accounts {
				if a != nil && a.Health != models.HealthRevokedByUser && accountMatchesAllowedGroups(a, key.AllowedGroups) {
					prov := a.EffectiveProvider()
					if prov == models.ProviderColab || prov == models.ProviderSSH {
						eligibleForSummary = append(eligibleForSummary, a)
					}
				}
			}
		}

		return jsonToolResult(map[string]any{
			"pool_totals":       scopedSum,
			"summary":           scopedSum,
			"providers_summary": buildHybridProvidersSummary(eligibleForSummary),
			"accounts":          []any{},
			"api_key_budget":    budgetInfo,
		}), traceSummary{}, nil
	}

	if tagFilter != "" {
		summary = s.computeTagFilteredSummary(ctx, accounts)
	}

	return jsonToolResult(map[string]any{
		"pool_totals":       summary,
		"summary":           summary,
		"providers_summary": buildHybridProvidersSummary(accounts),
		"accounts":          accounts,
	}), traceSummary{}, nil
}

func (s *Server) computeTagFilteredSummary(ctx context.Context, accounts []*models.Account) *models.QuotaSummary {
	sum := &models.QuotaSummary{
		GPUEquivalence: make(map[models.AcceleratorType]models.GPUHourEquivalence, len(models.HardwareCatalog)),
		UpdatedAt:      time.Now().UTC(),
	}
	allowedAccIDs := make(map[string]bool, len(accounts))
	eligibleAccs := make([]*models.Account, 0, len(accounts))
	for _, a := range accounts {
		if a == nil || a.Health == models.HealthRevokedByUser {
			continue
		}
		prov := a.EffectiveProvider()
		if prov != models.ProviderColab && prov != models.ProviderSSH {
			continue
		}
		allowedAccIDs[a.ID] = true
		eligibleAccs = append(eligibleAccs, a)
		sum.AccountsTotal++
		isSched := a.Health.IsSchedulable() && a.Enabled
		if isSched {
			sum.AccountsHealthy++
		}
		if a.ActiveAssignments > 0 {
			sum.AccountsWorking++
		}
		if a.IsContributor {
			sum.AccountsContributor++
		}
		if prov == models.ProviderColab {
			sum.TotalAvailableCU += a.PaidCUBalance
			if isSched {
				sched := a.SchedulableCU
				if sched <= 0 && a.PaidCUBalance > a.Guardrails.MinReserveCU {
					sched = a.PaidCUBalance - a.Guardrails.MinReserveCU
				}
				sum.SchedulableCU += sched
			}
			if a.FreeQuota != nil && a.FreeQuota.RemainingMilliCCU > 0 && isSched {
				sum.FreeT4WindowsReady++
			}
		}
		if isSched {
			sum.TotalVMSlots += a.EffectiveMaxConcurrentVMs()
		}
	}
	sum.TotalAvailableCU = math.Round(sum.TotalAvailableCU*100) / 100
	sum.SchedulableCU = math.Round(sum.SchedulableCU*100) / 100
	sum.EstimatedValueUSD = math.Round(sum.TotalAvailableCU*0.10*100) / 100

	if s.runtime != nil && len(allowedAccIDs) > 0 {
		if list, lErr := s.runtime.ListSessions(ctx, models.SessionFilter{ActiveOnly: true}); lErr == nil {
			for _, sess := range list {
				if sess != nil && allowedAccIDs[sess.AccountID] &&
					sess.Status != models.SessionStopped && sess.Status != models.SessionLost {
					sum.ActiveVMs++
					sum.ActiveBurnRateCUHr += sess.BurnRateCUHr
					if spec, ok := models.GetHardwareSpec(sess.Accelerator); ok {
						sum.TotalOnlineVRAMGB += spec.VRAMGB
					}
				}
			}
			sum.ActiveBurnRateCUHr = math.Round(sum.ActiveBurnRateCUHr*100) / 100
		}
	}

	for _, spec := range models.HardwareCatalog {
		eligibleForTier := 0
		slotsForTier := 0
		for _, a := range eligibleAccs {
			if !a.Enabled || !a.Health.IsSchedulable() {
				continue
			}
			if ent, hasEnt := a.GPUEntitlements[spec.Accelerator]; hasEnt && (ent.Status == models.EntitlementIneligible || ent.Status == models.EntitlementTierRestricted) {
				continue
			}
			eligibleForTier++
			slotsForTier += a.EffectiveMaxConcurrentVMs()
		}
		rate := spec.DefaultBurnRateCUHr
		availHrs := 0.0
		schedHrs := 0.0
		if rate > 0 {
			availHrs = math.Round((sum.TotalAvailableCU/rate)*100) / 100
			schedHrs = math.Round((sum.SchedulableCU/rate)*100) / 100
		}
		sum.GPUEquivalence[spec.Accelerator] = models.GPUHourEquivalence{
			Accelerator:       spec.Accelerator,
			DisplayName:       spec.DisplayName,
			ShortLabel:        spec.ShortLabel,
			VRAMGB:            spec.VRAMGB,
			BurnRateCUHr:      rate,
			CalibrationSource: models.CalibrationReference,
			AvailableHours:    availHrs,
			SchedulableHours:  schedHrs,
			EligibleAccounts:  eligibleForTier,
			MaxParallelSlots:  slotsForTier,
		}
	}
	return sum
}

// ============================================================================
// v1.2 Smart MCP GPU Grabber, Polite Waitlist & Loud Downgrade Guard
// ============================================================================

type transientCooldownResetter interface {
	ResetTransientCooldowns(ctx context.Context, accountID string) (*models.Account, error)
}

func isFlagshipGPU(acc models.AcceleratorType) bool {
	return acc == models.AcceleratorG4 || acc == models.AcceleratorH100 || acc == models.AcceleratorA100
}

// resolveStrictAndFallback enforces strict GPU matching by default whenever the caller
// explicitly requests a flagship GPU (G4, H100, A100) without opting into auto_fallback.
func resolveStrictAndFallback(explicitGPU bool, accel models.AcceleratorType, args map[string]any) (strictGPU bool, autoFallback bool) {
	strictArg, hasStrict := argOptionalBool(args, "strict_gpu")
	fbArg, hasFB := argOptionalBool(args, "auto_fallback")

	switch {
	case hasStrict && strictArg:
		return true, false
	case hasFB:
		if fbArg {
			return false, true
		}
		return true, false
	case hasStrict && !strictArg:
		return false, true
	case explicitGPU && accel == models.AcceleratorG4:
		// Browser parity: explicit G4 defaults to auto-fallback (G4 -> A100 High-RAM).
		return false, true
	case explicitGPU && isFlagshipGPU(accel):
		return true, false
	default:
		return false, true
	}
}

func resolveWaitlistTimeoutSec(accel models.AcceleratorType, provider models.ProviderType, args map[string]any) int {
	if raw, ok := args["waitlist_timeout_sec"]; ok && raw != nil {
		sec := int(argFloat(args, "waitlist_timeout_sec", 0))
		if sec < 0 {
			return 0
		}
		if sec > maxWaitlistTimeoutSec {
			return maxWaitlistTimeoutSec
		}
		return sec
	}
	if provider != "" && provider != models.ProviderColab {
		return 0
	}
	if isFlagshipGPU(accel) {
		return defaultFlagshipWaitlistSec
	}
	return 0
}

func nextWaitlistBackoff(attempt int) time.Duration {
	if mcpWaitlistRetryInterval > 0 {
		return mcpWaitlistRetryInterval
	}
	schedule := [...]time.Duration{
		6 * time.Second,
		12 * time.Second,
		20 * time.Second,
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(schedule) {
		idx = len(schedule) - 1
	}
	base := schedule[idx]
	jitterMax := int64(base / 4)
	if jitterMax <= 0 {
		return base
	}
	return base + time.Duration(rand.Int64N(jitterMax))
}

func isTransientShortageError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	lower := strings.ToLower(err.Error())
	// Permanent ACL, auth, budget, or validation errors must fail immediately without waiting.
	for _, hard := range []string{
		"invalid_grant",
		"auth_expired",
		"unauthorized",
		"forbidden",
		"permission denied",
		"not permitted",
		"api key",
		"budget",
		"revoked",
		"unsupported accelerator",
		"provider is not supported",
		"account pool is empty",
		"zero enabled accounts match",
		"invalid max_price_usd_hr",
		"invalid gpu_count",
		"invalid gpu_indices",
	} {
		if strings.Contains(lower, hard) {
			return false
		}
	}
	for _, transient := range []string{
		"503",
		"capacity",
		"timed out",
		"timeout",
		"deadline exceeded",
		"412",
		"max_concurrency",
		"max concurrent",
		"max_concurrent_vms",
		"toomanyassignments",
		"too many assignments",
		"cooldown",
		"temporarily unavailable",
		"service unavailable",
		"backend busy",
	} {
		if strings.Contains(lower, transient) {
			return true
		}
	}
	return false
}

func hasProvisionArgs(args map[string]any) bool {
	for _, key := range []string{
		"gpu", "tpu", "accelerator",
		"strict_gpu", "auto_fallback", "waitlist_timeout_sec",
		"provider", "gpu_count", "gpu_indices", "max_price_usd_hr", "allow_external_fallback",
	} {
		if v, ok := args[key]; ok && v != nil {
			if s, okStr := v.(string); okStr && strings.TrimSpace(s) == "" {
				continue
			}
			return true
		}
	}
	return false
}

func parseGrabberRequest(
	cctx callContext,
	args map[string]any,
	sessionName string,
	defaultAccel models.AcceleratorType,
) (allocReq models.SessionAllocRequest, explicitGPU bool, waitlistSec int, err error) {
	rawSpecified := firstStr(argStr(args, "gpu"), argStr(args, "tpu"), argStr(args, "accelerator"))
	explicitGPU = rawSpecified != ""
	rawAccel := firstStr(rawSpecified, string(defaultAccel))
	accel, err := models.NormalizeAccelerator(rawAccel)
	if err != nil {
		return models.SessionAllocRequest{}, explicitGPU, 0, err
	}

	_, autoFallback := resolveStrictAndFallback(explicitGPU, accel, args)

	var provider models.ProviderType
	if rawProv := strings.TrimSpace(argStr(args, "provider")); rawProv != "" {
		normProv := models.NormalizeProviderType(rawProv)
		switch normProv {
		case models.ProviderColab, models.ProviderSSH:
			provider = normProv
		default:
			return models.SessionAllocRequest{}, explicitGPU, 0, fmt.Errorf("unsupported provider %q (valid: colab, ssh)", rawProv)
		}
	}

	waitlistSec = resolveWaitlistTimeoutSec(accel, provider, args)

	gpuCount := 0
	if rawCnt, ok := args["gpu_count"]; ok && rawCnt != nil {
		cntFloat := argFloat(args, "gpu_count", -1)
		if math.IsNaN(cntFloat) || math.IsInf(cntFloat, 0) || cntFloat < 0 || math.Trunc(cntFloat) != cntFloat {
			return models.SessionAllocRequest{}, explicitGPU, 0, errors.New("invalid gpu_count: must be a positive integer")
		}
		gpuCount = int(cntFloat)
	}

	gpuIndices, idxErr := argIntSlice(args, "gpu_indices")
	if idxErr != nil {
		return models.SessionAllocRequest{}, explicitGPU, 0, idxErr
	}

	maxPrice := 0.0
	if rawPrice, ok := args["max_price_usd_hr"]; ok && rawPrice != nil {
		p := argFloat(args, "max_price_usd_hr", -1)
		if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 {
			return models.SessionAllocRequest{}, explicitGPU, 0, errors.New("invalid max_price_usd_hr: must be a non-negative finite number")
		}
		maxPrice = p
	}

	allowExt := argBool(args, "allow_external_fallback", false)
	minVRAMGB, vramErr := argStrictInt(args, "min_vram_gb", 0)
	if vramErr != nil {
		return models.SessionAllocRequest{}, explicitGPU, 0, vramErr
	}
	if minVRAMGB < 0 || minVRAMGB > 1024 {
		return models.SessionAllocRequest{}, explicitGPU, 0, fmt.Errorf("invalid min_vram_gb %d: must be between 0 and 1024", minVRAMGB)
	}
	highMem := argBool(args, "high_mem", true)
	if accel == models.AcceleratorA100 && minVRAMGB > 40 {
		highMem = true
	}

	allocReq = models.SessionAllocRequest{
		Name:                  sessionName,
		Accelerator:           accel,
		HighMem:               highMem,
		MinVRAMGB:             minVRAMGB,
		RequireLargeVRAM:      minVRAMGB >= 40,
		Strategy:              cctx.effectiveStrategy(argStr(args, "strategy")),
		AccountSelector:       cctx.effectiveAccount(argStr(args, "account")),
		AllowedGroups:         cctx.allowedGroups(),
		AutoFallback:          autoFallback,
		StickyKey:             cctx.stickyKey,
		APIKeyID:              cctx.apiKeyID(),
		CallerName:            cctx.clientName,
		ExperimentID:          argStr(args, "experiment_id"),
		Provider:              provider,
		GPUCount:              gpuCount,
		GPUIndices:            gpuIndices,
		MaxPriceUSDHr:         maxPrice,
		AllowExternalFallback: allowExt,
	}
	return allocReq, explicitGPU, waitlistSec, nil
}

func accountMatchesSelectorQuick(acc *models.Account, selector string) bool {
	sel := strings.TrimSpace(selector)
	if sel == "" || strings.EqualFold(sel, "all") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(sel), "id:") {
		return acc.ID == strings.TrimSpace(sel[3:])
	}
	if strings.HasPrefix(strings.ToLower(sel), "email:") {
		return strings.EqualFold(acc.Email, strings.TrimSpace(sel[6:]))
	}
	if strings.HasPrefix(strings.ToLower(sel), "tag:") {
		wantTag := strings.TrimSpace(sel[4:])
		for _, t := range acc.Tags {
			if strings.EqualFold(t, wantTag) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(strings.ToLower(sel), "group:") {
		wantGrp := strings.TrimSpace(sel[6:])
		for _, g := range acc.Groups {
			if strings.EqualFold(g, wantGrp) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(strings.ToLower(sel), "provider:") {
		wantProv := models.NormalizeProviderType(strings.TrimSpace(sel[9:]))
		return acc.EffectiveProvider() == wantProv
	}
	return acc.ID == sel || strings.EqualFold(acc.Email, sel) || strings.EqualFold(acc.Alias, sel)
}

func (s *Server) rotateWaitlistTransientCooldowns(
	ctx context.Context,
	req models.SessionAllocRequest,
	accel models.AcceleratorType,
	attempt int,
) {
	if s.pool == nil || attempt < 2 {
		return
	}
	if req.Provider != "" && req.Provider != models.ProviderColab {
		return
	}
	resetter, ok := s.pool.(transientCooldownResetter)
	if !ok {
		return
	}
	accounts, err := s.pool.ListAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return
	}
	var cooled []*models.Account
	for _, acc := range accounts {
		if acc == nil || !acc.Enabled || acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		if !accountMatchesAllowedGroups(acc, req.AllowedGroups) {
			continue
		}
		if !accountMatchesSelectorQuick(acc, req.AccountSelector) {
			continue
		}
		if allowed, _ := s.pool.CanScheduleAccount(acc, accel); allowed {
			// At least one eligible Colab account is already schedulable; no need to clear cooldowns.
			return
		}
		hasTransientGPUCooldown := false
		if ent, hasEnt := acc.GPUEntitlements[accel]; hasEnt && ent.Status == models.EntitlementCooldown {
			hasTransientGPUCooldown = true
		}
		maxVMs := acc.MaxConcurrentVMs
		if maxVMs <= 0 {
			maxVMs = 2
		}
		hasTransientAcctCooldown := (acc.Health == models.HealthMaxConcurrency && acc.ActiveAssignments < maxVMs) ||
			acc.Health == models.HealthCooldownRateLimit
		if hasTransientGPUCooldown || hasTransientAcctCooldown {
			cooled = append(cooled, acc)
		}
	}
	if len(cooled) == 0 {
		return
	}
	sort.Slice(cooled, func(i, j int) bool {
		return cooled[i].ID < cooled[j].ID
	})
	target := cooled[(attempt-2)%len(cooled)]
	_, _ = resetter.ResetTransientCooldowns(ctx, target.ID)
}

func (s *Server) createSessionWithGrabber(
	ctx context.Context,
	cctx callContext,
	args map[string]any,
	sessionName string,
	defaultAccel models.AcceleratorType,
) (sess *models.RuntimeSession, waitlistAttempts int, reqGPU models.AcceleratorType, err error) {
	allocReq, _, waitlistSec, err := parseGrabberRequest(cctx, args, sessionName, defaultAccel)
	if err != nil {
		return nil, 0, defaultAccel, err
	}
	allocReq.LeaseHolder = deriveMCPCallerLeaseHolder(cctx, args)
	allocReq.LeaseTask = argStr(args, "lease_task")
	allocReq.LeaseTTLMin = int(argFloat(args, "lease_ttl_min", 30))
	reqGPU = allocReq.Accelerator

	if waitlistSec <= 0 {
		sess, err = s.runtime.CreateSession(ctx, allocReq)
		return sess, 1, reqGPU, err
	}

	deadline := time.Now().Add(time.Duration(waitlistSec) * time.Second)

	var lastErr error
	for {
		if ctx.Err() != nil {
			return nil, waitlistAttempts, reqGPU, ctx.Err()
		}
		waitlistAttempts++

		attemptReq := allocReq
		if waitlistAttempts > 1 {
			if attemptReq.Strategy == "" {
				attemptReq.Strategy = models.StrategyRoundRobin
			}
			s.rotateWaitlistTransientCooldowns(ctx, attemptReq, reqGPU, waitlistAttempts)
		}

		// Pass parent ctx (NOT a 45s waitlist deadline) into CreateSession so multi-account
		// Colab failover and 60-180s RunPod/Vast.ai cold boots never abort mid-flight, while
		// client disconnect / MCP notifications/cancelled still cancel immediately.
		sess, err = s.runtime.CreateSession(ctx, attemptReq)
		if err == nil {
			return sess, waitlistAttempts, reqGPU, nil
		}
		if ctx.Err() != nil {
			return nil, waitlistAttempts, reqGPU, ctx.Err()
		}
		lastErr = err
		if !isTransientShortageError(err) {
			return nil, waitlistAttempts, reqGPU, err
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, waitlistAttempts, reqGPU, fmt.Errorf(
				"GPU waitlist timed out after %ds (%d attempts) waiting for %s: %w (retry with waitlist_timeout_sec=180, allow_external_fallback=true, or auto_fallback=true)",
				waitlistSec, waitlistAttempts, reqGPU, lastErr,
			)
		}

		delay := nextWaitlistBackoff(waitlistAttempts)
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, waitlistAttempts, reqGPU, ctx.Err()
		case <-timer.C:
		}
	}
}

func gpuVRAMGB(acc models.AcceleratorType, sess *models.RuntimeSession) int {
	if sess != nil {
		if sess.Resources != nil && len(sess.Resources.GPUs) > 0 && sess.Resources.GPUs[0].MemoryTotalBytes > 0 {
			gb := int((sess.Resources.GPUs[0].MemoryTotalBytes + (512 << 20)) / (1 << 30))
			if gb > 0 {
				return gb
			}
		}
		if strings.TrimSpace(sess.RemoteGPUName) != "" {
			if _, gb := models.NormalizeExternalGPUName(sess.RemoteGPUName, 0); gb > 0 {
				return gb
			}
		}
	}
	if spec, ok := models.GetHardwareSpec(acc); ok {
		return spec.VRAMGB
	}
	return 0
}

func gpuRelativePerfScore(acc models.AcceleratorType) float64 {
	switch acc {
	case models.AcceleratorH100:
		return 10.0
	case models.AcceleratorG4:
		return 6.0
	case models.AcceleratorA100:
		return 5.0
	case models.AcceleratorV6E1:
		return 4.0
	case models.AcceleratorV5E1:
		return 2.5
	case models.AcceleratorL4:
		return 2.0
	case models.AcceleratorT4:
		return 1.0
	default:
		return 0.0
	}
}

func buildDowngradeWarning(reqGPU, actualGPU models.AcceleratorType, reqVRAM, actualVRAM int) string {
	if actualGPU == models.AcceleratorCPU {
		return fmt.Sprintf(
			"⚠️ GPU DOWNGRADED: requested %s (%dGB) -> assigned CPU (0GB, NO GPU acceleration). Verify VRAM fit before running heavy jobs, or retry with strict_gpu=true, waitlist_timeout_sec=180, or allow_external_fallback=true.",
			reqGPU, reqVRAM,
		)
	}
	reqScore := gpuRelativePerfScore(reqGPU)
	actScore := gpuRelativePerfScore(actualGPU)
	speedNote := ""
	if reqScore > 0 && actScore > 0 && reqScore/actScore >= 1.5 {
		factor := int(math.Round(reqScore / actScore))
		if factor < 2 {
			factor = 2
		}
		speedNote = fmt.Sprintf(", ~%dx slower", factor)
	}
	return fmt.Sprintf(
		"⚠️ GPU DOWNGRADED: requested %s (%dGB) -> assigned %s (%dGB%s). Verify VRAM fit before running heavy jobs, or retry with strict_gpu=true, waitlist_timeout_sec=180, or allow_external_fallback=true.",
		reqGPU, reqVRAM, actualGPU, actualVRAM, speedNote,
	)
}

func effectiveSessionProviderStr(sess *models.RuntimeSession) string {
	if sess == nil || strings.TrimSpace(string(sess.Provider)) == "" {
		return string(models.ProviderColab)
	}
	return string(models.NormalizeProviderType(string(sess.Provider)))
}

func populateSessionMetaFields(
	payload map[string]any,
	sess *models.RuntimeSession,
	requestedGPU models.AcceleratorType,
	waitlistAttempts int,
) (wasDowngraded bool, downgradeWarning string) {
	if sess == nil {
		return false, ""
	}
	reqGPU := requestedGPU
	if reqGPU == "" {
		reqGPU = sess.RequestedAccelerator
	}
	actualGPU := sess.Accelerator
	if reqGPU == "" {
		reqGPU = actualGPU
	}

	reqVRAM := gpuVRAMGB(reqGPU, nil)
	actualVRAM := gpuVRAMGB(actualGPU, sess)
	wasDowngraded = sess.FallbackApplied || (reqGPU != "" && actualGPU != "" && actualGPU != reqGPU)

	gpuIndices := sess.GPUIndices
	if gpuIndices == nil {
		gpuIndices = []int{}
	}

	payload["provider"] = effectiveSessionProviderStr(sess)
	payload["remote_gpu_name"] = sess.RemoteGPUName
	payload["gpu_indices"] = gpuIndices
	payload["hourly_cost_usd"] = sess.HourlyCostUSD
	payload["waitlist_attempts"] = waitlistAttempts
	payload["warm_pool_held"] = sess.WarmPoolHeld
	payload["warm_pool_until"] = sess.WarmPoolUntil
	payload["warm_pool_reused_count"] = sess.WarmPoolReusedCount
	payload["lease_state"] = string(sess.LeaseState)
	payload["lease_holder"] = sess.LeaseHolder
	payload["lease_task"] = sess.LeaseTask
	payload["lease_expires_at"] = sess.LeaseExpiresAt
	payload["uptime_sec"] = sess.UptimeSec
	payload["max_lifetime_sec"] = sess.MaxLifetimeSec
	payload["remaining_lifetime_sec"] = sess.RemainingLifetimeSec
	payload["idle_sec"] = sess.IdleSec
	payload["lifetime_stage"] = string(sess.LifetimeStage)
	if sess.TerminationReason != "" {
		payload["termination_reason"] = string(sess.TerminationReason)
	}
	payload["requested_gpu"] = string(reqGPU)
	payload["actual_gpu"] = string(actualGPU)
	payload["requested_vram_gb"] = reqVRAM
	payload["actual_vram_gb"] = actualVRAM
	payload["was_downgraded"] = wasDowngraded

	if wasDowngraded {
		downgradeWarning = buildDowngradeWarning(reqGPU, actualGPU, reqVRAM, actualVRAM)
		payload["downgrade_warning"] = downgradeWarning
	}
	return wasDowngraded, downgradeWarning
}

func kernelExecResultToMap(res models.KernelExecResult) map[string]any {
	m := map[string]any{
		"session":         res.Session,
		"executionId":     res.ExecutionID,
		"executionCount":  res.ExecutionCount,
		"status":          res.Status,
		"stdout":          res.Stdout,
		"stderr":          res.Stderr,
		"outputTruncated": res.OutputTruncated,
		"durationMs":      res.DurationMs,
	}
	if res.Result != "" {
		m["result"] = res.Result
	}
	if res.ExecutionError != nil {
		m["executionError"] = res.ExecutionError
	}
	if len(res.RichOutputs) > 0 {
		m["richOutputs"] = res.RichOutputs
	}
	return m
}

func (s *Server) toolCreateRuntime(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return nil, traceSummary{}, errors.New("runtime engine unavailable")
	}

	name := firstStr(argStr(args, "session"), argStr(args, "name"))
	sess, waitlistAttempts, reqGPU, err := s.createSessionWithGrabber(ctx, cctx, args, name, models.AcceleratorG4)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, s.recordCreateCapacityFailureAndHint(cctx.stickyKey, reqGPU, err)
	}
	s.resetCreateCapacityStreak(cctx.stickyKey, reqGPU)

	effectiveReqGPU := sess.RequestedAccelerator
	if effectiveReqGPU == "" {
		effectiveReqGPU = reqGPU
	}

	payload := map[string]any{
		"session":                   sess.Name,
		"id":                        sess.ID,
		"endpoint":                  sess.Endpoint,
		"variant":                   sess.Variant,
		"requested_accelerator":     effectiveReqGPU,
		"assigned_accelerator":      sess.Accelerator,
		"fallback_applied":          sess.FallbackApplied,
		"machine_shape":             sess.Shape,
		"estimated_burn_rate_cu_hr": sess.BurnRateCUHr,
		"colab_web_url":             sess.ColabWebURL,
	}
	if cctx.apiKey == nil {
		payload["account_id"] = sess.AccountID
		payload["account_email"] = sess.AccountEmail
	}
	wasDowngraded, downgradeWarning := populateSessionMetaFields(payload, sess, effectiveReqGPU, waitlistAttempts)

	banner := downgradeWarning
	if sess.WarmPoolReusedCount > 0 {
		handoffNote := fmt.Sprintf(
			"⚡ 0ms Warm Pool handoff: reused warm %s GPU (reuse #%d, preserved /content & HF caches, skipped Colab 503 queue).",
			sess.Accelerator, sess.WarmPoolReusedCount,
		)
		payload["warm_pool_handoff"] = true
		payload["warm_pool_note"] = handoffNote
		if banner != "" {
			banner = banner + "\n" + handoffNote
		} else {
			banner = handoffNote
		}
	}

	banner = joinMCPBanners(banner, buildLifetimeWarningBanner(sess))

	fb := ""
	if wasDowngraded {
		fb = fmt.Sprintf("%s -> %s", effectiveReqGPU, sess.Accelerator)
	}

	return jsonToolResultWithBanner(banner, payload), traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		reqGPU:       reqGPU,
		assignedGPU:  sess.Accelerator,
		fallback:     fb,
	}, nil
}

var mcpEmailRedactRegex = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

func redactEmailsInMCPText(s string, knownEmail string) string {
	if s == "" {
		return ""
	}
	if knownEmail != "" {
		s = strings.ReplaceAll(s, " ("+knownEmail+")", "")
		s = strings.ReplaceAll(s, knownEmail, "pooled-account")
	}
	return mcpEmailRedactRegex.ReplaceAllString(s, "pooled-account")
}

func redactSessionForScopedKey(sess *models.RuntimeSession) *models.RuntimeSession {
	if sess == nil {
		return nil
	}
	cp := *sess
	origEmail := sess.AccountEmail
	cp.AccountEmail = ""
	cp.AccountID = ""
	cp.StatusMessage = redactEmailsInMCPText(cp.StatusMessage, origEmail)
	if len(sess.Timeline) > 0 {
		tl := make([]models.ExecutionStep, len(sess.Timeline))
		for i, step := range sess.Timeline {
			step.Label = redactEmailsInMCPText(step.Label, origEmail)
			step.Detail = redactEmailsInMCPText(step.Detail, origEmail)
			tl[i] = step
		}
		cp.Timeline = tl
	}
	if len(sess.RecentLogs) > 0 {
		logs := make([]string, len(sess.RecentLogs))
		for i, line := range sess.RecentLogs {
			logs[i] = redactEmailsInMCPText(line, origEmail)
		}
		cp.RecentLogs = logs
	}
	if len(sess.Cells) > 0 {
		cells := make([]models.NotebookCell, len(sess.Cells))
		for i, cell := range sess.Cells {
			if len(cell.Outputs) > 0 {
				outs := make([]models.KernelRichOutput, len(cell.Outputs))
				for j, ro := range cell.Outputs {
					ro.TextData = redactEmailsInMCPText(ro.TextData, origEmail)
					ro.Title = redactEmailsInMCPText(ro.Title, origEmail)
					outs[j] = ro
				}
				cell.Outputs = outs
			}
			cells[i] = cell
		}
		cp.Cells = cells
	}
	return &cp
}

func (s *Server) pooledEmailsForRedaction(ctx context.Context, primary string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(em string) {
		em = strings.TrimSpace(em)
		if em == "" {
			return
		}
		lw := strings.ToLower(em)
		if !seen[lw] {
			seen[lw] = true
			out = append(out, em)
		}
	}
	add(primary)
	if s.pool != nil {
		if accs, err := s.pool.ListAccounts(ctx); err == nil {
			for _, a := range accs {
				if a != nil {
					add(a.Email)
				}
			}
		}
	}
	return out
}

func replaceKnownMCPEmailsCI(text string, emails []string) string {
	if text == "" || len(emails) == 0 {
		return text
	}
	for _, em := range emails {
		if em == "" {
			continue
		}
		re := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(em))
		text = re.ReplaceAllString(text, "pooled-account")
	}
	return text
}

func redactMCPRichOutputs(outs []models.KernelRichOutput, knownEmails []string) []models.KernelRichOutput {
	if len(outs) == 0 || len(knownEmails) == 0 {
		return outs
	}
	res := make([]models.KernelRichOutput, len(outs))
	for i, ro := range outs {
		ro.TextData = replaceKnownMCPEmailsCI(ro.TextData, knownEmails)
		ro.Title = replaceKnownMCPEmailsCI(ro.Title, knownEmails)
		res[i] = ro
	}
	return res
}

func redactExecResultForScopedKey(res *models.KernelExecResult, knownEmails []string) *models.KernelExecResult {
	if res == nil {
		return nil
	}
	cp := *res
	cp.Stdout = replaceKnownMCPEmailsCI(cp.Stdout, knownEmails)
	cp.Stderr = replaceKnownMCPEmailsCI(cp.Stderr, knownEmails)
	cp.Result = replaceKnownMCPEmailsCI(cp.Result, knownEmails)
	cp.RichOutputs = redactMCPRichOutputs(cp.RichOutputs, knownEmails)
	if cp.ExecutionError != nil {
		errCp := *cp.ExecutionError
		errCp.Value = replaceKnownMCPEmailsCI(errCp.Value, knownEmails)
		if len(errCp.Traceback) > 0 {
			tb := make([]string, len(errCp.Traceback))
			for i, ln := range errCp.Traceback {
				tb[i] = replaceKnownMCPEmailsCI(ln, knownEmails)
			}
			errCp.Traceback = tb
		}
		cp.ExecutionError = &errCp
	}
	return &cp
}

func redactExperimentForScopedKey(exp *models.Experiment) *models.Experiment {
	if exp == nil {
		return nil
	}
	cp := *exp
	cp.LocalOutputDir = ""
	cp.MergedJSONLPath = ""
	if len(exp.Shards) > 0 {
		shards := make([]models.ExperimentShard, len(exp.Shards))
		for i, sh := range exp.Shards {
			origEmail := sh.AccountEmail
			sh.AccountEmail = ""
			sh.AccountID = ""
			if sh.LogTail != "" {
				sh.LogTail = redactEmailsInMCPText(sh.LogTail, origEmail)
			}
			shards[i] = sh
		}
		cp.Shards = shards
	}
	return &cp
}

func redactTeardownResultForScopedKey(res *models.ExperimentTeardownResult) *models.ExperimentTeardownResult {
	if res == nil {
		return nil
	}
	cp := *res
	cp.MergedJSONLPath = ""
	cp.ExportedNotebooks = nil
	return &cp
}

type mcpForceDestroyer interface {
	ForceDestroySession(ctx context.Context, idOrName string) error
}

// mcpSessionEnvelope explicitly surfaces warm-pool metadata on list/status MCP responses
// even when fields hold their zero values (`false` / `null` / `0`).
type mcpSessionEnvelope struct {
	*models.RuntimeSession
	WarmPoolHeld         bool                     `json:"warm_pool_held"`
	WarmPoolUntil        *time.Time               `json:"warm_pool_until"`
	WarmPoolReusedCount  int                      `json:"warm_pool_reused_count"`
	LeaseState           models.LeaseState        `json:"lease_state,omitempty"`
	LeaseHolder          string                   `json:"lease_holder,omitempty"`
	LeaseTask            string                   `json:"lease_task,omitempty"`
	LeaseExpiresAt       *time.Time               `json:"lease_expires_at,omitempty"`
	MaxLifetimeSec       int64                    `json:"max_lifetime_sec"`
	RemainingLifetimeSec int64                    `json:"remaining_lifetime_sec"`
	IdleSec              int64                    `json:"idle_sec"`
	LifetimeStage        models.LifetimeStage     `json:"lifetime_stage,omitempty"`
	TerminationReason    models.TerminationReason `json:"termination_reason,omitempty"`
}

func wrapMCPSession(sess *models.RuntimeSession) *mcpSessionEnvelope {
	if sess == nil {
		return nil
	}
	return &mcpSessionEnvelope{
		RuntimeSession:       sess,
		WarmPoolHeld:         sess.WarmPoolHeld,
		WarmPoolUntil:        sess.WarmPoolUntil,
		WarmPoolReusedCount:  sess.WarmPoolReusedCount,
		LeaseState:           sess.LeaseState,
		LeaseHolder:          sess.LeaseHolder,
		LeaseTask:            sess.LeaseTask,
		LeaseExpiresAt:       sess.LeaseExpiresAt,
		MaxLifetimeSec:       sess.MaxLifetimeSec,
		RemainingLifetimeSec: sess.RemainingLifetimeSec,
		IdleSec:              sess.IdleSec,
		LifetimeStage:        sess.LifetimeStage,
		TerminationReason:    sess.TerminationReason,
	}
}

func (s *Server) toolListRuntimes(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return jsonToolResult(map[string]any{"sessions": []any{}}), traceSummary{}, nil
	}
	list, err := s.runtime.ListSessions(ctx, models.SessionFilter{
		AccountID:    argStr(args, "account"),
		ExperimentID: argStr(args, "experiment_id"),
		ActiveOnly:   argBool(args, "active_only", false),
		SyncBackend:  argBool(args, "sync_backend", false) && cctx.apiKey == nil,
	})
	if err != nil {
		return nil, traceSummary{}, err
	}
	if cctx.apiKey != nil {
		scoped := make([]*models.RuntimeSession, 0, len(list))
		for _, sess := range list {
			if sess != nil && !sess.AdoptedExternal && sess.APIKeyID == cctx.apiKey.ID {
				scoped = append(scoped, redactSessionForScopedKey(sess))
			}
		}
		list = scoped
	}
	wrapped := make([]*mcpSessionEnvelope, 0, len(list))
	for _, sess := range list {
		if sess != nil {
			wrapped = append(wrapped, wrapMCPSession(sess))
		}
	}
	return jsonToolResult(map[string]any{"sessions": wrapped}), traceSummary{}, nil
}

func (s *Server) toolSessionStatus(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	sess, err := s.authorizeSession(ctx, cctx, sid)
	if err != nil {
		return nil, traceSummary{}, err
	}
	outSess := sess
	if cctx.apiKey != nil {
		outSess = redactSessionForScopedKey(sess)
	}
	statusBanner := buildLifetimeWarningBanner(outSess)
	if outSess.Status == models.SessionLost {
		reason := outSess.TerminationReason
		if reason == "" {
			reason = models.TerminationUpstreamPreempted
		}
		statusBanner = fmt.Sprintf(
			"⚠️ SESSION RECLAIMED BY GOOGLE (%s, %s, reason=%s, ran %s): %s",
			outSess.ID, outSess.Accelerator, reason, formatLifetimeDuration(outSess.UptimeSec), outSess.StatusMessage,
		)
	}
	return jsonToolResultWithBanner(statusBanner, wrapMCPSession(outSess)), traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		assignedGPU:  sess.Accelerator,
	}, nil
}

type mcpWaitingConsumerChecker interface {
	HasWaitingConsumerForSession(ctx context.Context, sess *models.RuntimeSession) bool
}

type mcpScarceGPUShield interface {
	IsScarceColabGPUProtectedFromMCPDestroy(ctx context.Context, sess *models.RuntimeSession) bool
}

func (s *Server) toolStopRuntime(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	sess, err := s.authorizeSession(ctx, cctx, sid)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes, locked := s.checkSessionLeaseConflict(sess, cctx, args); locked {
		return lockedRes, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, nil
	}
	forceDestroy := argBool(args, "force_destroy", false)
	forceIntercepted := false
	alreadyWarmShielded := false
	scarceShielded := false
	if shield, ok := s.runtime.(mcpScarceGPUShield); ok && shield.IsScarceColabGPUProtectedFromMCPDestroy(ctx, sess) {
		scarceShielded = true
	}
	hasWaitingConsumer := false
	if checker, ok := s.runtime.(mcpWaitingConsumerChecker); ok && checker.HasWaitingConsumerForSession(ctx, sess) {
		hasWaitingConsumer = true
	}
	// Protect healthy scarce Colab flagship GPUs (G4/H100/A100) from destructive MCP force_destroy
	// and duplicate stop calls (e.g. a Python script crashing into `finally: force_destroy=true`
	// after 27s and permanently destroying a 96GB G4 or A100). Desktop UI REST `?force=true` and
	// CLI `colab stop --force` retain unconditional admin force-destroy control.
	if forceDestroy && (scarceShielded || hasWaitingConsumer) {
		forceDestroy = false
		forceIntercepted = true
	}
	var stopErr error
	if (scarceShielded || hasWaitingConsumer) && sess.WarmPoolHeld {
		// Session is ALREADY parked in Warm Pool: NEVER let a duplicate MCP stop/force_destroy
		// fall through StopSession's WarmPoolHeld==true teardown branch and destroy it!
		alreadyWarmShielded = true
		if strings.TrimSpace(sess.LeaseHolder) != "" {
			if lm, ok := s.runtime.(mcpLeaseManager); ok && lm != nil {
				_, stopErr = lm.ReleaseSessionLease(ctx, sess.ID, deriveMCPCallerLeaseHolder(cctx, args), false, 0)
			}
		}
	} else if forceDestroy {
		if fd, ok := s.runtime.(mcpForceDestroyer); ok {
			stopErr = fd.ForceDestroySession(ctx, sess.ID)
		} else {
			stopErr = s.runtime.StopSession(ctx, sess.ID)
		}
	} else {
		stopErr = s.runtime.StopSession(ctx, sess.ID)
	}
	if stopErr != nil {
		return nil, traceSummary{sessionID: sess.ID}, stopErr
	}
	tr := traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		assignedGPU:  sess.Accelerator,
	}

	updated := sess
	if fresh, gErr := s.runtime.GetSession(ctx, sess.ID); gErr == nil && fresh != nil {
		updated = fresh
	}
	stillAlive := updated != nil && updated.Status != models.SessionStopped && updated.Status != models.SessionLost
	warmHeld := !forceDestroy && updated != nil && updated.WarmPoolHeld
	handedOff := !forceDestroy && stillAlive && !warmHeld
	var warmUntil *time.Time
	if warmHeld {
		warmUntil = updated.WarmPoolUntil
	}
	payload := map[string]any{
		"session":                   sess.ID,
		"unassigned":                !stillAlive,
		"endpoint":                  sess.Endpoint,
		"cu_consumed_estimate":      updated.AccumulatedCU,
		"warm_pool_held":            warmHeld,
		"handed_off":                handedOff || (warmHeld && strings.TrimSpace(updated.LeaseHolder) != ""),
		"warm_pool_until":           warmUntil,
		"force_destroyed":           forceDestroy && !stillAlive,
		"force_destroy_intercepted": forceIntercepted,
		"scarce_gpu_shielded":       scarceShielded,
	}
	untilStr := "TTL expiry"
	if warmUntil != nil {
		untilStr = warmUntil.UTC().Format(time.RFC3339)
	}
	banner := ""
	if alreadyWarmShielded && stillAlive {
		note := fmt.Sprintf(
			"🛡️ SCARCE GPU ALREADY IN WARM POOL: %s is already sanitized and parked in Warm Pool (0ms reuse ready until %s) — ignored duplicate MCP stop/force_destroy so the GPU is preserved.",
			sess.Accelerator, untilStr,
		)
		payload["note"] = note
		banner = note
	} else if forceIntercepted && stillAlive {
		var note string
		if hasWaitingConsumer {
			note = fmt.Sprintf(
				"♻️ SCARCE GPU SAVED & HANDED OFF: force_destroy=true was intercepted because another Agent is queued for %s — VRAM was cleaned and the live GPU was safely handed off / parked in Warm Pool instead of destroyed.",
				sess.Accelerator,
			)
		} else {
			note = fmt.Sprintf(
				"🛡️ SCARCE GPU PROTECTED: MCP force_destroy=true was intercepted for scarce %s GPU — VRAM was cleaned and the live GPU was parked in Warm Pool instead of destroyed (0ms reuse ready until %s; use ColabHive Desktop UI to permanently force-destroy).",
				sess.Accelerator, untilStr,
			)
		}
		payload["note"] = note
		banner = note
	} else if warmHeld {
		var note string
		if scarceShielded {
			note = fmt.Sprintf(
				"♨️ WARM POOL HELD: scarce %s GPU was parked in the Warm Pool instead of destroyed (0ms handoff ready; auto-reaps at %s). Use ColabHive Desktop UI if you intentionally want to force-destroy immediately.",
				sess.Accelerator, untilStr,
			)
		} else {
			note = fmt.Sprintf(
				"♨️ WARM POOL HELD: scarce %s GPU was parked in the Warm Pool instead of destroyed (0ms handoff ready; auto-reaps at %s). Call again with force_destroy=true to unassign immediately and stop billing.",
				sess.Accelerator, untilStr,
			)
		}
		payload["note"] = note
		banner = note
	} else if handedOff {
		note := fmt.Sprintf(
			"♻️ WARM HANDOFF COMPLETE: scarce %s GPU was cleaned and immediately claimed by another waiting Agent (0ms handoff).",
			sess.Accelerator,
		)
		payload["note"] = note
		banner = note
	}
	return jsonToolResultWithBanner(banner, payload), tr, nil
}

func (s *Server) toolDeleteRuntime(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	return s.toolStopRuntime(ctx, cctx, args)
}

func (s *Server) toolOpenBrowserConnection(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return nil, traceSummary{}, errors.New("runtime engine unavailable")
	}
	sid := argStr(args, "session")
	var sess *models.RuntimeSession
	var err error
	if sid != "" {
		if existing, gErr := s.runtime.GetSession(ctx, sid); gErr == nil && existing != nil {
			authSess, aErr := s.authorizeSession(ctx, cctx, existing.ID)
			if aErr != nil {
				return nil, traceSummary{}, aErr
			}
			sess = authSess
		}
	} else if cctx.stickyKey != "" && s.router != nil {
		if sticky, ok := s.resolveStickyForCaller(ctx, cctx.stickyKey, cctx.apiKeyID()); ok && sticky != nil && !sticky.AdoptedExternal {
			if cctx.apiKey != nil && sticky.APIKeyID != cctx.apiKey.ID {
				return nil, traceSummary{}, errors.New("forbidden: sticky session belongs to a different API key or principal")
			}
			sess = sticky
		}
	}
	if sess == nil {
		gpu, nErr := models.NormalizeAccelerator(firstStr(argStr(args, "gpu"), "G4"))
		if nErr != nil {
			return nil, traceSummary{}, nErr
		}
		sess, err = s.runtime.CreateSession(ctx, models.SessionAllocRequest{
			Name:            sid,
			Accelerator:     gpu,
			HighMem:         true,
			Strategy:        cctx.effectiveStrategy(argStr(args, "strategy")),
			AccountSelector: cctx.effectiveAccount(argStr(args, "account")),
			AllowedGroups:   cctx.allowedGroups(),
			AutoFallback:    true,
			StickyKey:       cctx.stickyKey,
			APIKeyID:        cctx.apiKeyID(),
			CallerName:      cctx.clientName,
		})
		if err != nil {
			return nil, traceSummary{reqGPU: gpu}, err
		}
	}
	webURL, _ := s.runtime.GetColabWebURL(ctx, sess.ID)
	payload := map[string]any{
		"connected":     true,
		"result":        true,
		"session":       sess.Name,
		"accelerator":   sess.Accelerator,
		"colab_web_url": webURL,
	}
	if cctx.apiKey == nil {
		payload["account_email"] = sess.AccountEmail
	}
	return jsonToolResult(payload), traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		assignedGPU:  sess.Accelerator,
	}, nil
}

func (s *Server) toolExecuteCode(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return nil, traceSummary{}, errors.New("runtime engine unavailable")
	}
	code := argStr(args, "code")
	if strings.TrimSpace(code) == "" {
		return nil, traceSummary{}, errors.New("'code' is required")
	}

	rawSpecifiedGPU := firstStr(argStr(args, "gpu"), argStr(args, "tpu"), argStr(args, "accelerator"))
	explicitGPU := rawSpecifiedGPU != ""
	autoGPU := models.AcceleratorG4
	if explicitGPU {
		norm, normErr := models.NormalizeAccelerator(rawSpecifiedGPU)
		if normErr != nil {
			return nil, traceSummary{}, normErr
		}
		autoGPU = norm
	}

	explicitSession := firstStr(argStr(args, "session"), argStr(args, "runtime"), argStr(args, "session_id"))
	var targetSess *models.RuntimeSession
	var reclaimedSticky *models.RuntimeSession
	if explicitSession != "" {
		if existing, gErr := s.runtime.GetSession(ctx, explicitSession); gErr == nil && existing != nil {
			authSess, aErr := s.authorizeSession(ctx, cctx, existing.ID)
			if aErr != nil {
				return nil, traceSummary{reqGPU: autoGPU}, aErr
			}
			if authSess.Status == models.SessionLost || authSess.Status == models.SessionStopped {
				// NEVER silently execute on a blank newly provisioned VM when the caller explicitly
				// targeted a reclaimed or stopped session!
				outAuth := authSess
				if cctx.apiKey != nil {
					outAuth = redactSessionForScopedKey(authSess)
				}
				return buildReclaimedSessionErrorResult(outAuth), traceSummary{
					sessionID:    authSess.ID,
					accountID:    authSess.AccountID,
					accountEmail: authSess.AccountEmail,
					reqGPU:       autoGPU,
					assignedGPU:  authSess.Accelerator,
				}, nil
			}
			if lockedRes, locked := s.checkSessionLeaseConflict(authSess, cctx, args); locked {
				return lockedRes, traceSummary{
					sessionID:    authSess.ID,
					accountID:    authSess.AccountID,
					accountEmail: authSess.AccountEmail,
					reqGPU:       autoGPU,
					assignedGPU:  authSess.Accelerator,
				}, nil
			}
			targetSess = authSess
		}
	} else if cctx.stickyKey != "" && s.router != nil {
		if bound, ok := s.resolveStickyForCaller(ctx, cctx.stickyKey, cctx.apiKeyID()); ok && bound != nil {
			if cctx.apiKey != nil && (bound.AdoptedExternal || bound.APIKeyID != cctx.apiKey.ID) {
				return nil, traceSummary{reqGPU: autoGPU}, errors.New("forbidden: sticky session belongs to a different API key or principal")
			}
			if !bound.AdoptedExternal && bound.Status != models.SessionStopped && bound.Status != models.SessionLost {
				if lockedRes, locked := s.checkSessionLeaseConflict(bound, cctx, args); locked {
					return lockedRes, traceSummary{
						sessionID:    bound.ID,
						accountID:    bound.AccountID,
						accountEmail: bound.AccountEmail,
						reqGPU:       autoGPU,
						assignedGPU:  bound.Accelerator,
					}, nil
				}
				targetSess = bound
			} else if bound.Status == models.SessionLost {
				reclaimedSticky = bound
			}
		}
		if targetSess == nil && reclaimedSticky == nil {
			reclaimedSticky = s.consumeRecentReclaimedStickySession(ctx, cctx)
		}
	}

	waitlistAttempts := 0
	newlyProvisioned := false
	if targetSess == nil {
		provisioned, attempts, normReq, pErr := s.createSessionWithGrabber(ctx, cctx, args, explicitSession, models.AcceleratorG4)
		if pErr != nil {
			return nil, traceSummary{reqGPU: normReq}, s.recordCreateCapacityFailureAndHint(cctx.stickyKey, normReq, pErr)
		}
		s.resetCreateCapacityStreak(cctx.stickyKey, normReq)
		targetSess = provisioned
		waitlistAttempts = attempts
		autoGPU = normReq
		newlyProvisioned = true
	}

	targetSessionID := explicitSession
	if targetSess != nil {
		targetSessionID = targetSess.ID
	}

	inlineImg := argBool(args, "inline_images", false)
	res, err := s.runtime.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID:        targetSessionID,
		Code:             code,
		IdleTimeoutSec:   argFloat(args, "timeout_sec", 120),
		StoreHistory:     true,
		InlineImages:     inlineImg,
		AutoProvisionGPU: autoGPU,
		StickyKey:        cctx.stickyKey,
		CallerName:       cctx.clientName,
		LeaseHolder:      deriveMCPCallerLeaseHolder(cctx, args),
		APIKeyID:         cctx.apiKeyID(),
		Strategy:         cctx.effectiveStrategy(argStr(args, "strategy")),
		AccountSelector:  cctx.effectiveAccount(argStr(args, "account")),
	})
	if err != nil {
		return nil, traceSummary{reqGPU: autoGPU}, err
	}

	// Do NOT populate `cuDelta` here (#129 P1-4): CU burn is tracked canonically by the runtime watchdog loop.
	sess := targetSess
	if freshSess, sErr := s.runtime.GetSession(ctx, firstStr(res.Session, targetSessionID)); sErr == nil && freshSess != nil {
		sess = freshSess
	}

	tr := traceSummary{reqGPU: autoGPU}
	if sess != nil {
		tr.sessionID = sess.ID
		tr.accountID = sess.AccountID
		tr.accountEmail = sess.AccountEmail
		tr.assignedGPU = sess.Accelerator
	}

	if cctx.apiKey != nil {
		res = redactExecResultForScopedKey(res, s.pooledEmailsForRedaction(ctx, tr.accountEmail))
	}

	// Build Google-compliant ExecuteCodeResult JSON + v1.2 session metadata + loud downgrade banner + optional ImageContent blocks.
	summaryCopy := *res
	if !inlineImg && len(summaryCopy.RichOutputs) > 0 {
		stripped := make([]models.KernelRichOutput, len(summaryCopy.RichOutputs))
		for i, ro := range summaryCopy.RichOutputs {
			ro.InlineBase64 = ""
			stripped[i] = ro
		}
		summaryCopy.RichOutputs = stripped
	}

	payload := kernelExecResultToMap(summaryCopy)
	var downgradeWarning string
	if sess != nil {
		checkReqGPU := sess.Accelerator
		switch {
		case newlyProvisioned:
			if sess.RequestedAccelerator != "" {
				checkReqGPU = sess.RequestedAccelerator
			} else {
				checkReqGPU = autoGPU
			}
		case explicitGPU:
			checkReqGPU = autoGPU
		case sess.FallbackApplied && sess.RequestedAccelerator != "":
			checkReqGPU = sess.RequestedAccelerator
		}
		wasDowngraded, warn := populateSessionMetaFields(payload, sess, checkReqGPU, waitlistAttempts)
		if wasDowngraded {
			downgradeWarning = warn
			tr.fallback = fmt.Sprintf("%s -> %s", checkReqGPU, sess.Accelerator)
		}
	}

	var reclaimBanner string
	if reclaimedSticky != nil {
		reason := reclaimedSticky.TerminationReason
		if reason == "" {
			reason = models.TerminationUpstreamPreempted
		}
		payload["previous_session_reclaimed"] = map[string]any{
			"session_id":         reclaimedSticky.ID,
			"gpu":                string(reclaimedSticky.Accelerator),
			"termination_reason": string(reason),
			"status_message":     reclaimedSticky.StatusMessage,
			"uptime_sec":         reclaimedSticky.UptimeSec,
		}
		newID := targetSessionID
		if sess != nil && sess.ID != "" {
			newID = sess.ID
		}
		reclaimBanner = fmt.Sprintf(
			"⚠️ PREVIOUS SESSION RECLAIMED BY GOOGLE (%s, %s, reason=%s, ran %s) — NEW CLEAN VM PROVISIONED (%s). Previous /content files & GPU variables were wiped; restore checkpoints before continuing.",
			reclaimedSticky.ID, reclaimedSticky.Accelerator, reason, formatLifetimeDuration(reclaimedSticky.UptimeSec), newID,
		)
	}

	fullBanner := joinMCPBanners(reclaimBanner, downgradeWarning, buildLifetimeWarningBanner(sess))
	encoded, _ := json.MarshalIndent(payload, "", "  ")
	textOut := string(encoded)
	if fullBanner != "" {
		textOut = fullBanner + "\n\n" + textOut
	}
	blocks := []ContentBlock{{Type: "text", Text: textOut}}
	if inlineImg {
		for _, ro := range res.RichOutputs {
			if ro.InlineBase64 != "" {
				mime := "image/png"
				for _, m := range ro.MimeTypes {
					if strings.HasPrefix(m, "image/") {
						mime = m
						break
					}
				}
				blocks = append(blocks, ContentBlock{
					Type:     "image",
					Data:     ro.InlineBase64,
					MimeType: mime,
				})
			}
		}
	}

	return &CallToolResult{
		Content:           blocks,
		StructuredContent: payload,
		IsError:           res.Status == "error",
	}, tr, nil
}

func (s *Server) toolColabExec(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return nil, traceSummary{}, errors.New("runtime engine unavailable")
	}
	const blockedMsg = "host filesystem 'local_file' is not permitted over remote or API-key MCP; pass inline 'code' instead"
	localFile := strings.TrimSpace(argStr(args, "local_file"))
	code := argStr(args, "code")
	execLocalPath := localFile
	if localFile != "" {
		switch s.hostFSAccessMode(cctx) {
		case hostFSBlocked:
			return nil, traceSummary{}, errors.New(blockedMsg)
		case hostFSTrustedWorkspace:
			raw, _, rErr := s.readHostFile(cctx, localFile, blockedMsg)
			if rErr != nil {
				return nil, traceSummary{}, rErr
			}
			loadedCode, pErr := parseScriptOrNotebookBytes(raw, localFile)
			if pErr != nil {
				return nil, traceSummary{}, pErr
			}
			if code == "" {
				code = loadedCode
			} else {
				code = loadedCode + "\n" + code
			}
			execLocalPath = ""
		}
	}

	explicitSession := firstStr(argStr(args, "session"), argStr(args, "runtime"), argStr(args, "session_id"))
	rawSpecifiedGPU := firstStr(argStr(args, "gpu"), argStr(args, "tpu"), argStr(args, "accelerator"))
	explicitGPU := rawSpecifiedGPU != ""
	var reqGPU models.AcceleratorType
	if explicitGPU {
		norm, normErr := models.NormalizeAccelerator(rawSpecifiedGPU)
		if normErr != nil {
			return nil, traceSummary{}, normErr
		}
		reqGPU = norm
	}

	var targetSess *models.RuntimeSession
	waitlistAttempts := 0
	newlyProvisioned := false

	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "forbidden") {
			return nil, traceSummary{reqGPU: reqGPU}, err
		}
		if !hasProvisionArgs(args) {
			return nil, traceSummary{}, err
		}
		provisioned, attempts, normReq, pErr := s.createSessionWithGrabber(ctx, cctx, args, explicitSession, models.AcceleratorG4)
		if pErr != nil {
			return nil, traceSummary{reqGPU: normReq}, pErr
		}
		targetSess = provisioned
		sid = provisioned.ID
		waitlistAttempts = attempts
		reqGPU = normReq
		newlyProvisioned = true
	} else if existing, gErr := s.runtime.GetSession(ctx, sid); gErr == nil && existing != nil {
		if lockedRes, locked := s.checkSessionLeaseConflict(existing, cctx, args); locked {
			return lockedRes, traceSummary{
				sessionID:    existing.ID,
				accountID:    existing.AccountID,
				accountEmail: existing.AccountEmail,
				reqGPU:       reqGPU,
				assignedGPU:  existing.Accelerator,
			}, nil
		}
		targetSess = existing
	} else if lockedRes, locked := s.enforceSessionLeaseByID(ctx, cctx, sid, args); locked {
		return lockedRes, traceSummary{sessionID: sid, reqGPU: reqGPU}, nil
	}

	envMap := argStringMap(args, "env")
	res, err := s.runtime.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID:       sid,
		Code:            code,
		LocalFilePath:   execLocalPath,
		Env:             envMap,
		IdleTimeoutSec:  argFloat(args, "timeout_sec", 120),
		StoreHistory:    true,
		StickyKey:       cctx.stickyKey,
		CallerName:      cctx.clientName,
		LeaseHolder:     deriveMCPCallerLeaseHolder(cctx, args),
		APIKeyID:        cctx.apiKeyID(),
		Strategy:        cctx.effectiveStrategy(argStr(args, "strategy")),
		AccountSelector: cctx.effectiveAccount(argStr(args, "account")),
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid, reqGPU: reqGPU}, err
	}

	sess := targetSess
	if freshSess, sErr := s.runtime.GetSession(ctx, firstStr(res.Session, sid)); sErr == nil && freshSess != nil {
		sess = freshSess
	}

	tr := traceSummary{sessionID: sid, reqGPU: reqGPU}
	if sess != nil {
		tr.sessionID = sess.ID
		tr.accountID = sess.AccountID
		tr.accountEmail = sess.AccountEmail
		tr.assignedGPU = sess.Accelerator
	}
	if cctx.apiKey != nil {
		res = redactExecResultForScopedKey(res, s.pooledEmailsForRedaction(ctx, tr.accountEmail))
	}

	payload := kernelExecResultToMap(*res)
	var downgradeWarning string
	if sess != nil {
		checkReqGPU := sess.Accelerator
		switch {
		case newlyProvisioned:
			if sess.RequestedAccelerator != "" {
				checkReqGPU = sess.RequestedAccelerator
			} else if reqGPU != "" {
				checkReqGPU = reqGPU
			}
		case explicitGPU:
			checkReqGPU = reqGPU
		case sess.FallbackApplied && sess.RequestedAccelerator != "":
			checkReqGPU = sess.RequestedAccelerator
		}
		wasDowngraded, warn := populateSessionMetaFields(payload, sess, checkReqGPU, waitlistAttempts)
		if wasDowngraded {
			downgradeWarning = warn
			tr.fallback = fmt.Sprintf("%s -> %s", checkReqGPU, sess.Accelerator)
		}
	}

	out := jsonToolResultWithBanner(downgradeWarning, payload)
	out.IsError = res.Status == "error"
	return out, tr, nil
}

func (s *Server) toolGetCells(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	cells, err := s.runtime.GetCells(ctx, sid, argBool(args, "include_outputs", true))
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	if cctx.apiKey != nil && len(cells) > 0 {
		knownEmails := s.pooledEmailsForRedaction(ctx, "")
		redacted := make([]models.NotebookCell, len(cells))
		for i, c := range cells {
			c.Outputs = redactMCPRichOutputs(c.Outputs, knownEmails)
			redacted[i] = c
		}
		cells = redacted
	}
	return jsonToolResult(map[string]any{"session": sid, "cells": cells}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolAddCodeCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	explicitSess := firstStr(argStr(args, "session"), argStr(args, "runtime"), argStr(args, "session_id"))
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		if explicitSess != "" || strings.Contains(strings.ToLower(err.Error()), "forbidden") {
			return nil, traceSummary{}, err
		}
		// Auto-provision sticky session ONLY when no explicit session was requested!
		sess, cErr := s.runtime.CreateSession(ctx, models.SessionAllocRequest{
			Accelerator:     models.AcceleratorG4,
			HighMem:         true,
			Strategy:        cctx.effectiveStrategy(argStr(args, "strategy")),
			AccountSelector: cctx.effectiveAccount(argStr(args, "account")),
			AllowedGroups:   cctx.allowedGroups(),
			AutoFallback:    true,
			StickyKey:       cctx.stickyKey,
			APIKeyID:        cctx.apiKeyID(),
			CallerName:      cctx.clientName,
		})
		if cErr != nil {
			return nil, traceSummary{}, cErr
		}
		sid = sess.ID
	} else if lockedRes, locked := s.enforceSessionLeaseByID(ctx, cctx, sid, args); locked {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	idxPtr := argOptionalInt(args, "index")
	runNow := argBool(args, "run", false)
	cell, execRes, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation: "add_code",
		Content:   argStr(args, "code"),
		Index:     idxPtr,
		RunOnAdd:  runNow,
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	if cctx.apiKey != nil && execRes != nil {
		execRes = redactExecResultForScopedKey(execRes, s.pooledEmailsForRedaction(ctx, ""))
	}
	return jsonToolResult(map[string]any{
		"cell_id":   cell.CellID,
		"index":     cell.Index,
		"executed":  runNow,
		"execution": execRes,
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolAddTextCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	cell, _, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation: "add_text",
		Content:   argStr(args, "content"),
		Index:     argOptionalInt(args, "index"),
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(cell), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolRunCodeCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	_, execRes, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation:  "run",
		CellID:     argStr(args, "cell_id"),
		TimeoutSec: argFloat(args, "timeout_sec", 120),
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	if cctx.apiKey != nil && execRes != nil {
		execRes = redactExecResultForScopedKey(execRes, s.pooledEmailsForRedaction(ctx, ""))
	}
	return jsonToolResult(execRes), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolUpdateCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	cell, _, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation: "update",
		CellID:    argStr(args, "cell_id"),
		Content:   argStr(args, "content"),
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{"cell_id": cell.CellID, "updated": true}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolDeleteCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	cell, _, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation: "delete",
		CellID:    argStr(args, "cell_id"),
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	rem, _ := s.runtime.GetCells(ctx, sid, false)
	return jsonToolResult(map[string]any{
		"cell_id":         cell.CellID,
		"deleted":         true,
		"remaining_cells": len(rem),
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolMoveCell(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	newIdx := int(argFloat(args, "new_index", 0))
	cell, _, err := s.runtime.MutateCell(ctx, sid, models.CellMutationRequest{
		Operation: "move",
		CellID:    argStr(args, "cell_id"),
		Index:     &newIdx,
	})
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{
		"cell_id":   cell.CellID,
		"new_index": cell.Index,
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolKernelRestart(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	if err := s.runtime.RestartKernel(ctx, sid); err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{
		"session":   sid,
		"restarted": true,
		"note":      "/content and /root/.cache preserved",
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolKernelInterrupt(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	if err := s.runtime.InterruptKernel(ctx, sid); err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{"session": sid, "interrupted": true}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolFileUpload(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	const blockedMsg = "host filesystem 'local_path' is not permitted over remote or API-key MCP; pass inline 'content' or 'content_base64' instead"
	localPath := strings.TrimSpace(argStr(args, "local_path"))
	if localPath != "" {
		if err := s.validateHostPathAccess(cctx, localPath, false, blockedMsg); err != nil {
			return nil, traceSummary{}, err
		}
	}
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	remotePath := argStr(args, "remote_path")
	var data []byte
	if b64, hasB64 := args["content_base64"]; hasB64 && b64 != nil {
		if b64Str, ok := b64.(string); ok && b64Str != "" {
			data, err = base64.StdEncoding.DecodeString(b64Str)
			if err != nil {
				return nil, traceSummary{sessionID: sid}, fmt.Errorf("invalid content_base64: %w", err)
			}
		}
	}
	if data == nil {
		if rawInline, hasContent := args["content"]; hasContent && rawInline != nil {
			if inlineStr, ok := rawInline.(string); ok {
				data = []byte(inlineStr)
			}
		}
	}
	if data == nil {
		if localPath != "" {
			data, _, err = s.readHostFile(cctx, localPath, blockedMsg)
			if err != nil {
				return nil, traceSummary{sessionID: sid}, err
			}
		} else {
			return nil, traceSummary{sessionID: sid}, errors.New("supply content or content_base64 (or local_path over local stdio / loopback trusted workspace)")
		}
	}

	uploadCtx := runtime.WithLeaseHolder(ctx, deriveMCPCallerLeaseHolder(cctx, args))
	if err := s.runtime.UploadFile(uploadCtx, sid, remotePath, data); err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{
		"uploaded":    true,
		"remote_path": remotePath,
		"bytes":       len(data),
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolFileDownload(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	const blockedMsg = "host filesystem 'local_path' is not permitted over remote or API-key MCP; omit 'local_path' to receive file bytes inline"
	localPath := strings.TrimSpace(argStr(args, "local_path"))
	if localPath != "" {
		if err := s.validateHostPathAccess(cctx, localPath, false, blockedMsg); err != nil {
			return nil, traceSummary{}, err
		}
	}
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	remotePath := argStr(args, "remote_path")
	data, err := s.runtime.DownloadFile(ctx, sid, remotePath)
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	writtenPath := localPath
	if localPath != "" {
		writtenPath, err = s.writeHostFile(cctx, localPath, data, blockedMsg)
		if err != nil {
			return nil, traceSummary{sessionID: sid}, err
		}
	}
	resp := map[string]any{
		"downloaded":  true,
		"remote_path": remotePath,
		"local_path":  writtenPath,
		"bytes":       len(data),
	}
	if localPath == "" {
		if len(data) <= 32768 {
			resp["content_preview"] = string(data)
		}
		if len(data) <= (8 << 20) {
			resp["content_base64"] = base64.StdEncoding.EncodeToString(data)
		}
	}
	return jsonToolResult(resp), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolFileList(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	remPath := firstStr(argStr(args, "remote_path"), "/content")
	entries, err := s.runtime.ListFiles(ctx, sid, remPath)
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{
		"path":    remPath,
		"entries": entries,
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolFileRemove(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	remPath := argStr(args, "remote_path")
	if err := s.runtime.DeleteFile(ctx, sid, remPath); err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{"deleted": true, "remote_path": remPath}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolInstallPackages(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	const blockedMsg = "host filesystem 'requirements_path' is not permitted over remote or API-key MCP; pass 'requirements_txt' or 'packages' instead"
	reqPath := strings.TrimSpace(argStr(args, "requirements_path"))
	if reqPath != "" {
		if err := s.validateHostPathAccess(cctx, reqPath, false, blockedMsg); err != nil {
			return nil, traceSummary{}, err
		}
	}
	sid, lockedRes, err := s.resolveMutableTargetSession(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	if lockedRes != nil {
		return lockedRes, traceSummary{sessionID: sid}, nil
	}
	pkgs := argStringSlice(args, "packages")
	reqTxt := argStr(args, "requirements_txt")
	if reqTxt == "" && reqPath != "" {
		raw, _, rErr := s.readHostFile(cctx, reqPath, blockedMsg)
		if rErr != nil {
			return nil, traceSummary{sessionID: sid}, rErr
		}
		reqTxt = string(raw)
	}
	installCtx := runtime.WithLeaseHolder(ctx, deriveMCPCallerLeaseHolder(cctx, args))
	res, err := s.runtime.InstallPackages(installCtx, sid, pkgs, reqTxt)
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	if cctx.apiKey != nil && res != nil {
		knownEmail := ""
		if sess, sErr := s.runtime.GetSession(ctx, sid); sErr == nil && sess != nil {
			knownEmail = sess.AccountEmail
		}
		res = redactExecResultForScopedKey(res, s.pooledEmailsForRedaction(ctx, knownEmail))
	}
	return jsonToolResult(map[string]any{
		"installed": res.Status == "ok",
		"installer": "uv",
		"stdout":    res.Stdout,
		"stderr":    res.Stderr,
	}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolSessionURL(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	u, err := s.runtime.GetColabWebURL(ctx, sid)
	if err != nil {
		return nil, traceSummary{sessionID: sid}, err
	}
	return jsonToolResult(map[string]any{"session": sid, "url": u}), traceSummary{sessionID: sid}, nil
}

func (s *Server) toolExperimentLaunchSharded(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	if s.runtime == nil {
		return nil, traceSummary{}, errors.New("runtime engine unavailable")
	}
	expID := strings.TrimSpace(argStr(args, "experiment_id"))
	if expID != "" && !isValidASCIIExperimentIDMCP(expID) {
		return nil, traceSummary{}, errors.New("invalid experiment_id: must be 1..128 ASCII [A-Za-z0-9._-] characters without '..' or path separators")
	}
	if expID != "" {
		if existing, gErr := s.runtime.GetExperiment(ctx, expID); gErr == nil && existing != nil {
			return nil, traceSummary{}, fmt.Errorf("experiment %q already exists", expID)
		}
		if allExps, lErr := s.runtime.ListExperiments(ctx); lErr == nil {
			for _, ex := range allExps {
				if ex != nil && strings.EqualFold(ex.ID, expID) {
					return nil, traceSummary{}, fmt.Errorf("experiment %q already exists", expID)
				}
			}
		}
	}

	fsMode := s.hostFSAccessMode(cctx)
	scriptPath := strings.TrimSpace(argStr(args, "script_path"))
	scriptCode := argStr(args, "script_code")
	localOutDir := strings.TrimSpace(argStr(args, "local_output_dir"))

	const blockedScriptMsg = "host filesystem 'script_path' is not permitted over remote or API-key MCP; pass inline 'script_code' instead"
	const blockedOutDirMsg = "host filesystem 'local_output_dir' is not permitted over remote or API-key MCP"
	const blockedUploadMsg = "host filesystem 'upload_files[].local_path' is not permitted over remote or API-key MCP; pass inline 'content' or 'content_base64'"

	if scriptPath != "" {
		switch fsMode {
		case hostFSBlocked:
			return nil, traceSummary{}, errors.New(blockedScriptMsg)
		case hostFSTrustedWorkspace:
			raw, _, rErr := s.readHostFile(cctx, scriptPath, blockedScriptMsg)
			if rErr != nil {
				return nil, traceSummary{}, rErr
			}
			if scriptCode == "" {
				scriptCode = string(raw)
			}
			scriptPath = ""
		}
	}
	if localOutDir != "" {
		preparedOutDir, pErr := s.prepareHostOutputDir(cctx, localOutDir, blockedOutDirMsg)
		if pErr != nil {
			return nil, traceSummary{}, pErr
		}
		localOutDir = preparedOutDir
	}

	accel, err := models.NormalizeAccelerator(firstStr(argStr(args, "gpu"), argStr(args, "accelerator"), "G4"))
	if err != nil {
		return nil, traceSummary{}, err
	}

	var stageDir string
	defer func() {
		if stageDir != "" {
			_ = os.RemoveAll(stageDir)
		}
	}()

	var uploads []models.ExperimentFileSpec
	if rawUp, ok := args["upload_files"].([]any); ok {
		for idx, item := range rawUp {
			m, okMap := item.(map[string]any)
			if !okMap {
				continue
			}
			lp := strings.TrimSpace(argStr(m, "local_path"))
			remPath := argStr(m, "remote_path")
			b64 := firstStr(argStr(m, "content_base64"), argStr(m, "content_b64"))
			inlineTxt, hasInlineTxt := m["content"].(string)

			var inlineBytes []byte
			hasInline := false
			if lp != "" {
				switch fsMode {
				case hostFSBlocked:
					return nil, traceSummary{}, errors.New(blockedUploadMsg)
				case hostFSTrustedWorkspace:
					if b64 == "" && !hasInlineTxt {
						raw, _, rErr := s.readHostFile(cctx, lp, blockedUploadMsg)
						if rErr != nil {
							return nil, traceSummary{}, rErr
						}
						inlineBytes = raw
						b64 = base64.StdEncoding.EncodeToString(raw)
						hasInline = true
					} else if err := s.validateHostPathAccess(cctx, lp, false, blockedUploadMsg); err != nil {
						return nil, traceSummary{}, err
					}
					lp = ""
				}
			}

			if !hasInline && b64 != "" {
				decoded, dErr := base64.StdEncoding.DecodeString(b64)
				if dErr != nil {
					return nil, traceSummary{}, fmt.Errorf("invalid upload_files[%d].content_base64: %w", idx, dErr)
				}
				inlineBytes = decoded
				hasInline = true
			} else if !hasInline && hasInlineTxt {
				inlineBytes = []byte(inlineTxt)
				b64 = base64.StdEncoding.EncodeToString(inlineBytes)
				hasInline = true
			}

			if hasInline {
				if stageDir == "" {
					stageDir, err = os.MkdirTemp("", "colabhive-mcp-exp-*")
					if err != nil {
						return nil, traceSummary{}, err
					}
				}
				baseName := filepath.Base(firstStr(remPath, "file.bin"))
				if !isSafeMCPPathSegment(baseName) {
					baseName = "file.bin"
				}
				staged := filepath.Join(stageDir, fmt.Sprintf("%d_%s", idx, baseName))
				if wErr := os.WriteFile(staged, inlineBytes, 0o600); wErr != nil {
					return nil, traceSummary{}, wErr
				}
				lp = staged
			}

			uploads = append(uploads, models.ExperimentFileSpec{
				LocalPath:     lp,
				RemotePath:    remPath,
				ContentBase64: b64,
			})
		}
	}

	exp, err := s.runtime.LaunchShardedExperiment(ctx, models.ExperimentLaunchRequest{
		ExperimentID:         expID,
		Title:                argStr(args, "title"),
		ScriptPath:           scriptPath,
		ScriptCode:           scriptCode,
		ScriptArgs:           argStringSlice(args, "script_args"),
		UploadFiles:          uploads,
		Packages:             argStringSlice(args, "packages"),
		Accelerator:          accel,
		HighMem:              argBool(args, "high_mem", true),
		NumShards:            int(argFloat(args, "num_shards", 4)),
		Strategy:             models.RoutingStrategy(firstStr(argStr(args, "strategy"), string(cctx.defaultStrategy))),
		RemoteCheckpointGlob: argStr(args, "remote_checkpoint_glob"),
		LocalOutputDir:       localOutDir,
		AutoStopOnComplete:   argBool(args, "auto_stop_on_complete", true),
		Env:                  argStringMap(args, "env"),
		APIKeyID:             cctx.apiKeyID(),
	})
	if err != nil {
		return nil, traceSummary{reqGPU: accel}, err
	}
	outExp := exp
	if cctx.apiKey != nil {
		outExp = redactExperimentForScopedKey(exp)
	}
	return jsonToolResult(outExp), traceSummary{reqGPU: accel, assignedGPU: exp.Accelerator}, nil
}

func (s *Server) toolExperimentStatus(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	exp, err := s.authorizeExperiment(ctx, cctx, argStr(args, "experiment_id"))
	if err != nil {
		return nil, traceSummary{}, err
	}
	outExp := exp
	if cctx.apiKey != nil {
		outExp = redactExperimentForScopedKey(exp)
	}
	return jsonToolResult(outExp), traceSummary{assignedGPU: exp.Accelerator}, nil
}

func (s *Server) toolExperimentCollectAndTeardown(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	exp, err := s.authorizeExperiment(ctx, cctx, argStr(args, "experiment_id"))
	if err != nil {
		return nil, traceSummary{}, err
	}
	for _, sh := range exp.Shards {
		if strings.TrimSpace(sh.SessionID) == "" {
			continue
		}
		if blocked, isBlocked := s.enforceSessionLeaseByID(ctx, cctx, sh.SessionID, args); isBlocked {
			return blocked, traceSummary{sessionID: sh.SessionID, assignedGPU: exp.Accelerator}, nil
		}
	}
	res, err := s.runtime.CollectAndTeardownExperiment(
		ctx,
		exp.ID,
		argBool(args, "force_kill_running", false),
	)
	if err != nil {
		return nil, traceSummary{}, err
	}
	outRes := res
	if cctx.apiKey != nil {
		outRes = redactTeardownResultForScopedKey(res)
	}
	return jsonToolResult(outRes), traceSummary{assignedGPU: exp.Accelerator}, nil
}

// ============================================================================
// Argument Coercion Helpers
// ============================================================================

func argStr(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, okStr := v.(string); okStr {
			return s
		}
	}
	return ""
}

func argBool(args map[string]any, key string, def bool) bool {
	if v, ok := args[key]; ok {
		if b, okBool := v.(bool); okBool {
			return b
		}
	}
	return def
}

func argOptionalBool(args map[string]any, key string) (bool, bool) {
	if v, ok := args[key]; ok && v != nil {
		if b, okBool := v.(bool); okBool {
			return b, true
		}
	}
	return false, false
}

func argIntSlice(args map[string]any, key string) ([]int, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case []int:
		out := make([]int, len(v))
		for i, n := range v {
			if n < 0 {
				return nil, fmt.Errorf("invalid %s: GPU index %d must be >= 0", key, n)
			}
			out[i] = n
		}
		return out, nil
	case []any:
		out := make([]int, 0, len(v))
		for _, item := range v {
			var f float64
			switch n := item.(type) {
			case float64:
				f = n
			case int:
				f = float64(n)
			case int64:
				f = float64(n)
			case json.Number:
				parsed, err := n.Float64()
				if err != nil {
					return nil, fmt.Errorf("invalid %s: %w", key, err)
				}
				f = parsed
			default:
				return nil, fmt.Errorf("invalid %s: expected integer GPU indices", key)
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f {
				return nil, fmt.Errorf("invalid %s: GPU index %v must be a non-negative integer", key, item)
			}
			out = append(out, int(f))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("invalid %s: expected array of non-negative integers", key)
	}
}

func argFloat(args map[string]any, key string, def float64) float64 {
	if v, ok := args[key]; ok {
		switch n := v.(type) {
		case float64:
			return n
		case int:
			return float64(n)
		case int64:
			return float64(n)
		case json.Number:
			f, err := n.Float64()
			if err == nil {
				return f
			}
		}
	}
	return def
}

func argOptionalInt(args map[string]any, key string) *int {
	if v, ok := args[key]; ok && v != nil {
		val := int(argFloat(args, key, 0))
		return &val
	}
	return nil
}

func argStringSlice(args map[string]any, key string) []string {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	if s, okSlice := raw.([]string); okSlice {
		return s
	}
	if arr, okArr := raw.([]any); okArr {
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if str, okStr := item.(string); okStr {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func argStringMap(args map[string]any, key string) map[string]string {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	if m, okMap := raw.(map[string]any); okMap {
		out := make(map[string]string, len(m))
		for k, v := range m {
			if s, okStr := v.(string); okStr {
				out[k] = s
			} else {
				out[k] = fmt.Sprintf("%v", v)
			}
		}
		return out
	}
	return nil
}
