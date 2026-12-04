package appstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"

	"github.com/colabhive/colabhive/internal/models"
)

// ComfyRecipe defines a versioned, verified ComfyUI workflow + exact model asset manifest.
type ComfyRecipe struct {
	RecipeID        string               `json:"recipe_id"`
	Revision        string               `json:"revision"`
	ModelID         string               `json:"model_id"`
	WorkflowFile    string               `json:"workflow_file"`
	WorkflowTitle   string               `json:"workflow_title"`
	WorkflowTitleZh string               `json:"workflow_title_zh"`
	MinVRAMGB       int                  `json:"min_vram_gb"`
	EstDownloadGB   float64              `json:"est_download_gb"`
	DiskRequiredGB  float64              `json:"disk_required_gb"`
	Verified        bool                 `json:"verified"`
	Assets          []models.RecipeAsset `json:"assets"`
	WorkflowJSON    string               `json:"-"`
}

// AllowedComfyModelCategories is the strict server-side allowlist of ComfyUI model subdirectories.
// Client-supplied paths are NEVER written verbatim; every install resolves through this enum.
var AllowedComfyModelCategories = map[string]string{
	"checkpoints":      "models/checkpoints",
	"diffusion_models": "models/diffusion_models",
	"unet":             "models/unet",
	"text_encoders":    "models/text_encoders",
	"clip":             "models/clip",
	"vae":              "models/vae",
	"loras":            "models/loras",
	"controlnet":       "models/controlnet",
	"clip_vision":      "models/clip_vision",
	"upscale_models":   "models/upscale_models",
	"embeddings":       "models/embeddings",
	"audio_encoders":   "models/audio_encoders",
	"latent_upscale_models": "models/latent_upscale_models",
}

// NormalizeComfyModelCategory maps a user/workflow category string onto the strict allowlist.
func NormalizeComfyModelCategory(raw string) (category string, relSubdir string, ok bool) {
	c := strings.ToLower(strings.TrimSpace(raw))
	c = strings.TrimPrefix(c, "models/")
	c = strings.Trim(c, "/")
	switch c {
	case "checkpoint":
		c = "checkpoints"
	case "diffusion_model", "diffusion":
		c = "diffusion_models"
	case "text_encoder":
		c = "text_encoders"
	case "lora":
		c = "loras"
	case "upscale":
		c = "upscale_models"
	case "embedding":
		c = "embeddings"
	}
	sub, exists := AllowedComfyModelCategories[c]
	if !exists {
		return "", "", false
	}
	return c, sub, true
}

