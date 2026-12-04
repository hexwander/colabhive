<div align="center">

<img src="./docs/assets/logo.svg" width="80" height="80" alt="ColabHive Logo" />

# ColabHive

**Connect Google Colab — Google's cloud GPU powerhouse (`A100 80GB`, `96GB Blackwell G4`, `H100`, `L4`, Free `T4`) — together with your lab or self-hosted SSH GPU servers straight into your local machine. Skip tedious Colab web notebooks and let local scripts, parallel AI coding agents (MCP), research teams, and local AI apps call cloud GPUs directly.**

<p>
  <a href="https://hexwander.github.io/colabhive/"><b>🎮 Live Interactive Demo (No Install)</b></a>
  &nbsp;·&nbsp;
  <a href="https://github.com/hexwander/colabhive/releases/latest"><b>🖥 Download Desktop (Win / macOS)</b></a>
  &nbsp;·&nbsp;
  <a href="#what-colabhive-solves"><b>✨ Core Use Cases</b></a>
  &nbsp;·&nbsp;
  <a href="#30-second-quickstart"><b>⚡ Quickstart</b></a>
  &nbsp;·&nbsp;
  <a href="./docs/PLUGIN_PLATFORM_V2.md"><b>🧩 Plugin Platform v2</b></a>
  &nbsp;·&nbsp;
  <a href="./README.zh-CN.md"><b>简体中文</b></a>
</p>

<p>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/release-v1.3.0-F59E0B?style=flat-square" alt="v1.3.0" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-10B981?style=flat-square" alt="Apache-2.0" /></a>
  <a href="./go.mod"><img src="https://img.shields.io/badge/Go-1.26_Single_Binary-0284C7?style=flat-square" alt="Go 1.26" /></a>
  <a href="#native-desktop--system-tray"><img src="https://img.shields.io/badge/Desktop-Windows_Tray_%2B_macOS_Menu_Bar-18181B?style=flat-square" alt="Desktop" /></a>
  <a href="#connect-ai-coding-agents-mcp--clisdk"><img src="https://img.shields.io/badge/MCP-HTTP_%2B_SSE_%2B_stdio-2563EB?style=flat-square" alt="MCP" /></a>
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

## ✨ What ColabHive Solves

Google Colab is one of the easiest places to get serious cloud GPUs (`96GB G4`, `A100 80GB`, `H100`, `L4`, plus free `T4`s), yet using it for real engineering work is painful: juggling browser tabs, tedious Notebook setups, uploading files by hand, dropped sessions, and zero way for local AI coding agents to talk to it directly.

**ColabHive sits between cloud GPUs and your local machine as one unified compute gateway** — pooling your Google Colab accounts and your lab/self-hosted SSH GPU servers into a single GPU pool you can call straight from your terminal, IDE, or AI agents:

### 1. Call Google's Cloud GPUs Straight From Local — Skip the Colab Web UI
No more clicking through Colab tabs, babysitting expiring Compute Units, or fighting `503/412` shortages by hand:
- **Multi-account pooling & parallel sharding**: combine AI Ultra, Pro+, Pro, and free `T4` accounts in one pool; shard an experiment across 4 GPUs from one local command (`4` GPUs for 1 hour costs the exact same CUs as `1` GPU for 4 hours — **4× faster**).
- **Keep hard-won GPUs warm & queue politely when busy**: scarce GPUs (`A100` / `G4` / `H100`) stay warm for **20 minutes by default** after a run finishes so your next experiment — or a waiting task — takes over in `0ms`. When GPUs are out of stock, background queuing probes across accounts at **0 CU burn** (persisted across restarts), while strict locking and **≥80GB Large-VRAM Protection (`A100 / G4 / H100` only)** prevent silent downgrades to a small T4.

### 2. University Labs & Small Teams Sharing a Few GPUs — No More "Who's on GPU #3?" in Group Chat
Most research labs share a handful of 4090 / A100 servers plus everyone's Colab accounts. Taking turns manually is wildly inefficient: people forget to kill finished jobs, hold a GPU at 0% utilization while editing code, or finish at 2 AM while the card sits idle until morning.

