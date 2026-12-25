# Changelog

All notable changes to **ColabHive** will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.5.0] - 2026-12-25

### Added
- **Official VS Code v2 Public API Channel (`colaboratory.googleapis.com/v1beta/runtimes`, `internal/runtime/public_api_v2.go`)**:
  - Full async runtime provisioning (`POST /v1beta/runtimes?requestId=...` + `GET /v1/operations/{id}:wait?timeout=200s`), bypassing `/tun/m/assign`'s ~30s GFE cutoff with 1:1 per-account free GCP Quota Project auto-provisioning (`x-goog-user-project`), 1:1 dedicated host delegation for OAuth-only accounts, zero-click background auto-init on startup & OAuth import, and Account Pool v2 management panel (`PublicAPIV2Panel`).
  - Strict GPU locking & silent-downgrade auto-release + retry across v2 Public API, Browser Bridge, and legacy tunnel, plus dual-channel `ProxyURL` deduplication across `/v1beta/runtimes` and `/tun/m/assignments`, v2 keepalive & token refresh, and gentle 2-way staggered v2 grab sweeps.
- **Anti-Abuse `outcome: 5` Circuit Breaker & Calibrated Safety Budgets (`engine.go`, `grab_queue.go`)**:
  - Parses `outcome: 5` (`DENYLISTED`) and `p: true` (reCAPTCHA) even on HTTP 503 responses, quarantining denylisted accounts persistently in SQLite and pausing CAPTCHA-challenged accounts for 60m.
  - Calibrated per-channel high-tier budgets & positive-jitter backoff (`v2: 30/h · 240/d, 45s→3m`; `legacy /tun/m/assign: 12/h · 60/d, 2m→12m`), 15m post-release cooldown, and boundary orphan-VM reconciliation.

### Fixed & Hardened
- **Runtime & v2 Lifecycle Reliability**: Fixed premature context cancellation before reading v2 HTTP response bodies and 60s `http.Client.Timeout` truncation of 200s `waitOperation`; added detached reconciler for canceled/timed-out v2 LROs so abandoned allocations never leak; strictly separated v2 `DELETE /v1beta/runtimes/{id}` vs legacy `/tun/m/unassign` teardown routing (including `pendingUnassign` sweeps); hardened orphan reclaim with `ProxyURL` dedup & DB-error fail-closed guard; stopped transient v2 token-refresh errors from marking live VMs `LOST`; prevented auto-init from mutating unrelated user GCP projects.
- **Security & Isolation**: Enforced canonical MIME whitelisting + `Content-Security-Policy: sandbox` + `Content-Disposition: attachment` fallback on Plugin Asset Vault `/sdk/v1/assets/{id}/file`; isolated `/api/v1/browser-bridge/ws` handshake rate limiting from loopback control-plane auth limiter; stopped LLM gateway `/v1/messages` pass-through from forwarding control-plane `x-api-key` to remote hosts; hardened SSH `UploadBytes` with unique temp files + remote byte-count verification and removed unsafe `|| rm -rf` fallback from `WipeWorkspace`.
- **Browser Bridge, Desktop, CLI, AppStore & Web UI**: Fixed `AppShell` React Hooks-after-early-return crash under auth gate/lock screen; persisted MV3 extension tab-account bindings in `chrome.storage.session`; aligned `browserhost` `agentStatus` camelCase JSON & fractional VRAM decoding (`79.6`/`95.6` GiB); added macOS `WKUIDelegate` (alert/confirm/file picker) & `NSTerminateLater` clean logout; added Windows GUI startup error dialog + log; fixed `colab exec` non-zero Python error exit codes and `colab exec -c` / `colab run script.py` flag forwarding; prevented oversized AppStore checkpoints from blocking idle GPU shutdown forever; restricted frontend mock fallbacks strictly to `isDemoSiteMode()`, fixed `PublicAPIV2Panel` polling/re-check/host promotion, preserved re-queue VRAM/lock flags, and narrowed CI workflow permissions to least privilege.

## [1.4.0] - 2026-12-21