// ValidateComfyModelInstallURL validates a remote cloud download URL for ComfyUI model installation.
// Allows ONLY trusted HTTPS model registries (Hugging Face / HF Mirror / Civitai / ModelScope),
// forbids credentials, custom ports, private IPs, and shell metacharacters.
func ValidateComfyModelInstallURL(raw string) (cleanURL string, host string, filename string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", errors.New("model URL is required")
	}
	if len(trimmed) > 2048 {
		return "", "", "", errors.New("model URL exceeds maximum length (2048 chars)")
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00;&|$`()<>'\"\\!") {
		return "", "", "", errors.New("model URL contains forbidden whitespace or shell metacharacters")
	}

	u, parseErr := url.Parse(trimmed)
	if parseErr != nil {
		return "", "", "", fmt.Errorf("invalid model URL: %w", parseErr)
	}
	if u.Scheme != "https" {
		return "", "", "", errors.New("only https:// model URLs are permitted")
	}
	if u.User != nil || u.Fragment != "" {
		return "", "", "", errors.New("credentials and URL fragments are forbidden")
	}
	if u.Port() != "" {
		return "", "", "", errors.New("custom ports are forbidden")
	}

	host = strings.ToLower(strings.TrimSpace(u.Hostname()))
	if ip := net.ParseIP(host); ip != nil {
		return "", "", "", errors.New("raw IP model download URLs are forbidden")
	}
	if !isAllowedModelRegistryHost(host) {
		return "", "", "", fmt.Errorf("unsupported model host %q (allowed: huggingface.co, hf.co, hf-mirror.com, civitai.com, modelscope.cn)", host)
	}

	// Normalize Hugging Face `/blob/` web links to direct `/resolve/` download links automatically.
	if (host == "huggingface.co" || host == "hf.co" || host == "hf-mirror.com") && strings.Contains(u.Path, "/blob/") {
		u.Path = strings.Replace(u.Path, "/blob/", "/resolve/", 1)
	}

	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath == "" {
		return "", "", "", errors.New("model URL must include a file path")
	}
	segs := strings.Split(trimmedPath, "/")
	if len(segs) < 2 {
		return "", "", "", errors.New("model URL path is incomplete")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return "", "", "", errors.New("model URL contains path traversal segments")
		}
	}

	u.Host = host
	filename = deriveSafeModelFilename(host, segs[len(segs)-1])
	return u.String(), host, filename, nil
}

func isAllowedModelRegistryHost(host string) bool {
	switch host {
	case "huggingface.co", "hf.co", "hf-mirror.com", "civitai.com", "modelscope.cn", "www.modelscope.cn":
		return true
	default:
		return false
	}
}

// EstimateModelVRAMGB estimates per-GPU VRAM requirement (in GB) from total downloaded model bytes.
func EstimateModelVRAMGB(totalDownloadBytes int64) int {
	if totalDownloadBytes <= 0 {
		return 0
	}
	gb := float64(totalDownloadBytes) / (1024 * 1024 * 1024)
	// Active inference typically needs ~1.15x of combined weight footprint plus activations.
	est := int(gb*1.15 + 0.99)
	if est < 8 {
		est = 8
	}
	return est
}

// AcceleratorVRAMGB returns approximate single-GPU VRAM in GB for hard compatibility validation.
func AcceleratorVRAMGB(acc models.AcceleratorType) int {
	switch strings.ToUpper(strings.TrimSpace(string(acc))) {
	case "G4":
		return 96
	case "H100":
		return 80
	case "A100":
		return 40
	case "L4":
		return 24
	case "T4":
		return 16
	case "TPU_V6E1":
		return 32
	case "TPU_V5E1":
		return 16
	case "CPU":
		return 0
	default:
		return 0
	}
}

// flux2DevFP8WorkflowJSON is a verified, editor-format ComfyUI workflow whose loader widgets
// match the exact 3 files downloaded by the `flux2-dev-fp8` recipe:
//   - models/diffusion_models/flux2_dev_fp8mixed.safetensors
//   - models/text_encoders/mistral_3_small_flux2_fp8.safetensors
//   - models/vae/flux2-vae.safetensors
const flux2DevFP8WorkflowJSON = `{
  "id": "colabhive-flux2-dev-fp8-v1",
  "revision": 0,
  "last_node_id": 10,
  "last_link_id": 10,
  "nodes": [
    {
      "id": 1,
      "type": "UNETLoader",
      "pos": [60, 80],
      "size": [340, 82],
      "flags": {},
      "order": 0,
      "mode": 0,
      "outputs": [{"name": "MODEL", "type": "MODEL", "links": [1]}],
      "properties": {"Node name for S&R": "UNETLoader"},
      "widgets_values": ["flux2_dev_fp8mixed.safetensors", "default"]
    },
    {
      "id": 2,
      "type": "CLIPLoader",
      "pos": [60, 210],
      "size": [340, 106],
      "flags": {},
      "order": 1,
      "mode": 0,
      "outputs": [{"name": "CLIP", "type": "CLIP", "links": [2]}],
      "properties": {"Node name for S&R": "CLIPLoader"},
      "widgets_values": ["mistral_3_small_flux2_fp8.safetensors", "flux2", "default"]
    },
    {
      "id": 3,
      "type": "VAELoader",
      "pos": [60, 360],
      "size": [340, 58],
      "flags": {},
      "order": 2,
      "mode": 0,
      "outputs": [{"name": "VAE", "type": "VAE", "links": [9]}],
      "properties": {"Node name for S&R": "VAELoader"},
      "widgets_values": ["flux2-vae.safetensors"]
    },
    {
      "id": 4,
      "type": "CLIPTextEncode",
      "pos": [460, 180],
      "size": [420, 160],
      "flags": {},
      "order": 3,
      "mode": 0,
      "inputs": [{"name": "clip", "type": "CLIP", "link": 2}],
      "outputs": [{"name": "CONDITIONING", "type": "CONDITIONING", "links": [3, 4]}],
      "title": "Prompt (FLUX.2 Dev)",
      "properties": {"Node name for S&R": "CLIPTextEncode"},
      "widgets_values": ["Cinematic editorial photograph of a sunlit architectural glass conservatory filled with botanical ferns and warm morning light, shot on medium format 80mm lens, ultra-detailed natural textures, shallow depth of field"]
    },
    {
      "id": 5,
      "type": "FluxGuidance",
      "pos": [930, 180],
      "size": [220, 58],
      "flags": {},
      "order": 4,
      "mode": 0,
      "inputs": [{"name": "conditioning", "type": "CONDITIONING", "link": 3}],
      "outputs": [{"name": "CONDITIONING", "type": "CONDITIONING", "links": [5]}],
      "properties": {"Node name for S&R": "FluxGuidance"},
      "widgets_values": [3.5]
    },
    {
      "id": 6,
      "type": "ConditioningZeroOut",
      "pos": [930, 280],
      "size": [220, 30],
      "flags": {},
      "order": 5,
      "mode": 0,
      "inputs": [{"name": "conditioning", "type": "CONDITIONING", "link": 4}],
      "outputs": [{"name": "CONDITIONING", "type": "CONDITIONING", "links": [6]}],
      "properties": {"Node name for S&R": "ConditioningZeroOut"}
    },
    {
      "id": 7,
      "type": "EmptySD3LatentImage",
      "pos": [930, 360],
      "size": [240, 106],
      "flags": {},
      "order": 6,
      "mode": 0,
      "outputs": [{"name": "LATENT", "type": "LATENT", "links": [7]}],
      "properties": {"Node name for S&R": "EmptySD3LatentImage"},
      "widgets_values": [1024, 1024, 1]
    },
    {
      "id": 8,
      "type": "KSampler",
      "pos": [1230, 120],
      "size": [320, 262],
      "flags": {},
      "order": 7,
      "mode": 0,
      "inputs": [
        {"name": "model", "type": "MODEL", "link": 1},
        {"name": "positive", "type": "CONDITIONING", "link": 5},
        {"name": "negative", "type": "CONDITIONING", "link": 6},
        {"name": "latent_image", "type": "LATENT", "link": 7}
      ],
      "outputs": [{"name": "LATENT", "type": "LATENT", "links": [8]}],
      "properties": {"Node name for S&R": "KSampler"},
      "widgets_values": [20261129, "randomize", 20, 1.0, "euler", "simple", 1.0]
    },
    {
      "id": 9,
      "type": "VAEDecode",
      "pos": [1600, 180],
      "size": [210, 46],
      "flags": {},
      "order": 8,
      "mode": 0,
      "inputs": [
        {"name": "samples", "type": "LATENT", "link": 8},
        {"name": "vae", "type": "VAE", "link": 9}
      ],
      "outputs": [{"name": "IMAGE", "type": "IMAGE", "links": [10]}],
      "properties": {"Node name for S&R": "VAEDecode"}
    },
    {
      "id": 10,
      "type": "SaveImage",
      "pos": [1860, 120],
      "size": [340, 320],
      "flags": {},
      "order": 9,
      "mode": 0,
      "inputs": [{"name": "images", "type": "IMAGE", "link": 10}],
      "properties": {"Node name for S&R": "SaveImage"},
      "widgets_values": ["ColabHive_FLUX2"]
    }
  ],
  "links": [
    [1, 1, 0, 8, 0, "MODEL"],
    [2, 2, 0, 4, 0, "CLIP"],
    [3, 4, 0, 5, 0, "CONDITIONING"],
    [4, 4, 0, 6, 0, "CONDITIONING"],
    [5, 5, 0, 8, 1, "CONDITIONING"],
    [6, 6, 0, 8, 2, "CONDITIONING"],
    [7, 7, 0, 8, 3, "LATENT"],
    [8, 8, 0, 9, 0, "LATENT"],
    [9, 3, 0, 9, 1, "VAE"],
    [10, 9, 0, 10, 0, "IMAGE"]
  ],
  "groups": [],
  "config": {},
  "extra": {
    "colabhive_recipe_id": "comfy-flux2-dev-fp8",
    "colabhive_recipe_revision": "2026.11.1"
  },
  "version": 0.4
}`

var builtinComfyRecipes = map[string]ComfyRecipe{
	"flux2-dev-fp8": {
		RecipeID:        "comfy-flux2-dev-fp8",
		Revision:        "2026.11.1",
		ModelID:         "flux2-dev-fp8",
		WorkflowFile:    "colabhive_flux2_dev_fp8.json",
		WorkflowTitle:   "FLUX.2 Dev Text-to-Image",
		WorkflowTitleZh: "FLUX.2 Dev 文生图",
		MinVRAMGB:       24,
		EstDownloadGB:   30.8,
		DiskRequiredGB:  34.0,
		Verified:        true,
		Assets: []models.RecipeAsset{
			{
				Filename:    "flux2_dev_fp8mixed.safetensors",
				Category:    "diffusion_models",
				URL:         "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/diffusion_models/flux2_dev_fp8mixed.safetensors",
				SizeGB:      12.4,
				Required:    true,
				RoleLabel:   "Diffusion UNet",
				RoleLabelZh: "主扩散模型",
			},
			{
				Filename:    "mistral_3_small_flux2_fp8.safetensors",
				Category:    "text_encoders",
				URL:         "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/text_encoders/mistral_3_small_flux2_fp8.safetensors",
				SizeGB:      18.0,
				Required:    true,
				RoleLabel:   "Text Encoder",
				RoleLabelZh: "文本编码器",
			},
			{
				Filename:    "flux2-vae.safetensors",
				Category:    "vae",
				URL:         "https://huggingface.co/Comfy-Org/flux2-dev/resolve/main/split_files/vae/flux2-vae.safetensors",
				SizeGB:      0.34,
				Required:    true,
				RoleLabel:   "VAE Decoder",
				RoleLabelZh: "VAE 解码器",
			},
		},
		WorkflowJSON: flux2DevFP8WorkflowJSON,
	},
}

// FindComfyRecipe looks up a verified ComfyUI recipe by model preset ID.
func FindComfyRecipe(modelID string) (ComfyRecipe, bool) {
	rec, ok := builtinComfyRecipes[strings.ToLower(strings.TrimSpace(modelID))]
	if !ok {
		return ComfyRecipe{}, false
	}
	rec.Assets = append([]models.RecipeAsset(nil), rec.Assets...)
	return rec, true
}

// ValidateRecipeAssetAlignment verifies that every required recipe asset exists in a valid
// allowlisted category and is referenced inside its WorkflowJSON.
func ValidateRecipeAssetAlignment(rec ComfyRecipe) error {
	if strings.TrimSpace(rec.WorkflowJSON) == "" {
		return errors.New("recipe workflow JSON is empty")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rec.WorkflowJSON), &parsed); err != nil {
		return fmt.Errorf("invalid recipe workflow JSON: %w", err)
	}
	for _, asset := range rec.Assets {
		if _, _, ok := NormalizeComfyModelCategory(asset.Category); !ok {
			return fmt.Errorf("asset %q uses non-allowlisted category %q", asset.Filename, asset.Category)
		}
		if _, _, _, err := ValidateComfyModelInstallURL(asset.URL); err != nil {
			return fmt.Errorf("asset %q has invalid URL: %w", asset.Filename, err)
		}
		if asset.Required && !strings.Contains(rec.WorkflowJSON, asset.Filename) {
			return fmt.Errorf("required asset %q is not referenced by workflow %q", asset.Filename, rec.WorkflowFile)
		}
	}
	return nil
}

// comfyColabHiveBridgeJS is installed into `/content/ComfyUI/web/extensions/colabhive_bridge/index.js`.
// Security guarantees:
//   - Holds ZERO ColabHive admin tokens or control-plane write credentials.
//   - NEVER hijacks or rewrites native ComfyUI `<a download>` links.
//   - Auto-loads the verified recipe canvas ONLY once per `instance_id + recipe_revision` when the canvas is untouched.
//   - Surfaces a non-intrusive floating button ("装到这台云端 GPU") whenever ComfyUI reports missing models,
//     opening ColabHive's own authenticated UI with the detected missing model candidates.
const comfyColabHiveBridgeJS = `// ColabHive Seamless In-ComfyUI Cloud Model Downloader (v1.2.1)
// Security: talks ONLY to same-origin /_colabhive/cloud-download/* locked server-side to THIS GPU instance.
// Zero admin credentials; never hijacks native download links.
import { app } from "../../scripts/app.js";

const BRIDGE_BASE = "/extensions/colabhive_bridge";
const API_BASE = "/_colabhive/cloud-download";

function fmtBytes(n) {
  if (!n || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let idx = 0, v = n;
  while (v >= 1024 && idx < units.length - 1) { v /= 1024; idx++; }
  return v.toFixed(idx >= 3 ? 2 : 0) + " " + units[idx];
}

function guessCategoryFromText(text, url) {
  const s = ((text || "") + " " + (url || "")).toLowerCase();
  if (s.includes("diffusion_models") || s.includes("/unet")) return "diffusion_models";
  if (s.includes("text_encoders") || s.includes("/clip/")) return "text_encoders";
  if (s.includes("/vae") || s.includes("_vae") || s.includes("-vae")) return "vae";
  if (s.includes("/loras") || s.includes("lora")) return "loras";
  if (s.includes("controlnet")) return "controlnet";
  if (s.includes("clip_vision")) return "clip_vision";
  if (s.includes("upscale")) return "upscale_models";
  if (s.includes("embeddings")) return "embeddings";
  return "checkpoints";
}

function collectMissingModelsFromGraphAndDOM() {
  const found = [];
  const seen = new Set();
  const pushItem = (item) => {
    const key = ((item.url || "") + "|" + (item.filename || "")).toLowerCase();
    if (!key || key === "|" || seen.has(key)) return;
    seen.add(key);
    found.push(item);
  };

  // 1. Standard ComfyUI template graph metadata (properties.models[])
  try {
    const nodes = app?.graph?._nodes || [];
    for (const node of nodes) {
      const models = node?.properties?.models;
      if (!Array.isArray(models)) continue;
      for (const m of models) {
        if (!m || typeof m !== "object") continue;
        const url = typeof m.url === "string" ? m.url.trim() : "";
        const filename = typeof m.name === "string" ? m.name.trim() : "";
        const category = typeof m.directory === "string" && m.directory.trim()
          ? m.directory.trim()
          : guessCategoryFromText(filename, url);
        if (url || filename) pushItem({ filename, category, url });
      }
    }
  } catch (_) {}

  // 2. Visible Hugging Face / Civitai / ModelScope links inside ComfyUI's missing-models panel
  const anchors = document.querySelectorAll('a[href*="huggingface.co"], a[href*="hf.co"], a[href*="hf-mirror.com"], a[href*="civitai.com"], a[href*="modelscope.cn"]');
  for (const a of anchors) {
    const href = (a.getAttribute("href") || "").trim();
    if (!href || !href.startsWith("https://")) continue;
    const rowText = (a.closest("li, tr, div")?.textContent || a.textContent || "").trim();
    const matchFile = rowText.match(/([A-Za-z0-9._\-]+\.(?:safetensors|ckpt|gguf|pt|pth|bin|onnx))/i);
    const filename = matchFile ? matchFile[1] : (href.split("/").pop() || "").split("?")[0];
    pushItem({ filename, category: guessCategoryFromText(rowText, href), url: href });
  }

  return found;
}

function hasVisibleMissingModelAlert() {
  const txt = document.body?.innerText || "";
  return (
    txt.includes("缺失模型") ||
    txt.includes("Missing Models") ||
    /缺失\s+\d+\s+个模型/.test(txt) ||
    /Download All\s*\(/i.test(txt) ||
    /全部下载\s*\(/.test(txt)
  );
}

async function refreshComfyModelLists() {
  try {
    if (typeof app?.refreshComboInNodes === "function") {
      await app.refreshComboInNodes();
    }
  } catch (_) {}
}

function createInPageCloudModal(meta) {
  let backdrop = document.getElementById("ch-cloud-dl-backdrop");
  if (backdrop) {
    backdrop.style.display = "flex";
    return backdrop._api;
  }

  backdrop = document.createElement("div");
  backdrop.id = "ch-cloud-dl-backdrop";
  backdrop.style.cssText = [
    "position:fixed", "inset:0", "z-index:100001", "display:none",
    "align-items:center", "justify-content:center",
    "background:rgba(9,9,11,0.72)", "backdrop-filter:blur(4px)",
    "font-family:system-ui,-apple-system,sans-serif", "color:#f4f4f5", "padding:16px",
  ].join(";");

  const card = document.createElement("div");
  card.style.cssText = [
    "width:100%", "max-width:640px", "max-height:86vh", "overflow-y:auto",
    "border-radius:18px", "background:#18181b", "border:1px solid #3f3f46",
    "box-shadow:0 24px 60px rgba(0,0,0,0.55)", "padding:18px 20px",
    "display:flex", "flex-direction:column", "gap:14px",
  ].join(";");

  const header = document.createElement("div");
  header.style.cssText = "display:flex;align-items:flex-start;justify-content:space-between;gap:12px;";
  const hLeft = document.createElement("div");
  const hTitle = document.createElement("div");
  hTitle.style.cssText = "font-size:15px;font-weight:700;color:#f4f4f5;";
  hTitle.textContent = "直接下载模型到这台云端 GPU（不存本地电脑）";
  const hSub = document.createElement("div");
  hSub.id = "ch-cloud-dl-sub";
  hSub.style.cssText = "font-size:12px;color:#a1a1aa;margin-top:2px;";
  hSub.textContent = "走谷歌云端机房带宽直接落盘到 /content/ComfyUI/models，下完自动刷新模型列表。";
  hLeft.appendChild(hTitle);
  hLeft.appendChild(hSub);
  const closeBtn = document.createElement("button");
  closeBtn.type = "button";
  closeBtn.textContent = "×";
  closeBtn.style.cssText = "background:none;border:none;color:#a1a1aa;font-size:20px;cursor:pointer;line-height:1;padding:2px 6px;";
  closeBtn.onclick = () => { backdrop.style.display = "none"; };
  header.appendChild(hLeft);
  header.appendChild(closeBtn);
  card.appendChild(header);

  const tabs = document.createElement("div");
  tabs.style.cssText = "display:flex;gap:6px;border-bottom:1px solid #27272a;padding-bottom:10px;";
  const body = document.createElement("div");
  body.style.cssText = "display:flex;flex-direction:column;gap:10px;font-size:12.5px;";
  const statusBox = document.createElement("div");
  statusBox.style.cssText = "display:none;flex-direction:column;gap:8px;padding:12px;border-radius:12px;background:#27272a;border:1px solid #3f3f46;";
  card.appendChild(tabs);
  card.appendChild(body);
  card.appendChild(statusBox);
  backdrop.appendChild(card);
  backdrop.onclick = (e) => { if (e.target === backdrop) backdrop.style.display = "none"; };
  document.body.appendChild(backdrop);

  let activeTab = "missing";
  let currentOp = null;
  let pollTimer = null;
  let cachedPresets = null;

  const stopPolling = () => {
    if (pollTimer) { clearInterval(pollTimer); pollTimer = null; }
  };

  const renderStatus = (op) => {
    currentOp = op;
    if (!op) { statusBox.style.display = "none"; return; }
    statusBox.style.display = "flex";
    statusBox.innerHTML = "";

    const plan = op.plan;
    const isAwaiting = op.phase === "awaiting_confirmation";
    const isRunning = op.phase === "assets" || op.phase === "cancel_requested";
    const isReady = op.phase === "ready";
    const isFailed = op.phase === "failed";

    if (plan) {
      const missing = (plan.items || []).filter((i) => !i.already_present);
      const present = (plan.items || []).filter((i) => i.already_present);
      const topLine = document.createElement("div");
      topLine.style.cssText = "display:flex;flex-wrap:wrap;justify-content:space-between;gap:6px;font-weight:600;";
      topLine.textContent = (plan.workflow_name ? plan.workflow_name + " · " : "") +
        "待下 " + missing.length + " 项" + (plan.total_download_bytes > 0 ? " (" + fmtBytes(plan.total_download_bytes) + ")" : "") +
        (present.length > 0 ? " · 已有 " + present.length + " 项" : "");
      statusBox.appendChild(topLine);

      const diskInfo = document.createElement("div");
      diskInfo.style.cssText = "font-size:11.5px;color:" + (plan.disk_sufficient ? "#a1a1aa" : "#fca5a5") + ";";
      const diskTxt = plan.disk_known
        ? "云端磁盘：需 " + fmtBytes(plan.total_download_bytes) + " / 剩 " + fmtBytes(plan.disk_free_bytes) + (plan.disk_sufficient ? " ✓" : "（空间不足）")
        : "云端磁盘：待下载时核验";
      const vramTxt = (plan.required_vram_gb && plan.session_vram_gb)
        ? " · 显存：建议 ≥" + plan.required_vram_gb + "GB / 当前 " + plan.session_vram_gb + "GB" + (plan.vram_sufficient ? " ✓" : " ⚠")
        : "";
      diskInfo.textContent = diskTxt + vramTxt;
      statusBox.appendChild(diskInfo);

      const list = document.createElement("div");
      list.style.cssText = "display:flex;flex-direction:column;gap:4px;max-height:190px;overflow-y:auto;";
      for (const it of (plan.items || [])) {
        const r = document.createElement("div");
        r.style.cssText = "display:flex;justify-content:space-between;gap:8px;padding:6px 8px;border-radius:8px;background:#18181b;font-size:11.5px;";
        const left = document.createElement("div");
        left.style.cssText = "overflow:hidden;text-overflow:ellipsis;white-space:nowrap;";
        left.textContent = it.filename + " (" + it.category + (it.size_known && it.size_bytes ? " · " + fmtBytes(it.size_bytes) : "") + ")";
        const badge = document.createElement("span");
        badge.style.cssText = "flex-shrink:0;font-weight:600;color:" + (
          it.status === "installed" || it.already_present ? "#6ee7b7"
          : it.status === "downloading" ? "#fcd34d"
          : it.status === "failed" ? "#fca5a5" : "#d4d4d8"
        ) + ";";
        badge.textContent = it.status === "installed" ? "已装入云端 ✓"
          : it.already_present ? "已存在 ✓"
          : it.status === "downloading" ? "云端下载中…"
          : it.status === "failed" ? "失败" : "待下载";
        r.appendChild(left);
        r.appendChild(badge);
        list.appendChild(r);
      }
      statusBox.appendChild(list);

      if (plan.unknown_items && plan.unknown_items.length > 0) {
        const unk = document.createElement("div");
        unk.style.cssText = "font-size:11.5px;color:#fcd34d;background:rgba(245,158,11,0.12);padding:6px 8px;border-radius:8px;";
        unk.textContent = "另有 " + plan.unknown_items.length + " 项未识别（不阻塞其余模型下载）：" + plan.unknown_items.map((u) => u.name).join(", ");
        statusBox.appendChild(unk);
      }
    }

    if (isRunning || isReady || isFailed) {
      const msg = document.createElement("div");
      msg.style.cssText = "font-weight:600;color:" + (isReady ? "#6ee7b7" : isFailed ? "#fca5a5" : "#fcd34d") + ";";
      msg.textContent = (op.progress?.message_zh || op.error || "正在云端下载…") +
        (isRunning && op.progress?.percent != null ? " (" + op.progress.percent + "%)" : "");
      statusBox.appendChild(msg);
      if (isRunning && op.progress?.percent != null) {
        const barWrap = document.createElement("div");
        barWrap.style.cssText = "height:6px;border-radius:999px;background:#3f3f46;overflow:hidden;";
        const fill = document.createElement("div");
        fill.style.cssText = "height:100%;background:#10b981;transition:width 0.3s;width:" + Math.max(5, Math.min(100, op.progress.percent)) + "%;";
        barWrap.appendChild(fill);
        statusBox.appendChild(barWrap);
      }
    }

    const actRow = document.createElement("div");
    actRow.style.cssText = "display:flex;justify-content:flex-end;gap:8px;margin-top:4px;";
    if (isAwaiting && plan) {
      const missingCount = (plan.items || []).filter((i) => !i.already_present).length;
      if (missingCount > 0) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.disabled = !plan.disk_sufficient;
        btn.textContent = plan.total_download_bytes > 0
          ? "确认直接下到云端 GPU (" + fmtBytes(plan.total_download_bytes) + ")"
          : "确认直接下到云端 GPU (" + missingCount + " 项)";
        btn.style.cssText = "background:#10b981;color:#052e16;border:none;border-radius:999px;padding:7px 16px;font-weight:700;font-size:12px;cursor:pointer;";
        btn.onclick = async () => {
          btn.disabled = true;
          btn.textContent = "正在启动云端高速下载…";
          const res = await fetch(API_BASE + "/confirm", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ op_id: op.id, plan_version: plan.plan_version }),
          });
          const data = await res.json();
          if (!res.ok) { alert(data.error || "启动下载失败"); btn.disabled = false; return; }
          renderStatus(data);
          startPolling(data.id);
        };
        actRow.appendChild(btn);
      } else {
        const okTag = document.createElement("span");
        okTag.style.cssText = "color:#6ee7b7;font-weight:600;font-size:12px;";
        okTag.textContent = "所有模型已在这台云端 GPU 上，可直接点击「运行」✓";
        actRow.appendChild(okTag);
      }
    } else if (isRunning) {
      const cBtn = document.createElement("button");
      cBtn.type = "button";
      cBtn.textContent = "取消下载（保留已有模型）";
      cBtn.style.cssText = "background:#dc2626;color:#fff;border:none;border-radius:999px;padding:6px 14px;font-weight:600;font-size:12px;cursor:pointer;";
      cBtn.onclick = async () => {
        cBtn.disabled = true;
        await fetch(API_BASE + "/cancel", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ op_id: op.id, expected_control_generation: op.control_generation }),
        });
      };
      actRow.appendChild(cBtn);
    } else if (isReady) {
      const doneBtn = document.createElement("button");
      doneBtn.type = "button";
      doneBtn.textContent = "刷新模型列表并回到画布";
      doneBtn.style.cssText = "background:#10b981;color:#052e16;border:none;border-radius:999px;padding:7px 16px;font-weight:700;font-size:12px;cursor:pointer;";
      doneBtn.onclick = async () => {
        await refreshComfyModelLists();
        backdrop.style.display = "none";
      };
      actRow.appendChild(doneBtn);
    }
    statusBox.appendChild(actRow);
  };

  const startPolling = (opId) => {
    stopPolling();
    pollTimer = setInterval(async () => {
      try {
        const r = await fetch(API_BASE + "/status?id=" + encodeURIComponent(opId), { cache: "no-store" });
        if (!r.ok) return;
        const fresh = await r.json();
        renderStatus(fresh);
        if (fresh.phase === "ready") {
          stopPolling();
          await refreshComfyModelLists();
        } else if (fresh.phase === "failed" || fresh.phase === "canceled") {
          stopPolling();
        }
      } catch (_) {}
    }, 1200);
  };

  const runPreflight = async (workflowName, items) => {
    statusBox.style.display = "flex";
    statusBox.innerHTML = '<div style="color:#a1a1aa;">正在核验模型源、文件体积与云端 GPU 磁盘空间…</div>';
    try {
      const res = await fetch(API_BASE + "/preflight", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ workflow_name: workflowName, items }),
      });
      const data = await res.json();
      if (!res.ok) {
        statusBox.innerHTML = '<div style="color:#fca5a5;">预检失败：' + (data.error || res.status) + '</div>';
        return;
      }
      renderStatus(data);
    } catch (err) {
      statusBox.innerHTML = '<div style="color:#fca5a5;">无法连接本地云端下载桥接：' + String(err) + '</div>';
    }
  };

  const renderTabBody = async () => {
    tabs.innerHTML = "";
    const tabDefs = [
      { id: "missing", label: "当前画布缺件" },
      { id: "presets", label: "2026 热门模型直装" },
      { id: "custom", label: "粘贴 HF / Civitai 链接" },
    ];
    for (const td of tabDefs) {
      const b = document.createElement("button");
      b.type = "button";
      b.textContent = td.label;
      const on = activeTab === td.id;
      b.style.cssText = "padding:6px 12px;border-radius:999px;font-size:12px;font-weight:600;cursor:pointer;border:1px solid " +
        (on ? "#10b981;background:rgba(16,185,129,0.18);color:#6ee7b7;" : "#3f3f46;background:#27272a;color:#d4d4d8;");
      b.onclick = () => { activeTab = td.id; void renderTabBody(); };
      tabs.appendChild(b);
    }

    body.innerHTML = "";
    if (activeTab === "missing") {
      const detected = collectMissingModelsFromGraphAndDOM();
      const info = document.createElement("div");
      info.style.cssText = "color:#d4d4d8;";
      info.textContent = detected.length > 0
        ? "已从当前 ComfyUI 画布自动识别 " + detected.length + " 个模型依赖，点击下方按钮立即预检并直接下载到云端 GPU："
        : "暂未在当前画布检测到带下载直链的缺失模型。你可以先在 ComfyUI 左侧打开任意官方模板（如 MiniMax H3），或切到「2026 热门模型直装」。";
      body.appendChild(info);
      if (detected.length > 0) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.textContent = "立即预检这 " + detected.length + " 个缺失模型";
        btn.style.cssText = "align-self:flex-start;background:#10b981;color:#052e16;border:none;border-radius:999px;padding:6px 14px;font-weight:700;cursor:pointer;font-size:12px;";
        btn.onclick = () => void runPreflight(document.title || "ComfyUI", detected);
        body.appendChild(btn);
      }
    } else if (activeTab === "presets") {
      if (!cachedPresets) {
        try {
          const r = await fetch(API_BASE + "/presets", { cache: "no-store" });
          if (r.ok) cachedPresets = await r.json();
        } catch (_) {}
      }
      const list = cachedPresets?.presets || [];
      for (const p of list) {
        const row = document.createElement("div");
        row.style.cssText = "padding:10px 12px;border-radius:12px;background:#27272a;border:1px solid #3f3f46;display:flex;align-items:center;justify-content:space-between;gap:12px;";
        const left = document.createElement("div");
        left.innerHTML = '<div style="font-weight:700;color:#f4f4f5;">' + p.title_zh + ' <span style="font-size:11px;color:#6ee7b7;margin-left:4px;">' + p.badge_zh + '</span></div>' +
          '<div style="font-size:11.5px;color:#a1a1aa;margin-top:3px;">' + p.summary_zh + '（约 ' + p.est_gb + ' GB · 需 ' + p.min_vram_gb + 'GB 显存）</div>';
        const btn = document.createElement("button");
        btn.type = "button";
        btn.textContent = "装到云端";
        btn.style.cssText = "flex-shrink:0;background:#10b981;color:#052e16;border:none;border-radius:999px;padding:6px 12px;font-weight:700;font-size:12px;cursor:pointer;";
        btn.onclick = () => void runPreflight(p.title_zh, p.items);
        row.appendChild(left);
        row.appendChild(btn);
        body.appendChild(row);
      }
    } else {
      const urlInp = document.createElement("input");
      urlInp.type = "url";
      urlInp.placeholder = "粘贴 https://huggingface.co/... 或 https://civitai.com/... 直链";
      urlInp.style.cssText = "width:100%;padding:8px 10px;border-radius:10px;border:1px solid #3f3f46;background:#09090b;color:#f4f4f5;font-size:12px;box-sizing:border-box;";
      const row = document.createElement("div");
      row.style.cssText = "display:flex;gap:8px;";
      const sel = document.createElement("select");
      sel.style.cssText = "flex:1;padding:7px 10px;border-radius:10px;border:1px solid #3f3f46;background:#09090b;color:#f4f4f5;font-size:12px;";
      for (const [val, lbl] of [
        ["diffusion_models", "diffusion_models (主扩散模型)"],
        ["text_encoders", "text_encoders (文本编码器)"],
        ["vae", "vae (VAE 解码器)"],
        ["loras", "loras (LoRA)"],
        ["checkpoints", "checkpoints (基础 Checkpoint)"],
        ["controlnet", "controlnet (ControlNet)"],
        ["upscale_models", "upscale_models (放大模型)"],
      ]) {
        const opt = document.createElement("option");
        opt.value = val; opt.textContent = lbl;
        sel.appendChild(opt);
      }
      urlInp.oninput = () => { if (urlInp.value.trim()) sel.value = guessCategoryFromText("", urlInp.value); };
      const goBtn = document.createElement("button");
      goBtn.type = "button";
      goBtn.textContent = "预检并装到云端";
      goBtn.style.cssText = "background:#10b981;color:#052e16;border:none;border-radius:999px;padding:7px 14px;font-weight:700;font-size:12px;cursor:pointer;";
      goBtn.onclick = () => {
        const u = urlInp.value.trim();
        if (!u) return;
        const fn = (u.split("/").pop() || "").split("?")[0];
        void runPreflight("自定义直链", [{ filename: fn, category: sel.value, url: u }]);
      };
      row.appendChild(sel);
      row.appendChild(goBtn);
      body.appendChild(urlInp);
      body.appendChild(row);
    }
  };

  backdrop._api = {
    openWithTab(tab, autoPreflight) {
      activeTab = tab || "missing";
      backdrop.style.display = "flex";
      void renderTabBody();
      if (autoPreflight) {
        const detected = collectMissingModelsFromGraphAndDOM();
        if (detected.length > 0) {
          void runPreflight(document.title || "ComfyUI", detected);
        }
      }
    },
  };
  return backdrop._api;
}

