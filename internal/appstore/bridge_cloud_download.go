package appstore

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/colabhive/colabhive/internal/models"
)

// CuratedComfyCloudPreset describes a verified, 1-click hot 2026 ComfyUI model bundle
// installable directly inside ComfyUI via the instance-scoped local bridge.
type CuratedComfyCloudPreset struct {
	ID          string                              `json:"id"`
	Title       string                              `json:"title"`
	TitleZh     string                              `json:"title_zh"`
	BadgeZh     string                              `json:"badge_zh"`
	SummaryZh   string                              `json:"summary_zh"`
	MinVRAMGB   int                                 `json:"min_vram_gb"`
	EstGB       float64                             `json:"est_gb"`
	Items       []models.ComfyModelInstallInputItem `json:"items"`
}

// CuratedComfyCloudPresets returns verified 2026 top open-weight ComfyUI bundles
// backed exclusively by real Hugging Face `Comfy-Org/*` repositories.
func CuratedComfyCloudPresets() []CuratedComfyCloudPreset {
	return []CuratedComfyCloudPreset{
		{
			ID:        "minimax-h3-int8",
			Title:     "MiniMax H3 Omni Video+Audio (INT8 ConvRot + 8-Step Turbo)",
			TitleZh:   "MiniMax H3 音视频同出旗舰（INT8 ConvRot 无损量化 + 8步 Turbo）",
			BadgeZh:   "2026 视频王 · 5件套",
			SummaryZh: "Comfy-Org 官方 MiniMax H3 完整 5 件套（扩散主模型 + Qwen3-VL 32B 编码器 + 视频/音频双 VAE + 8步加速 LoRA），建议 80GB A100 / 96GB G4 / H100。",
			MinVRAMGB: 40,
			EstGB:     39.14,
			Items: []models.ComfyModelInstallInputItem{
				{
					Filename: "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
					Category: "diffusion_models",
					URL:      "https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/diffusion_models/minimax_h3_fl2va_pruned_int8_convrot.safetensors",
				},
				{
					Filename: "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors",
					Category: "text_encoders",
					URL:      "https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/text_encoders/qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors",
				},
				{
					Filename: "minimax_h3_video_vae_int8_convrot.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/vae/minimax_h3_video_vae_int8_convrot.safetensors",
				},
				{
					Filename: "minimax_h3_audio_vae_fp32.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/vae/minimax_h3_audio_vae_fp32.safetensors",
				},
				{
					Filename: "minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors",
					Category: "loras",
					URL:      "https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/loras/minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors",
				},
			},
		},
		{
			ID:        "flux2-dev-fp8",
			Title:     "FLUX.2 Dev FP8 (Studio Photoreal Text-to-Image)",
			TitleZh:   "FLUX.2 Dev FP8 写实生图旗舰（完整 3 件套）",
			BadgeZh:   "写实生图 · 3件套",
			SummaryZh: "Comfy-Org 官方 FLUX.2 Dev FP8 主模型 + Mistral 3 Small 编码器 + FLUX.2 VAE，适合 24GB L4 / A100 / 96GB G4。",
			MinVRAMGB: 24,
			EstGB:     30.8,
			Items: []models.ComfyModelInstallInputItem{
				{
					Filename: "flux2_dev_fp8mixed.safetensors",
					Category: "diffusion_models",
					URL:      "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/diffusion_models/flux2_dev_fp8mixed.safetensors",
				},
				{
					Filename: "mistral_3_small_flux2_fp8.safetensors",
					Category: "text_encoders",
					URL:      "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/text_encoders/mistral_3_small_flux2_fp8.safetensors",
				},
				{
					Filename: "flux2-vae.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/vae/flux2-vae.safetensors",
				},
			},
		},
		{
			ID:        "qwen-image-fp8",
			Title:     "Qwen-Image FP8 (Best CN/EN Typography)",
			TitleZh:   "Qwen-Image FP8 中英文字排版王者（完整 3 件套）",
			BadgeZh:   "中文海报 · 3件套",
			SummaryZh: "原生中文文字渲染最稳的开源生图方案（主模型 + Qwen2.5-VL 7B 编码器 + VAE），建议 16GB–24GB 显存。",
			MinVRAMGB: 16,
			EstGB:     27.4,
			Items: []models.ComfyModelInstallInputItem{
				{
					Filename: "qwen_image_2512_fp8_e4m3fn.safetensors",
					Category: "diffusion_models",
					URL:      "https://huggingface.co/Comfy-Org/Qwen-Image/resolve/main/split_files/diffusion_models/qwen_image_2512_fp8_e4m3fn.safetensors",
				},
				{
					Filename: "qwen_2.5_vl_7b_fp8_scaled.safetensors",
					Category: "text_encoders",
					URL:      "https://huggingface.co/Comfy-Org/Qwen-Image/resolve/main/split_files/text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors",
				},
				{
					Filename: "qwen_image_vae.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/Qwen-Image/resolve/main/split_files/vae/qwen_image_vae.safetensors",
				},
			},
		},
		{
			ID:        "z-image-turbo",
			Title:     "Z-Image Turbo BF16 (Fast Free-T4 Ready)",
			TitleZh:   "Z-Image Turbo BF16 极速生图（免费卡可跑 · 3 件套）",
			BadgeZh:   "免费卡秒出 · 3件套",
			SummaryZh: "轻量高口碑 2026 极速生图三件套，16GB 免费 T4 / 24GB L4 即可流畅出图。",
			MinVRAMGB: 12,
			EstGB:     11.2,
			Items: []models.ComfyModelInstallInputItem{
				{
					Filename: "z_image_turbo_bf16.safetensors",
					Category: "diffusion_models",
					URL:      "https://huggingface.co/Comfy-Org/z_image_turbo/resolve/main/split_files/diffusion_models/z_image_turbo_bf16.safetensors",
				},
				{
					Filename: "qwen_3_4b.safetensors",
					Category: "text_encoders",
					URL:      "https://huggingface.co/Comfy-Org/z_image_turbo/resolve/main/split_files/text_encoders/qwen_3_4b.safetensors",
				},
				{
					Filename: "ae.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/z_image_turbo/resolve/main/split_files/vae/ae.safetensors",
				},
			},
		},
	}
}