Plug both your lab's **SSH GPU servers** (password, private key, or local `~/.ssh` keys) and **Colab accounts** into ColabHive: everyone sees **real GPU compute load, VRAM used, and who holds each lock** at a glance. The moment someone releases or unlocks a card, ColabHive scrubs leftover VRAM and stray `nohup` processes and **hands the warm GPU straight to the next person in queue in 0ms** — zero wasted overnight compute.

### 3. Multiple AI Agents on One Machine — No More Polling Loops or Playing Messenger
When you run Claude Code, Codex, Antigravity, and Cursor in parallel on the same laptop, each agent used to fly blind — running crude `nvidia-smi` polling scripts every few minutes, or relying on *you* to paste messages between chats ("don't touch GPU #2, the other window is training!"). One slip and two agents hit the same GPU and both OOM.

Connect every agent to one local ColabHive gateway over MCP: **live GPU locks, VRAM usage, and VM lifetime are synced across every agent automatically** so nobody collides. If all GPUs are busy, an agent drops a background grab ticket (`0 CU` while waiting) and gets a freshly scrubbed GPU dispatched the instant one opens up.

### 4. One GPU Pool Powers Your Local AI Workstation Too
Beyond experiments, the exact same cloud GPUs drive local AI apps directly:
- **0ms Local Multimodal Media Studio**: opens locally in `0ms` instead of a 23 MB remote Gradio page — T2I (`7.2s`), I2I, T2V, I2V (`17.2s` hot VRAM), and TTS — release the GPU immediately while every artwork stays permanently on local disk.
- **Official ComfyUI Desktop Bridge & Uncensored Local `/v1` LLMs**: fast private tunneling exposes isolated localhost ports directly to ComfyUI Desktop & Krita (no ngrok, zero local VRAM), or deploys open-weight LLMs with OpenAI / Anthropic / Ollama endpoints for SillyTavern, Cherry Studio & IDEs — alongside Unsloth zero-code fine-tuning and tokenless 1-click JupyterLab.

---

## 🖼️ Inside ColabHive

### 1. 8-IDE Compute Gateway & Multi-GPU Research Workbench (`/router` · `/exp`)

One-click config sync for **Claude Code, Codex, Antigravity, Cursor, Gemini CLI, Windsurf, OpenCode, and Claude Desktop**. Inspect real GPU compute/VRAM/lock owners on the live topology graph, shard experiments across accounts, flip through background grab tickets in the left-rail card deck, and reap Linux zombie processes every 8s automatically.

<p align="center">
  <img src="./docs/assets/en/router.png" width="100%" alt="8-IDE MCP Compute Gateway and Live Topology" />
</p>

<p align="center">
  <img src="./docs/assets/en/workbench.png" width="100%" alt="Multi-GPU Research Workbench" />
</p>

<br />

### 2. Unified GPU Pool: Google Colab + Lab SSH Servers (`/pool`)

Manage **Google AI Ultra, Pro+, Pro, Free `T4`** and your own **SSH GPU boxes** in one place — drag-and-drop card ordering, sink or hide paused accounts, pin per-account SOCKS5/HTTP proxies, export encrypted `.chvault` backups, and pick individual GPU slots directly on multi-GPU SSH hosts.

<p align="center">
  <img src="./docs/assets/en/pool.png" width="100%" alt="Unified Colab and SSH GPU Pool" />
</p>

<br />

### 3. 1-Click Uncensored Open-Weight LLMs (`/apps/llm` · Private Local `/v1`)

Deploy popular community uncensored (Heretic / Abliterated) models — **Qwen3, Gemma 4, DeepSeek, GLM** — or paste **any `hf.co/...` GGUF URL** onto Colab or SSH GPUs (with `0s` reuse of running sessions). Exposes local **OpenAI `/v1`**, **Anthropic `/v1/messages`**, and **Ollama `/api/chat`** on `127.0.0.1:7860` for **SillyTavern, Cherry Studio, Cursor & Claude Code**.

<p align="center">
  <img src="./docs/assets/en/llm-deploy.png" width="100%" alt="Uncensored LLM Deployer and Local /v1 API" />
</p>

<br />

### 4. Cloud GPU App Store, ComfyUI Desktop Bridge & Background Grab Queue (`/apps`)

