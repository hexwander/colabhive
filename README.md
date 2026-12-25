<div align="center">

<img src="./docs/assets/logo.svg" width="84" height="84" alt="ColabHive Logo" />

# ColabHive

**Turn multiple Google Colab accounts (`96GB Blackwell G4`, `A100 80GB`, `H100`, `L4`, Free `T4`) and your lab or self-hosted SSH GPU servers into one unified local compute gateway — built for local scripts, parallel AI coding agents (MCP), research labs, and local AI apps.**

<p>
  <a href="https://hexwander.github.io/colabhive/"><b>🎮 Live Interactive Demo</b></a>
  &nbsp;·&nbsp;
  <a href="https://github.com/hexwander/colabhive/releases/latest"><b>⬇️ Download Single-File App (Win / macOS)</b></a>
  &nbsp;·&nbsp;
  <a href="#why-colabhive"><b>✨ Capabilities</b></a>
  &nbsp;·&nbsp;
  <a href="#single-file-download--quickstart"><b>⚡ Quickstart</b></a>
  &nbsp;·&nbsp;
  <a href="./docs/PLUGIN_PLATFORM_V2.md"><b>🧩 Plugin Platform</b></a>
  &nbsp;·&nbsp;
  <a href="./README.zh-CN.md"><b>简体中文</b></a>
</p>

<p>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/release-v1.5.0-F59E0B?style=flat-square" alt="v1.5.0" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-10B981?style=flat-square" alt="Apache-2.0" /></a>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/Package-Single--File_Binary-0284C7?style=flat-square" alt="Single-File Binary" /></a>
  <a href="#native-desktop--system-tray"><img src="https://img.shields.io/badge/Desktop-Windows_Tray_%2B_macOS_Menu_Bar-18181B?style=flat-square" alt="Desktop" /></a>
  <a href="#connect-ai-coding-agents-mcp-cli--python-sdk"><img src="https://img.shields.io/badge/MCP-HTTP_%2B_SSE_%2B_stdio-2563EB?style=flat-square" alt="MCP" /></a>
</p>

<br />

<a href="https://hexwander.github.io/colabhive/">
  <img src="./docs/assets/en/hero-poster.png" width="100%" alt="ColabHive Main Interface" />
</a>

<sub>
  Open Ecosystem: <a href="https://github.com/deepbeepmeep/Wan2GP"><b>WanGP (DeepBeepMeep)</b></a> · <a href="https://github.com/comfyanonymous/ComfyUI"><b>ComfyUI</b></a> · <a href="https://github.com/unslothai/unsloth"><b>Unsloth</b></a> · <a href="https://jupyter.org/"><b>JupyterLab</b></a> · Inspired by <code>sub2api</code> / <code>magpie</code> / <code>cc-switch</code>
</sub>

</div>

---

## ✨ Why ColabHive

Google Colab offers unmatched cloud GPU horsepower (`96GB Blackwell G4`, `A100 80GB`, `H100`, `L4`, and free `T4`), yet driving real engineering workloads through browser tabs is painful — disconnected notebooks, manual file transfers, peak-hour `503` shortages, and zero coordination across local AI agents or lab machines.

**ColabHive puts one local-first GPU control plane on your machine**, unifying all your Google Colab accounts and SSH GPU servers behind a native desktop app, MCP router, CLI, and local OpenAI/Anthropic APIs:

### 1. Unified Hybrid GPU Pool — Google Colab + Lab SSH Servers
- **One pool for every GPU**: Combine Google AI Ultra, Pro+, Pro, Pay-As-You-Go, and Free `T4` accounts with your own **SSH GPU boxes** (RTX 4090/5090, A100/H100 workstations, lab clusters via password, private key, or `~/.ssh`).
- **Smart multi-account operations**: Drag-and-drop priority ordering, per-account SOCKS5/HTTP proxy pinning with self-healing failover, direct GPU-slot selection on multi-GPU SSH servers, and AES-256-GCM encrypted `.chvault` backup & migration.
- **Parallel sharding at zero extra cost**: Split an evaluation or sweep across 4 GPUs from a single local command — 4 GPUs for 1 hour costs the exact same Compute Units as 1 GPU for 4 hours, **4× faster**.