func isSameBridgeOrigin(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return false
	}
	return strings.EqualFold(origin, "http://"+host) || strings.EqualFold(origin, "https://"+host)
}

func writeBridgeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// serveBridgeCloudDownload handles strictly instance-scoped in-ComfyUI direct cloud model downloads
// on `/_colabhive/cloud-download/*` over the instance's own isolated loopback bridge (`127.0.0.1:8188`).
//
// Security boundaries:
//   - Zero ColabHive admin tokens or global control-plane credentials are exposed to ComfyUI.
//   - Same-origin check blocks cross-site browser triggers (`403 Forbidden`).
//   - Every operation is locked server-side to `mi.inst.ID` (cannot inspect or touch other instances/GPUs).
//   - Only allowlisted HTTPS model registries and allowlisted ComfyUI `models/{category}` dirs are accepted.
func (m *Manager) serveBridgeCloudDownload(
	w http.ResponseWriter,
	r *http.Request,
	mi *managedInstance,
	escapedPath string,
) {
	if !isSameBridgeOrigin(r) {
		writeBridgeJSONError(w, http.StatusForbidden, "cross-origin cloud-download requests are forbidden")
		return
	}

	m.mu.RLock()
	instSnap := cloneAppInstance(mi.inst)
	m.mu.RUnlock()

	if instSnap == nil || instSnap.TemplateID != "comfyui" {
		writeBridgeJSONError(w, http.StatusNotFound, "cloud-download bridge is only available for ComfyUI instances")
		return
	}
	if instSnap.State != models.AppStateRunning {
		writeBridgeJSONError(w, http.StatusConflict, "ComfyUI instance is not running")
		return
	}

	sub := strings.TrimPrefix(escapedPath, "/_colabhive/cloud-download")
	sub = strings.TrimRight(sub, "/")

	switch {
	case sub == "/presets" && r.Method == http.MethodGet:
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"instance_id":  instSnap.ID,
			"assigned_gpu": instSnap.AssignedGPU,
			"vram_gb":      AcceleratorVRAMGB(instSnap.AssignedGPU),
			"presets":      CuratedComfyCloudPresets(),
		})
		return

	case sub == "/preflight" && r.Method == http.MethodPost:
		var body struct {
			WorkflowName string                              `json:"workflow_name"`
			Items        []models.ComfyModelInstallInputItem `json:"items"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
			writeBridgeJSONError(w, http.StatusBadRequest, "invalid preflight JSON: "+err.Error())
			return
		}
		op, _, err := m.CreateOperation(r.Context(), models.CreateOperationRequest{
			Kind: models.OperationKindComfyModelInstall,
			ComfyModel: &models.ComfyModelInstallRequest{
				InstanceID:   instSnap.ID, // Strictly forced to this bridge's own instance!
				WorkflowName: body.WorkflowName,
				Items:        body.Items,
			},
		}, "")
		if err != nil {
			writeBridgeJSONError(w, bridgeOpErrStatus(err), err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusCreated, op)
		return

	case sub == "/confirm" && r.Method == http.MethodPost:
		var body struct {
			OpID        string `json:"op_id"`
			PlanVersion string `json:"plan_version"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
			writeBridgeJSONError(w, http.StatusBadRequest, "invalid confirm JSON: "+err.Error())
			return
		}
		existing, err := m.GetOperation(body.OpID, 0)
		if err != nil || existing.InstanceID != instSnap.ID || existing.Kind != models.OperationKindComfyModelInstall {
			writeBridgeJSONError(w, http.StatusNotFound, "model install operation not found for this ComfyUI instance")
			return
		}
		updated, err := m.PatchOperation(r.Context(), body.OpID, models.PatchOperationRequest{
			Action:      "confirm",
			PlanVersion: body.PlanVersion,
		})
		if err != nil {
			writeBridgeJSONError(w, bridgeOpErrStatus(err), err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, updated)
		return

	case sub == "/cancel" && r.Method == http.MethodPost:
		var body struct {
			OpID                      string `json:"op_id"`
			ExpectedControlGeneration int64  `json:"expected_control_generation"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
			writeBridgeJSONError(w, http.StatusBadRequest, "invalid cancel JSON: "+err.Error())
			return
		}
		existing, err := m.GetOperation(body.OpID, 0)
		if err != nil || existing.InstanceID != instSnap.ID || existing.Kind != models.OperationKindComfyModelInstall {
			writeBridgeJSONError(w, http.StatusNotFound, "model install operation not found for this ComfyUI instance")
			return
		}
		updated, err := m.PatchOperation(r.Context(), body.OpID, models.PatchOperationRequest{
			Action:                    "cancel",
			ExpectedControlGeneration: body.ExpectedControlGeneration,
		})
		if err != nil {
			writeBridgeJSONError(w, bridgeOpErrStatus(err), err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, updated)
		return

	case (sub == "/status" || sub == "") && r.Method == http.MethodGet:
		if id := strings.TrimSpace(r.URL.Query().Get("id")); id != "" {
			op, err := m.GetOperation(id, 0)
			if err != nil || op.InstanceID != instSnap.ID || op.Kind != models.OperationKindComfyModelInstall {
				writeBridgeJSONError(w, http.StatusNotFound, "model install operation not found for this ComfyUI instance")
				return
			}
			writeBridgeJSON(w, http.StatusOK, op)
			return
		}
		all := m.ListOperations(false)
		scoped := make([]*models.Operation, 0)
		for _, op := range all {
			if op != nil && op.InstanceID == instSnap.ID && op.Kind == models.OperationKindComfyModelInstall {
				scoped = append(scoped, op)
			}
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"instance_id": instSnap.ID,
			"operations":  scoped,
		})
		return

	default:
		writeBridgeJSONError(w, http.StatusNotFound, "unknown cloud-download endpoint")
	}
}

func bridgeOpErrStatus(err error) int {
	switch {
	case errors.Is(err, ErrOperationNotFound), errors.Is(err, ErrAppInstanceNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrOperationConflict):
		return http.StatusConflict
	case errors.Is(err, ErrOperationInvalid):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}