### Added
- **Standalone Single-File Desktop Binaries (Windows & macOS)**: Embedded the full Web UI (`web/dist`), Chrome/Edge MV3 browser extension (`browser-extension/` with 1-click desktop export & folder reveal), and multi-resolution Windows app icon resources (`.syso`) directly into standalone executables — download and launch a single binary on Windows (`ColabHive_Windows_amd64.exe` / `arm64.exe`) or macOS (`ColabHive_macOS_arm64` / `amd64` + `.dmg`) with zero sidecar directories.
- **Multi-Account Browser Bridge (Real-Browser GPU Grab Channel)**:
  - Companion Chrome/Edge MV3 extension (`v1.2.0`) supporting simultaneous multi-account WebSocket sessions, automatic background Colab tab lifecycle, `?authuser=N` account alignment, and 1-click local connect (cookies never leave the browser; only runtime endpoint and proxy token are returned, with automatic OAuth fallback).
  - Multi-instance desktop CDP browser host (`colabhive browser-host` & Account Pool UI) with isolated per-account Chrome/Edge profiles and live job telemetry (`recent_jobs`).
  - Browser-first queue scheduling prioritizing online Browser Bridge accounts ahead of OAuth-only probes for `G4` / `H100` / `A100`.
- **Uncensored Qwen4-35B-A3B & Manual Warm-Pool Extension**:
  - Verified **Qwen4-35B-A3B Uncensored** (`Q4_K_M` & lossless `Q8_0`) presets in the 1-click LLM catalog with Qwen4 `reasoning_effort` normalization and thinking capability exposure.
  - Manual warm-pool protection extension (`+30m` / `+1h`, up to 6h) via API and Workbench card/header controls, plus 1-click Large-VRAM fallback unlock (`G4 / H100 → A100`) on queued tickets.

### Improved & Fixed
- **High-Tier GPU Grabbing & Dual-Pool Alternation**: Skips accounts already holding a live `G4` / `H100` / `A100` for new high-tier probes, alternates A100 80GB High-RAM and A100 40GB Standard pools on capacity shortages (respecting `min_vram_gb`), hardens `colab-page-agent.js` (`v1.1.0`) against `重新连接` false positives and schema shifts without dropping healthy VMs, and accelerates OAuth VM sync + external VM keepalive takeover.
- **LLM Gateway `/v1/responses` & SSE Reliability**: Normalizes Ollama `/v1/responses` `max_output_tokens` truncation to spec-compliant `response.incomplete` (`reason: "max_output_tokens"`), strips null item statuses, and emits protocol-native error frames (`response.failed` / `error`) if an upstream stream disconnects mid-generation.
- **Account Pool Visibility**: Keeps enabled accounts visible with clear scheduling-count badges (`enabled/total`) and syncs Workbench GPU header counts accurately.

## [1.3.0] - 2026-12-04

### Added
- **Sliding-Window Grab Queue v2 & In-Place Unpin (`internal/runtime/grab_queue.go`, `internal/mcp/grab_lifetime_v12.go`, `GrabQueueRail.tsx`)**:
  - Proxy-interleaved sliding-window multi-account sweeping with adaptive 429/503 backoff, per-GPU-tier concurrency budgeting, zero-collision in-flight pre-dispatch gating, and instant cross-GPU wakeup.
  - Soft Colab `preferred_account` (`strict_account=false` by default in MCP) with automatic full-pool spillover, worker-aware dedup (`name` + `lease_holder`), SQLite grab-queue persistence, shared unlocked warm-pool default for manual grabs, and in-place unpin API (`POST /api/v1/grab-queue/{id}/unpin`, `/unpin-all`) + 1-click **Unpin All** in Workbench.
- **Proxy Pool Automation & Self-Healing Failover (`internal/proxy`, `internal/pool/proxy_failover.go`, `SettingsPage.tsx`)**:
  - Bulk Webshare `.txt` drag-and-drop import (SOCKS5 default), batch real Colab `/tun/m/assignments` probing, regional auto-assign, grab-only proxy mode, and automatic disable + failover to idle healthy spares with live toast alerts.
- **App Store Operations API & New Model Presets (`internal/appstore`, `internal/llmgw`)**:
  - Unified async Operations API (`POST/GET/PATCH /api/v1/operations`), in-ComfyUI direct cloud GPU downloader bridge, FLUX.2 recipe, MiniMax H3 INT8 ConvRot 5-piece preset, and MiniMax-M2.7 Heretic LLM catalog support.

### Fixed & Improved
- **Long-Running GPU Keepalive & Transient Error Immunity (`internal/runtime/watchdog.go`, `jupyter.go`)**:
  - Aligned TFE `/tun/m/<endpoint>/keep-alive/` and added a 3-minute silent Jupyter kernel `pass` heartbeat covering both warm-pool standby GPUs and `BUSY` detached `nohup` training workloads (with automatic 1h runtime proxy token refresh) without mutating `LastExecutionAt`.
  - Prevented transient OAuth/proxy `EOF` and upstream 5xx blips from marking healthy live GPUs `LOST` via single short retry and upstream assignment verification.