### 2. Official VS Code v2 Async Channel, Multi-Account Browser Bridge & `0ms` Warm-Pool Handoff
- **Official VS Code v2 Async Protocol (`colaboratory.googleapis.com/v1beta/runtimes`)**: Prioritizes Google's official async runtime API with up to **200s server-side allocation waits**, bypassing the legacy `/tun/m/assign` ~30s `503` cutoff for dramatically higher `G4 / A100` hit rates. Automatically initializes 1:1 free GCP quota projects (zero billing, no credit card, CU still billed to each Colab account), and lets any 1 ToS-accepted host (even a paused free Gmail) unlock OAuth-only accounts in 1:1 isolation without browser login.
- **Multi-Account Browser Bridge**: Optional real-browser grab channel using the built-in multi-account Chrome/Edge MV3 extension (1-click export right inside ColabHive) or isolated multi-instance desktop browser profiles. **Google cookies never leave your browser**.
- **Anti-Ban Background Grab Queue (`0 CU` while waiting)**: Occupancy awareness (skips accounts already holding a flagship GPU), automatic A100 80GB High-RAM / 40GB Standard dual-pool alternation, **strict GPU locking with automatic release & retry on silent Google downgrades**, `≥80GB` large-VRAM protection (with 1-click `G4/H100 → A100` fallback unlock), and background orphan-VM reconciliation on canceled or timed-out allocations — persisted across restarts.
- **Keep Hard-Won GPUs Alive**: Flagship GPUs enter a **20-minute warm pool** after finishing (extendable manually up to 6 hours) with silent kernel keepalive. On release, ColabHive scrubs leftover VRAM and stray `nohup` processes and **hands the clean GPU to the next queued job in `0ms`**.

### 3. Multi-Agent MCP Gateway — Zero GPU Collisions Across IDEs
- **8 AI IDEs synced in one click**: Native config injection (with `.bak` backups) for **Claude Code, Codex, Antigravity, Cursor, Gemini CLI, Windsurf, OpenCode, and Claude Desktop** over Streamable HTTP, SSE, and `stdio`.
- **Shared locks & real-time telemetry**: Every agent sees live GPU compute load (`SM%`), VRAM usage, VM lifetime countdowns, and atomic lease holders (`lease_holder`) automatically — no more polling loops, manual coordination, or accidental OOM collisions.

### 4. One Cloud GPU Pool Powers Your Entire Local AI Workstation
- **1-Click Uncensored Open-Weight LLMs**: Deploy flagship community uncensored (Heretic / Abliterated) models — **Qwen4-35B-A3B (`Q4_K_M` & lossless `Q8_0`), Qwen3, Gemma 4, DeepSeek, GLM** — or any `hf.co/...` GGUF URL with `0s` reuse of running GPUs. Exposes local **OpenAI `/v1` (`/v1/chat/completions` & `/v1/responses` with structured reasoning)**, **Anthropic `/v1/messages`**, and **Ollama `/api/chat`** on `127.0.0.1:7860` for **Cherry Studio, SillyTavern, Cursor, and Claude Code**.
- **0ms Local Multimodal Media Studio (Powered by WanGP)**: Opens locally in `0ms` (`40 KB` React vs `23 MB` remote Gradio) while streaming live denoising previews from a headless cloud GPU — **T2I (`7.2s`), I2I, T2V, I2V (`17.2s` hot VRAM), and TTS**. Release the GPU the instant generation finishes while every asset stays permanently on local disk.
- **ComfyUI Desktop Bridge, Unsloth & JupyterLab**: High-speed private tunneling maps isolated localhost ports directly to **official ComfyUI Desktop** and **Krita** (zero ngrok, zero local VRAM), alongside **Unsloth** zero-code fine-tuning, tokenless 1-click **JupyterLab**, extensible community plugins, and zero-PII **2× Retina Compute Savings Posters**.

---

## ⚡ Single-File Download & Quickstart

ColabHive packages the **control plane, Web UI, native desktop/tray shell, app icons, and Chrome/Edge Browser Bridge extension** inside **a single standalone executable** — no zip extraction, no sidecar folders, no runtime dependencies.

### Windows — Download 1 `.exe`, Double-Click & Run
1. Grab **`ColabHive_Windows_amd64.exe`** (or **`ColabHive_Windows_arm64.exe`**) from [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest).
2. Double-click to launch immediately (native frameless window + system tray; browser extension exports in 1 click inside **Accounts & Pool → Browser Bridge**).