function injectInPanelCloudButtons(modalApi) {
  // Find ComfyUI's native "全部下载 (...)" / "Download All (...)" button and inject a crisp
  // "直接下到云端 GPU" button right next to it (never altering or hijacking the native button).
  const buttons = document.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.dataset.chCloudBound === "1") continue;
    const text = (btn.textContent || "").trim();
    if (/全部下载|Download All/i.test(text)) {
      btn.dataset.chCloudBound = "1";
      btn.title = "注意：ComfyUI 原生按钮会下载到你的本地电脑，请点上方绿色按钮直接装到云端 GPU";
      const cloudBtn = document.createElement("button");
      cloudBtn.type = "button";
      cloudBtn.textContent = "☁️ 全部直接下到云端 GPU（不存本地）";
      cloudBtn.style.cssText = [
        "width:100%", "margin-bottom:8px", "padding:8px 12px", "border-radius:8px",
        "background:#10b981", "color:#052e16", "border:none", "font-weight:700",
        "font-size:12.5px", "cursor:pointer", "display:block",
      ].join(";");
      cloudBtn.onclick = (e) => {
        e.preventDefault();
        e.stopPropagation();
        modalApi.openWithTab("missing", true);
      };
      btn.parentElement?.insertBefore(cloudBtn, btn);
    }
  }
}