- **Scarce GPU Protection & Warm-Pool Handoff (`internal/runtime/warm_pool.go`, `lease.go`, `internal/mcp`)**:
  - Shielded healthy scarce Colab GPUs (`G4`/`H100`/`A100`) from destructive MCP `force_destroy` and duplicate stops; added startup reap grace, 8s active warm-pool queue handoff, TTL extension while compatible tickets probe, and per-account fair-queue matching so other-account pinned tickets never deadlock open warm cards.
  - Fixed `warmPoolMu` self-deadlock on release handoff, `lease_holder` self-lockout across auto-suffixed MCP HTTP clients, ghost-sync dedup, and raised peak-hour `GrabAssignTimeout` (`25s` direct / `30s` proxied).
- **Observatory & Topology Signal-to-Noise (`ObservatoryPage.tsx`, `AppShell.tsx`, `RouterTopologyGraph.tsx`)**:
  - Excluded non-scheduling accounts from Observatory cards, top/sidebar pool rings, quota alerts, and live routing topology so dashboards reflect active schedulable capacity only.

## [1.2.0] - 2026-11-28

### Added
- **Hybrid GPU Cloud — Google Colab + Direct SSH GPU Servers (`internal/sshtunnel`, `internal/pool/providers_v12.go`, `internal/runtime/external_provider.go`)**:
  - Pool both **multi-account Google Colab GPUs** and **self-hosted / rented SSH GPU machines** (RTX 4090/5090, A100/H100 workstations, lab clusters) inside one unified control plane.
  - Full SSH authentication support: password, pasted/uploaded private keys, or local `~/.ssh/*` key discovery & editing; live CPU/GPU/VRAM/RAM/disk telemetry, interactive multi-GPU slot picker (`SSHSlotPicker`), per-GPU reservation ledger, and automatic SSH port forwarding for LLM `/v1`, ComfyUI, and JupyterLab.
  - Zero silent bill-shock: explicit `provider` selection (`colab` / `ssh` / `auto`) with `allow_external_fallback` defaulting to `false`.
- **Async Anti-Ban GPU Grab Queue, Poker-Hand Deck & 0ms Warm-Pool Handoff (`internal/runtime/grab_queue.go`, `warm_pool.go`, `GrabQueueRail.tsx`)**:
  - New non-blocking MCP tools: `colab_grab_gpu`, `colab_grab_status`, `colab_grab_cancel` alongside Workbench UI submission and live detail inspector (`GrabTicketDetailView`).
  - Parallel multi-account polite probing (up to 3 concurrent accounts) at **0 CU burn while waiting**, automatically skipping full or cooling accounts, with anti-starvation priority aging, cross-fleet fair-share round-robin (`Antigravity` / `Orca` / `Claude Code` / `Codex`), and SQLite persistence across restarts.
  - **Scarce GPU Warm-Pool (`warm_pool_scarce_gpus: true`, `20m` default TTL)** + **0ms instant queued handoff**: releasing or force-unlocking an `A100` / `G4` / `H100` (or queued `L4` / `T4`) cleans GPU VRAM and transfers the warm instance immediately to the next compatible grab ticket instead of discarding it back to Google.
  - **Poker-Hand Stacked Card Deck & Compact Scrollable List** in the Workbench rail with crisp top-aligned headers, direct pip jump switching, and live 1s countdowns.
  - **0s Session Reuse** across App Store & LLM Deployer for existing and manually-grabbed GPU sessions.
- **Multi-Agent Exclusive GPU Leases, VRAM Sanitizer & VM Lifetime Guard (`internal/runtime/lease.go`, `lifetime.go`, `internal/mcp/lease_v12.go`)**:
  - New MCP tools: `colab_release_gpu` and `colab_lease_renew` backed by atomic exclusive lease locks (`lease_holder`, `lease_task`) so parallel AI coding agents never collide on the same GPU.
  - Automatic VRAM sanitation (kernel restart + fallback `nvidia-smi` `SIGTERM`/`SIGKILL` sweep even for detached `nohup` workers) before handoff or warm-pool return, plus smart idle/crashed lease auto-reclaim.
  - **Google VM Lifetime Awareness & Flagship Downgrade Guard**: tracks upstream session lifetimes to warn ahead of Google reclamation; `strict_gpu=true` default for flagship GPUs (`A100`/`G4`/`H100`); prioritized **`A100 → G4 → H100 → L4 → T4`** fallback order and **≥80GB Large-VRAM Protection (`A100 → G4 → H100`)**.