*(Want CLI tools `colabhive` & `colab` in PATH too? Run the 1-line PowerShell installer:)*
```powershell
irm https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.ps1 | iex
```

### macOS — Download 1 File & Launch (Apple Silicon & Intel)
- **GUI Installer (Recommended)**: Download **`ColabHive_macOS_arm64.dmg`** (Apple Silicon) or **`ColabHive_macOS_amd64.dmg`** (Intel) from [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest) and drag `ColabHive.app` to Applications.
- **Standalone Single Binary**: Download **`ColabHive_macOS_arm64`** (or **`ColabHive_macOS_amd64`**) and run directly:
```bash
chmod +x ./ColabHive_macOS_arm64 && ./ColabHive_macOS_arm64
```

*(Want `ColabHive.app` + CLI tools on macOS or Linux in one line?)*
```bash
curl -fsSL https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.sh | sh
```

### Shared Lab / Team Server (Docker + Auto-HTTPS)
```bash
cp .env.cloud.example .env.cloud && chmod 600 .env.cloud
docker compose -f docker-compose.cloud.yml --env-file .env.cloud --profile caddy up -d
```

---

## 🖼️ Inside ColabHive

### 1. 8-IDE Compute Gateway & Multi-GPU Research Workbench (`/router` · `/exp`)
Sync 8 AI IDEs in one click, inspect real GPU compute/VRAM/lock owners on the live topology graph, shard experiments across accounts, flip through background grab tickets in the left-rail card deck, extend warm-pool protection on demand, and auto-reap Linux zombie processes.

<p align="center">
  <img src="./docs/assets/en/router.png" width="100%" alt="8-IDE MCP Compute Gateway and Live Topology" />
</p>

<p align="center">
  <img src="./docs/assets/en/workbench.png" width="100%" alt="Multi-GPU Research Workbench" />
</p>

<br />

### 2. Hybrid GPU Pool, Official VS Code v2 Channel & Browser Bridge (`/pool`)
Manage Google Colab (`AI Ultra / Pro+ / Pro / Free T4`) and lab SSH GPU hosts in one view — with drag-and-drop ordering, per-account proxy failover, encrypted `.chvault` migration, multi-GPU SSH slot picking, **Official VS Code v2 Protocol** (zero-click background activation + 1:1 free quota host delegation for OAuth-only accounts), and **Browser Bridge** (1-click extension export + multi-account real-browser grabber with zero cookie upload).

<p align="center">
  <img src="./docs/assets/en/pool.png" width="100%" alt="Unified Colab and SSH GPU Pool" />
</p>

<br />

### 3. 1-Click Uncensored Open-Weight LLMs (`/apps/llm` · Local `/v1`)
Run **Qwen4-35B-A3B Uncensored (`Q4_K_M` / `Q8_0`), Qwen3, Gemma 4, DeepSeek, GLM**, or any Hugging Face GGUF directly on Colab or SSH GPUs. Full streaming reasoning & tool-calling support across OpenAI Chat, OpenAI Responses, Anthropic Messages, and Ollama protocols on `127.0.0.1:7860`.

<p align="center">
  <img src="./docs/assets/en/llm-deploy.png" width="100%" alt="Uncensored LLM Deployer and Local /v1 API" />
</p>

<br />

### 4. Cloud GPU App Store, ComfyUI Desktop Bridge & Background Queue (`/apps`)
Launch **ComfyUI** (complete Z-Image Turbo / Qwen-Image FP8 / FLUX.2 Dev FP8 bundles bridged over isolated `127.x.y.z:8188` straight into official ComfyUI Desktop & Krita), **Unsloth Studio**, **JupyterLab**, and single-file `colabhive-app.json` plugins — with `0s` live session reuse and `0 CU` background waitlist queuing.

<p align="center">
  <img src="./docs/assets/en/launch-waitlist.png" width="100%" alt="ComfyUI Launch Drawer and Background Grab Queue" />
</p>

<br />