function mountFloatingHelper(meta) {
  if (document.getElementById("colabhive-bridge-bar")) return;
  const modalApi = createInPageCloudModal(meta);

  const bar = document.createElement("div");
  bar.id = "colabhive-bridge-bar";
  bar.style.cssText = [
    "position:fixed", "right:16px", "bottom:16px", "z-index:99999",
    "display:flex", "flex-direction:column", "gap:6px", "max-width:340px",
    "padding:10px 12px", "border-radius:14px", "background:rgba(24,24,27,0.95)",
    "color:#f4f4f5", "border:1px solid rgba(52,211,153,0.45)",
    "box-shadow:0 10px 28px rgba(0,0,0,0.35)", "font-family:system-ui,-apple-system,sans-serif",
    "font-size:12px", "line-height:1.45",
  ].join(";");

  const row = document.createElement("div");
  row.style.cssText = "display:flex;align-items:center;justify-content:space-between;gap:8px;";
  const title = document.createElement("span");
  title.style.cssText = "font-weight:700;color:#6ee7b7;";
  title.textContent = "ColabHive 云端 GPU 直下";
  const closeBtn = document.createElement("button");
  closeBtn.type = "button";
  closeBtn.textContent = "×";
  closeBtn.title = "暂时隐藏";
  closeBtn.style.cssText = "background:none;border:none;color:#a1a1aa;cursor:pointer;font-size:15px;padding:0 4px;";
  closeBtn.onclick = () => { bar.style.display = "none"; };
  row.appendChild(title);
  row.appendChild(closeBtn);
  bar.appendChild(row);

  const hint = document.createElement("div");
  hint.style.cssText = "color:#d4d4d8;font-size:11.5px;";
  hint.textContent = "在官方模板库任选 MiniMax H3 / Wan / FLUX；缺模型直接点下面按钮下到云端 GPU，绝不存本地。";
  bar.appendChild(hint);

  const actions = document.createElement("div");
  actions.style.cssText = "display:flex;flex-wrap:wrap;gap:6px;margin-top:2px;";

  const installBtn = document.createElement("button");
  installBtn.type = "button";
  installBtn.textContent = "下缺失模型到云端 GPU";
  installBtn.style.cssText = "background:#10b981;color:#052e16;border:none;border-radius:999px;padding:5px 12px;font-weight:700;font-size:11.5px;cursor:pointer;";
  installBtn.onclick = () => modalApi.openWithTab("missing", true);
  actions.appendChild(installBtn);

  const hotBtn = document.createElement("button");
  hotBtn.type = "button";
  hotBtn.textContent = "热门模型直装 (MiniMax H3)";
  hotBtn.style.cssText = "background:#27272a;color:#e4e4e7;border:1px solid #3f3f46;border-radius:999px;padding:5px 10px;font-weight:600;font-size:11.5px;cursor:pointer;";
  hotBtn.onclick = () => modalApi.openWithTab("presets", false);
  actions.appendChild(hotBtn);

  if (meta.has_workflow && meta.workflow_file) {
    const loadBtn = document.createElement("button");
    loadBtn.type = "button";
    loadBtn.textContent = "载入配套 " + (meta.workflow_title_zh || "工作流");
    loadBtn.style.cssText = "background:#27272a;color:#e4e4e7;border:1px solid #3f3f46;border-radius:999px;padding:5px 10px;font-weight:600;font-size:11.5px;cursor:pointer;";
    loadBtn.onclick = async () => {
      try {
        const res = await fetch(BRIDGE_BASE + "/" + encodeURIComponent(meta.workflow_file));
        if (res.ok && app?.loadGraphData) await app.loadGraphData(await res.json());
      } catch (_) {}
    };
    actions.appendChild(loadBtn);
  }

  bar.appendChild(actions);
  document.body.appendChild(bar);

  const refreshBanner = () => {
    injectInPanelCloudButtons(modalApi);
    if (hasVisibleMissingModelAlert()) {
      const detected = collectMissingModelsFromGraphAndDOM();
      bar.style.display = "flex";
      bar.style.borderColor = "rgba(251,191,36,0.8)";
      title.style.color = "#fcd34d";
      title.textContent = detected.length > 0
        ? "检测到缺失 " + detected.length + " 个模型（别存本地）"
        : "检测到缺失模型（别存本地）";
      installBtn.textContent = detected.length > 0
        ? "一键直下到云端 GPU（" + detected.length + " 项）"
        : "一键直下到云端 GPU";
    }
  };

  let debounceTimer = null;
  const observer = new MutationObserver(() => {
    if (debounceTimer) clearTimeout(debounceTimer);
    debounceTimer = setTimeout(refreshBanner, 350);
  });
  observer.observe(document.body, { childList: true, subtree: true });
  setTimeout(refreshBanner, 1000);
}