One-click **ComfyUI** (complete 3-piece Z-Image Turbo / Qwen-Image FP8 / FLUX.2 Dev FP8 bundles bridged on isolated `127.x.y.z:8188` straight to official ComfyUI Desktop & Krita), **Unsloth zero-code fine-tuning**, **1-click JupyterLab**, and single-file `colabhive-app.json` plugins — with `0s` live session reuse, polite background queuing (`0 CU` while waiting), and fallback ordering (`A100 → G4 → H100 → L4 → T4`).

<p align="center">
  <img src="./docs/assets/en/launch-waitlist.png" width="100%" alt="ComfyUI Launch Drawer and Background Grab Queue" />
</p>

<br />

### 5. 2× Retina Compute Savings Posters (`/savings` · Zero-PII)

Track actual GPU hours used, idle auto-stops, and equivalent cloud spend — export crisp 2× Retina PNG posters with zero personal emails or tokens included.

<p align="center">
  <img src="./docs/assets/en/savings.png" width="100%" alt="Compute Savings Poster Studio" />
</p>

<br />

### 6. 0ms Local Multimodal Media Studio (Powered by WanGP) + Permanent Local Gallery (`/studio/media`)

Opens in `0ms` locally while streaming live denoising previews from a headless cloud GPU. Verified on 96GB Blackwell G4 across **T2I (7.2s), I2I, T2V, I2V (17.2s hot VRAM), and TTS** — release the cloud GPU the second generation finishes while every output stays permanently on your local disk, with swappable community UI plugins ([`PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md)).

<p align="center">
  <img src="./docs/assets/en/studio-demo.gif" width="100%" alt="0ms Native Multimodal Media Studio Demo" />
</p>

<details>
<summary><b>📸 View More Screens (Compute Observatory <code>/</code> · AI App Store · High-Res Media Studio)</b></summary>

<br />

**Compute Observatory (`/`)**
<p align="center"><img src="./docs/assets/en/overview.png" width="100%" alt="Compute Observatory" /></p>

**5-App Cloud GPU Store (`/apps`)**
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
        Inspired by <b>Magpie</b> and <b>cc-switch</b>, ColabHive ships as a native frameless app on Windows (<code>colabhive-desktop.exe</code>) and macOS (<code>ColabHive.app</code>) with a 4-tab tray popover. Closing the window parks cleanly in the tray without interrupting active GPU tunnels, SSH forwards, or background grab queues.
      </p>
      <ul>
        <li><b><code>Agent · 8 IDEs</code></b>: 1-click config injection with automatic <code>.bak</code> backups — keyless on localhost.</li>
        <li><b><code>Quota</code></b>: Pooled Colab CUs &amp; SSH GPUs translated into real A100 / G4 / L4 runtime hours.</li>
        <li><b><code>VMs</code></b>: Glance at real GPU load, VRAM, lock owners, and jump straight into any terminal.</li>
        <li><b><code>Router</code></b>: Live MCP call feed + Launch at Login.</li>
      </ul>
      <p>👉 <a href="https://hexwander.github.io/colabhive/"><b>Try the 4-tab tray sandbox right in your browser →</b></a></p>
    </td>
    <td width="42%" align="center" valign="middle">
      <img src="./docs/assets/en/tray-demo.gif" width="360" alt="ColabHive 4-Tab System Tray Demo" />
    </td>
  </tr>
</table>

---

## ⚡ 30-Second Quickstart

### Windows Native Desktop + System Tray (1-Liner)
```powershell
irm https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.ps1 | iex
```
> Or grab the Windows zip directly from [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest) and launch `colabhive-desktop.exe`.

### macOS (`ColabHive.app` Menu Bar + CLI) & Linux
```bash
curl -fsSL https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.sh | sh
```

### Shared Lab / Team Server (Docker + Auto-HTTPS)
```bash
cp .env.cloud.example .env.cloud && chmod 600 .env.cloud
docker compose -f docker-compose.cloud.yml --env-file .env.cloud --profile caddy up -d
```

---

## 📊 Benchmarks & How It Fits Together

| Workflow | Hardware | Measured | Why It Matters |
| :--- | :---: | :---: | :--- |
| **Warm Pool → Next Queued Job** | `A100` / `G4` / `L4` / `T4` | **`0 ms`** | Scrubs VRAM & stray `nohup` jobs, then hands off immediately |
| **Local Media Studio Cold Open** | Local React (`40 KB` gzip) | **`0 ms`** | Replaces `23.3 MB` remote Gradio; browse gallery offline anytime |
| **Text-to-Image (`Z-Image NitroFusion2`)** | 96GB Blackwell `G4` | **`7.2 s`** | Live preview + permanent local gallery |
| **Image-to-Video (`LTX-2 Distilled 19B`)** | 96GB Blackwell `G4` | **`17.2 s`** *(hot VRAM)* | One-click gallery → MP4 with exact `8k+1` frames |
| **Speech Synthesis (`Qwen3-TTS`)** | 96GB Blackwell `G4` | **`40.6 s`** *(4s infer)* | Saves WAV locally with inline playback |
| **Comm Tunnel v3** | `A100` / `L4` / `T4` | **5.4× – 9.6× faster** | `/gradio_api/info`: `35.8s → 3.7s`, no head-of-line stalls |
| **ComfyUI Desktop Bridge** | Free `T4` / `L4` / SSH | **77s boot · `255 ms` API** | Auto 3-piece bundles + WS `101` on local `127.x.y.z:8188` |
| **Unsloth Studio / JupyterLab** | Free `T4` / SSH | **`2.28s` SPA / `41s` boot** | Zero-code GGUF export · 1-click tokenless JupyterLab |

```mermaid
flowchart LR
    subgraph Local["Your Laptop / Lab Gateway (Local-First · Zero Public Exposure)"]
        AGENTS["Parallel AI Agents (Claude Code · Codex · Antigravity · Cursor)"]
        APPS["Local Tools (ComfyUI Desktop · SillyTavern · Workbench UI)"]
        GW["ColabHive Compute Gateway\nLive Lock Sync · Background Grab Queue · 20m Warm-Pool Handoff"]
    end
    subgraph Pool["Unified GPU Pool"]
        COLAB["Google Colab Accounts (A100 80GB · 96GB G4 · H100 · L4 · T4)"]
        SSH["Lab & Self-Hosted SSH GPU Servers (4090 / 5090 / A100 / H100)"]
    end
    AGENTS & APPS --> GW
    GW <==>|"Comm Tunnel v3 / SSH Tunnel"| COLAB & SSH
```

---

## 🔌 Connect AI Coding Agents (MCP) & CLI/SDK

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
*(Claude Code: `claude mcp add --transport http colabhive http://127.0.0.1:7860/mcp` — no API key needed locally; scoped `ch_sk_live_...` keys for shared `--mode cloud` servers.)*

Common multi-agent tools:
- Queue in the background at zero CU burn: `colab_grab_gpu`, `colab_grab_status`, `colab_grab_cancel` (strict flagship GPU lock on by default).
- Hand a clean GPU straight to the next agent: `colab_release_gpu`, `colab_lease_renew` (cleans VRAM + `0ms` handoff).
- Pick Colab vs. lab SSH hosts explicitly: `provider` (`colab` / `ssh` / `auto`) with `allow_external_fallback=false` by default so nothing switches unexpectedly.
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

## 📚 Docs, Changelog & Acknowledgments

- **Docs**: [`CHANGELOG.md`](./CHANGELOG.md) · [`docs/PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md) · [`docs/PLUGIN_SDK.md`](./docs/PLUGIN_SDK.md) · [`docs/LAUNCH_PLAYBOOK.md`](./docs/LAUNCH_PLAYBOOK.md) · [`SECURITY.md`](./SECURITY.md)
- **Build From Source**: Windows `.\scripts\build-release.ps1` ｜ macOS / Linux `./scripts/build-release.sh`
- **Acknowledgments**: [**WanGP (DeepBeepMeep)**](https://github.com/deepbeepmeep/Wan2GP) (*Powered by WanGP*), [**ComfyUI**](https://github.com/comfyanonymous/ComfyUI), [**Unsloth**](https://github.com/unslothai/unsloth), `google-colab-cli`, `sub2api`, `magpie`, and `cc-switch`.
- **Community & Friendly Links**: [**LINUX DO**](https://linux.do/) — Open-source & developer community.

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