- **Account Pool & Topology UX Upgrades (`AccountPoolPage.tsx`, `RouterTopologyGraph.tsx`, `AppShell.tsx`)**:
  - Drag-and-drop custom account card ordering, automatic sinking of paused/non-scheduling accounts to the bottom, toggle to hide non-scheduling accounts, unified concurrency controls with manual override, and `0s` new-account discovery + grab-queue wakeup.
  - Live topology & header status now display real SM% compute load, VRAM usage, warm-pool availability, and lock owner (`🔒 worker · 已锁占用 · 17G`) instead of misleading `Idle` badges during background training; removed legacy Friend Share toggle.

### Performance, Security & Reliability
- **Desktop WebView2 Idle Optimization & Instant Navigation**: Lazy WebView2 initialization, `ICoreWebView2_3.TrySuspend/Resume` when parked in tray, paused hidden animations, singleton 1s clock (`useSharedSecondTick`), SWR page cache (`pageCache.ts`), hover route preloading, and SQLite indexed `ListSessionsFiltered` eliminating N+1 account queries (~100× faster session listing).
- **Multi-Model Cross-Audit Hardening**: Vault AES-256-GCM AAD domain separation + OS file locks (`flock`/Win32 `LockFileEx`), strict SSH host-key & command guardrails, CAS session/lease transitions, loopback peer checks, HTML 503 log auto-sanitization, and non-blocking fast Workbench loading.

## [1.1.0] - 2026-11-25

### Added
- **Plugin Platform v2 & 0ms Native Multimodal Media Studio (`/studio/media`, `internal/pluginhost`, `docs/PLUGIN_PLATFORM_V2.md`)**:
  - Decouples cloud GPU engines from local frontend UIs via a public `/sdk/v1/*` capability bus, **Permanent Local Asset Vault** (`data/assets` with prompt/seed/resolution/lineage `parent_asset_id`), and isolated loopback sandbox origins for swappable third-party UI plugins.
  - Built-in **0ms Native Media Studio** (`40 KB` gzipped React UI vs `23.3 MB` remote Gradio) powered by headless **WanGP (`media.v1`, DeepBeepMeep)** with serial GPU execution queuing, live denoising preview SSE streaming, exact `image_refs` / `image_start` / `8k+1` frame mapping, and dynamic sidebar surfacing (appears when active, pinned, or open).
  - Live-verified across all 5 modalities on 96GB Blackwell G4: **T2I** (`NitroFusion2 Z-Image` in `7.2s`), **I2I** (`FLUX.3 Klein` with lineage), **T2V** (`LTX-2 Distilled 19B`), **I2V** (`17.2s` hot VRAM), and **Audio/TTS** (`Qwen3-TTS VoiceDesign`).
- **5-App Cloud GPU App Store & Comm Tunnel v3 (`/apps`, `internal/appstore`, `internal/commtunnel`)**:
  - **🔓 Uncensored Open-Weight LLM Deployer (`/apps/llm`)**: 1-click deploy Heretic / Abliterated 2026 community models (`Qwen3`, `Gemma 4`, `DeepSeek`, `GLM`) or arbitrary `hf.co/...` GGUF URLs exposing local **OpenAI `/v1`**, **Anthropic `/v1/messages`**, and **Ollama `/api/chat`** for SillyTavern, Cherry Studio, Cursor & Claude Code.
  - **🎨 ComfyUI Pro Node Studio (`comfyui`)**: Real ComfyUI (`v0.46+`) with verified 2026 Comfy-Org weights (`Z-Image Turbo`, `Qwen-Image FP8`, `FLUX.2 Dev FP8`) + custom HF/CivitAI URLs over isolated per-app loopback `127.x.y.z:8188` — connects directly to **official ComfyUI Desktop ("Connect to Server")** and **Krita AI Diffusion** with full WebSocket `/ws` (`HTTP 101`) support and `/content/ComfyUI/output` backup.
  - **🦥 Unsloth Studio Zero-Code Fine-Tuning (`unsloth-studio`)**: Official visual fine-tuning studio (`15.7 KB` SPA, `2.28s` load) with automatic `/content/unsloth_outputs` checkpointing & GGUF export.
  - **📓 JupyterLab Cloud Lab (`jupyterlab`)**: Real PyTorch + CUDA environment with per-instance random token + XSRF protection and **1-click browser & VS Code auto-login** (automatically attaches `/lab?token=...` on `LocalURL` while masking raw tokens in UI badges).
  - **Comm Tunnel v3**: Upgraded Jupyter WS Comm tunnel with `zlib` chunk compression + `384 KB` credit-based flow control, eliminating HTTP/WS head-of-line blocking and cutting remote WebUI latency by **5.4× – 9.6×**.
  - **Live App Rehydration**: Persists running studio metadata across daemon restarts so active cloud GPUs and local bridges reconnect automatically.