### 5. 0ms Local Multimodal Media Studio (Powered by WanGP) + Local Gallery (`/studio/media`)
Instant local UI paired with a headless cloud GPU engine — live denoising previews across **T2I, I2I, T2V, I2V, and TTS**, permanent local asset vault with lineage tracking, and swappable community UI plugins ([`docs/PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md)).

<p align="center">
  <img src="./docs/assets/en/studio-demo.gif" width="100%" alt="0ms Native Multimodal Media Studio Demo" />
</p>

<br />

### 6. 2× Retina Compute Savings Posters (`/savings` · Zero-PII)
Track real GPU hours, idle auto-stops, and equivalent cloud spend — export 2× Retina PNG summaries with zero personal emails or credentials included.

<p align="center">
  <img src="./docs/assets/en/savings.png" width="100%" alt="Compute Savings Poster Studio" />
</p>

<details>
<summary><b>📸 View More Screens (Compute Observatory <code>/</code> · AI App Store · High-Res Media Studio)</b></summary>

<br />

**Compute Observatory (`/`)**
<p align="center"><img src="./docs/assets/en/overview.png" width="100%" alt="Compute Observatory" /></p>

**Cloud GPU App Store (`/apps`)**
<p align="center"><img src="./docs/assets/en/app-store.png" width="100%" alt="AI App Store" /></p>

**Local Multimodal Media Studio (`/studio/media`)**
<p align="center"><img src="./docs/assets/en/media-studio.png" width="100%" alt="Native Media Studio" /></p>

</details>

---

## 🐝 Native Desktop & System Tray

<table>
  <tr>
    <td width="58%" valign="middle">
      <h3>Always One Click Away — Never Drops Your GPUs</h3>
      <p>
        ColabHive ships as a native frameless desktop app on Windows (Win32 + WebView2) and macOS (Cocoa + WKWebView) with a 4-tab tray / menu bar popover. Closing the window parks silently in the tray while keeping all GPU tunnels, SSH forwards, and grab queues alive.
      </p>
      <ul>
        <li><b><code>Agent · 8 IDEs</code></b>: 1-click config sync with automatic <code>.bak</code> backups — keyless on localhost.</li>
        <li><b><code>Quota</code></b>: Pooled Colab CUs &amp; SSH GPUs translated into real A100 / G4 / L4 runtime hours.</li>
        <li><b><code>VMs</code></b>: Glance at live GPU load, VRAM, lock owners, and jump straight into any terminal.</li>
        <li><b><code>Router</code></b>: Live MCP call feed + Launch at Login.</li>
      </ul>
      <p>👉 <a href="https://hexwander.github.io/colabhive/"><b>Try the interactive 4-tab tray sandbox in your browser →</b></a></p>
    </td>
    <td width="42%" align="center" valign="middle">
      <img src="./docs/assets/en/tray-demo.gif" width="360" alt="ColabHive 4-Tab System Tray Demo" />
    </td>
  </tr>
</table>

---

## 📊 Benchmarks & Architecture

| Workflow | Hardware | Measured | Highlight |
| :--- | :---: | :---: | :--- |
| **Warm Pool → Next Queued Job** | `A100` / `G4` / `L4` / `T4` | **`0 ms`** | Scrubs VRAM & stray `nohup` jobs, then hands off immediately |
| **Local Media Studio Cold Open** | Local React (`40 KB` gzip) | **`0 ms`** | Replaces `23.3 MB` remote Gradio; browse gallery offline anytime |
| **Text-to-Image (`Z-Image NitroFusion2`)** | 96GB Blackwell `G4` | **`7.2 s`** | Live preview + permanent local gallery |
| **Image-to-Video (`LTX-2 Distilled 19B`)** | 96GB Blackwell `G4` | **`17.2 s`** *(hot VRAM)* | One-click gallery → MP4 with exact `8k+1` frames |
| **Speech Synthesis (`Qwen3-TTS`)** | 96GB Blackwell `G4` | **`40.6 s`** *(4s infer)* | Saves WAV locally with inline playback |
| **Comm Tunnel v3** | `A100` / `L4` / `T4` | **5.4× – 9.6× faster** | `/gradio_api/info`: `35.8s → 3.7s`, zero head-of-line stalls |
| **ComfyUI Desktop Bridge** | Free `T4` / `L4` / SSH | **77s boot · `255 ms` API** | Auto 3-piece bundles + WS `101` on local `127.x.y.z:8188` |
| **Unsloth Studio / JupyterLab** | Free `T4` / SSH | **`2.28s` SPA / `41s` boot** | Zero-code GGUF export · 1-click tokenless JupyterLab |

```mermaid
flowchart LR
    subgraph Local["Your Machine / Lab Gateway (Local-First · Single Binary)"]
        AGENTS["Parallel AI Agents (Claude Code · Codex · Antigravity · Cursor)"]
        APPS["Local Tools (Cherry Studio · ComfyUI Desktop · SillyTavern · Workbench)"]
        GW["ColabHive Control Plane\nVS Code v2 Async · Browser Bridge · Lock Sync · 0ms Warm-Pool Handoff"]
    end
    subgraph Pool["Unified GPU Pool"]
        COLAB["Google Colab Accounts (96GB G4 · A100 80GB · H100 · L4 · T4)"]
        SSH["Lab & Self-Hosted SSH GPU Servers (4090 / 5090 / A100 / H100)"]
    end
    AGENTS & APPS --> GW
    GW <==>|"Comm Tunnel v3 / SSH Tunnel"| COLAB & SSH
```

---

## 🔌 Connect AI Coding Agents (MCP), CLI & Python SDK

<details open>
<summary><b>Antigravity / Cursor / Windsurf / Claude Code / Codex / Gemini CLI</b></summary>

```json
{
  "mcpServers": {
    "colabhive": {
      "url": "http://127.0.0.1:7860/mcp"
    }
  }
}
```
*(Claude Code: `claude mcp add --transport http colabhive http://127.0.0.1:7860/mcp` — keyless on localhost; scoped `ch_sk_live_...` keys for shared `--mode cloud` servers.)*

Key multi-agent MCP tools:
- **Zero-CU background queue**: `colab_grab_gpu`, `colab_grab_status`, `colab_grab_cancel` (strict flagship lock on by default, browser-first probing).
- **Clean `0ms` handoff**: `colab_release_gpu`, `colab_lease_renew` (VRAM sanitation + instant transfer to the next queued agent).
- **Explicit provider routing**: `provider` (`colab` / `ssh` / `auto`) with `allow_external_fallback=false` by default so workloads never switch unexpectedly.
</details>

<details>
<summary><b>CLI & Zero-Dependency Python SDK (Parallel Sharded Experiments)</b></summary>

```bash
# Check remaining Colab CUs and live SSH GPUs in one table
colabhive usage --gpu-hours

# Shard an experiment across 4 accounts (4x faster, exact same CU cost)
colabhive run --gpu A100 --shards 4 --strategy waste-zero --experiment eval_4x eval_shard.py
```

```python
from colabhive import ColabHiveClient

client = ColabHiveClient(base_url="http://127.0.0.1:7860")
with client.session(gpu="A100") as sess:
    sess.upload("./sim_config.yaml", "/content/sim_config.yaml")
    print(sess.exec("import torch; print(torch.cuda.get_device_name(0))").stdout)
```
</details>

---

## 📚 Docs & Acknowledgments

- **Documentation**: [`CHANGELOG.md`](./CHANGELOG.md) · [`docs/PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md) · [`docs/PLUGIN_SDK.md`](./docs/PLUGIN_SDK.md) · [`docs/LAUNCH_PLAYBOOK.md`](./docs/LAUNCH_PLAYBOOK.md) · [`SECURITY.md`](./SECURITY.md)
- **Build From Source**: Windows `.\scripts\build-release.ps1` ｜ macOS / Linux `./scripts/build-release.sh`
- **Acknowledgments**: [**WanGP (DeepBeepMeep)**](https://github.com/deepbeepmeep/Wan2GP) (*Powered by WanGP*), [**ComfyUI**](https://github.com/comfyanonymous/ComfyUI), [**Unsloth**](https://github.com/unslothai/unsloth), `google-colab-cli`, `sub2api`, `magpie`, and `cc-switch`.
- **Community**: [**LINUX DO**](https://linux.do/) — Open-source & developer community.

<div align="center">
  <a href="https://star-history.com/#hexwander/colabhive&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date&theme=dark" />
      <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date&theme=light" />
      <img alt="ColabHive Star History" src="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date" width="760" />
    </picture>
  </a>
</div>

## License

Licensed under the [Apache License 2.0](./LICENSE).