app.registerExtension({
  name: "ColabHive.CloudBridge",
  async setup() {
    let meta = { control_plane_origin: "http://127.0.0.1:7860", instance_id: "" };
    try {
      const resp = await fetch(BRIDGE_BASE + "/colabhive_recipe.json", { cache: "no-store" });
      if (resp.ok) meta = await resp.json();
    } catch (_) {}

    mountFloatingHelper(meta);

    if (meta.has_workflow && meta.workflow_file && meta.recipe_id && meta.recipe_revision) {
      const key = "colabhive_recipe_loaded:" + (meta.instance_id || "default") + ":" + meta.recipe_id + "@" + meta.recipe_revision;
      if (!localStorage.getItem(key)) {
        setTimeout(async () => {
          try {
            const nodeCount = app?.graph?._nodes?.length || 0;
            const hasColabHiveExtra = Boolean(app?.graph?.extra?.colabhive_recipe_id);
            const looksUntouched = nodeCount === 0 || (nodeCount <= 8 && !hasColabHiveExtra && !localStorage.getItem("workflow"));
            if (!looksUntouched) { localStorage.setItem(key, "skipped_existing_draft"); return; }
            const wfResp = await fetch(BRIDGE_BASE + "/" + encodeURIComponent(meta.workflow_file), { cache: "no-store" });
            if (wfResp.ok && app?.loadGraphData) {
              await app.loadGraphData(await wfResp.json());
              localStorage.setItem(key, "loaded");
            }
          } catch (_) {}
        }, 1200);
      }
    }
  },
});
`

// ensureSafeRelSubdir helper verifies a relative model path cannot escape app_dir.
func ensureSafeRelSubdir(rel string) (string, error) {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "..") {
		return "", fmt.Errorf("invalid model subdir %q", rel)
	}
	return cleaned, nil
}