- **Safe Polite-Backoff GPU Waitlist Mode, Auto-Fallback & Friendly Shortage Diagnostics (`AppLaunchDrawer`, `friendlyErrors.ts`)**:
  - Added **Safe GPU Waitlist (`queue_retry_enabled`)** to beat Google Colab `HTTP 503 / 412` capacity shortages safely: retries with anti-ban jittered backoff (`15s → 45s`), live 5s countdowns in deploy logs, and instant `0ms` cancel with `0 CU` burned.
  - Added explicit **Auto-Fallback (`auto_fallback`)** toggle (`H100 → G4 → A100 → L4 → T4`) and structured human-readable shortage diagnostics with 1-click waitlist retry across App Store, Launch Drawer, and LLM Deployer.
- **Standalone 2× Retina Compute Savings Poster Studio & Auto-Checkpoint Relay (`/savings`, `internal/checkpoint`)**:
  - Dedicated `/savings` page with honest GPU savings calculations and 1-click 2× Retina HTML5 `<canvas>` PNG export (`Obsidian Gold` & `Warm Alabaster`, 100% PII/email redacted).
  - Immutable per-checkpoint `<checkpointID>/` snapshotting with symlink-proof `os.OpenRoot` local I/O and cross-account preemption resume.
- **Router & Workbench Polish**:
  - Deduplicated legacy `free-opportunistic` strategy card into `free-first` in UI selectors while retaining full backend/CLI/MCP compatibility.
  - Bounded default `GET /api/v1/sessions` payload to **100% active sessions + 50 most recent historical rows** (with `?all=true` / `?limit=N` override) for snappy Workbench loading.

### Security & Reliability
- Hardened `--mode cloud` and protected auth boundaries: scoped `ch_sk_live_...` agent keys verified blocked (`403 Forbidden`) from admin `/api/v1/accounts` while authorized on `/mcp`; isolated per-plugin sandbox origins prevent cross-plugin XSS; strict Hugging Face / CivitAI HTTPS redirect validation prevents SSRF and strips `HF_TOKEN` off-origin.
- Eliminated silent live-mode demo fallbacks across backend and frontend, surfacing genuine upstream errors cleanly while preserving `VITE_DEMO_SITE=1` showcase interactivity.

## [1.0.0] - 2026-11-22

### Added
- **Multi-Account Google Colab Pool & Quota Observatory (`/`, `/pool`)**: Unified pooling across Google AI Ultra (`2,500 CU`), Pro+ (`500 CU`), Pro (`100 CU`), Pay-As-You-Go, and Free Dynamic Window accounts with EWMA GPU-hour equivalence calibration, 4-step headless OAuth2 PKCE, and non-intrusive external VM sync.
- **Waste-Zero Scheduler, Auto-Failover & Tri-Protocol MCP Control Plane (`/router`, `/cfg`)**: `waste-zero`, `max-balance`, `sticky-session`, `round-robin`, and `free-first` routing; `/mcp` Streamable HTTP + SSE + `stdio`; 1-click `cc-switch` style config sync across 8 AI IDEs; scoped `ch_sk_...` agent API keys.
- **Live Experiment Workbench, Sharded Runner & Anti-Zombie Watchdog (`/exp`)**: Parallel $K$-way sharded runs (`colabhive run --gpu G4 --shards N`), live ANSI terminal, inline Matplotlib artifacts, 8s ZMQ keepalive, and `/proc/{pid}/stat` Linux zombie (`Z`) auto-reclamation.
- **Zero-Drive External Contributor Portal (`/contribute/:code`)**: Least-privilege `colaboratory`-only OAuth scope, WebSocket Drive-mount firewall, personal `min_reserve_cu` floor, and 1-click self-service revocation receipts.
- **Native Windows Desktop & System Tray App (`colabhive-desktop.exe`)** + **macOS `ColabHive.app` Menu Bar** + **Drop-in `colab` CLI & Zero-Dependency Python SDK** + **Docker Cloud Server Stack**.

[1.5.0]: https://github.com/hexwander/colabhive/compare/v1.4.0...v1.5.0
[1.4.0]: https://github.com/hexwander/colabhive/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/hexwander/colabhive/compare/v1.2.0...v1.3.0
[1.2.0]: https://github.com/hexwander/colabhive/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/hexwander/colabhive/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/hexwander/colabhive/releases/tag/v1.0.0
