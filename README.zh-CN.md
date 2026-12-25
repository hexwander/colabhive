<div align="center">

<img src="./docs/assets/logo.svg" width="84" height="84" alt="ColabHive Logo" />

# ColabHive

**把多个 Google Colab 账号（`96GB Blackwell G4` / `A100 80GB` / `H100` / `L4` / 免费 `T4`）与你的实验室/自有 SSH 显卡服务器融合成一座本机统一算力网关——告别折腾网页 Notebook，让本地脚本、多个 AI 编程助手（MCP）、科研团队和本地 AI 工具直调云端顶级显卡。**

<p>
  <a href="https://hexwander.github.io/colabhive/"><b>🎮 在线沙盒体验（免安装）</b></a>
  &nbsp;·&nbsp;
  <a href="https://github.com/hexwander/colabhive/releases/latest"><b>⬇️ 单文件桌面版下载 (Win / macOS)</b></a>
  &nbsp;·&nbsp;
  <a href="#核心能力"><b>✨ 核心能力</b></a>
  &nbsp;·&nbsp;
  <a href="#单文件下载与快速上手"><b>⚡ 快速上手</b></a>
  &nbsp;·&nbsp;
  <a href="./docs/PLUGIN_PLATFORM_V2.md"><b>🧩 插件平台</b></a>
  &nbsp;·&nbsp;
  <a href="./README.md"><b>English</b></a>
</p>

<p>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/release-v1.5.0-F59E0B?style=flat-square" alt="v1.5.0" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-10B981?style=flat-square" alt="Apache-2.0" /></a>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/分发形态-单文件免安装直启-0284C7?style=flat-square" alt="单文件免安装直启" /></a>
  <a href="#原生桌面与系统托盘"><img src="https://img.shields.io/badge/Desktop-Windows_托盘_%2B_macOS_菜单栏-18181B?style=flat-square" alt="Desktop" /></a>
  <a href="#接入-ai-编程助手mcp命令行与-python-sdk"><img src="https://img.shields.io/badge/MCP-HTTP_%2B_SSE_%2B_stdio-2563EB?style=flat-square" alt="MCP" /></a>
</p>

<br />

<a href="https://hexwander.github.io/colabhive/">
  <img src="./docs/assets/zh/hero-poster.png" width="100%" alt="ColabHive 主界面展示" />
</a>

<sub>
  生态致谢：<a href="https://github.com/deepbeepmeep/Wan2GP"><b>WanGP (DeepBeepMeep)</b></a> · <a href="https://github.com/comfyanonymous/ComfyUI"><b>ComfyUI</b></a> · <a href="https://github.com/unslothai/unsloth"><b>Unsloth</b></a> · <a href="https://jupyter.org/"><b>JupyterLab</b></a> · 灵感源自 <code>sub2api</code> / <code>magpie</code> / <code>cc-switch</code>
</sub>

</div>

---

## ✨ 核心能力

Google Colab 坐拥性价比极高的顶级云端显卡（`96GB Blackwell G4`、`A100 80GB`、`H100`、`L4` 与免费 `T4`），但在真实工程和科研里直接用网页极度割裂：多号切换繁琐、高峰期手动刷 `503`、页面一断就丢环境，更没法和本机 AI Agent 或实验室显卡机协同。

**ColabHive 将所有云端与本地算力收拢进你电脑里的一个单文件控制平面**，统一提供原生桌面端、MCP 路由、命令行与本地 OpenAI / Anthropic 接口：

### 1. 混合算力池：Google Colab 多账号 + 实验室 SSH 显卡机统一调度
- **一池统管所有显卡**：将 AI Ultra、Pro+、Pro、按量计费和免费 `T4` 账号，与实验室或自购的 **SSH 显卡服务器**（RTX 4090/5090、A100/H100，支持密码、私钥或读取本机 `~/.ssh`）放进同一看板调度。
- **精细化运维能力**：拖拽自定义优先级、每号独立绑定 SOCKS5/HTTP 代理并自动故障切换、多卡 SSH 服务器精确选槽位，支持 AES-256-GCM 加密 `.chvault` 一键备份迁移。
- **多卡并行分片提速**：本地一行命令即可把实验拆到 4 张卡并行跑——4 张卡跑 1 小时与 1 张卡跑 4 小时花费完全相同的额度，**4 倍速出结果**。

### 2. 官方 VS Code v2 异步抢卡、Browser Bridge 与 `0ms` 热池交接
- **官方 VS Code v2 异步抢卡通道（推荐优先）**：接入 Google 官方 `colaboratory.googleapis.com/v1beta/runtimes` 异步建卡协议，支持最长 **200 秒服务端异步等卡**，绕开旧 `/tun/m/assign` 接口约 30 秒必报 `503` 的限制，大幅提升 `G4 / A100` 抢卡成功率。后台自动完成 1 对 1 免费 GCP 配额项目开通（零费用、免绑卡，算力仍完全走各 Colab 账号余额），纯 OAuth 授权号也可借任意 1 个免费 Gmail 宿主免登录 1 对 1 解锁。
- **多账号 Browser Bridge 通道**：同时支持真实登录的 Google Colab 页面通道——桌面端内置多账号 Chrome/Edge 扩展（应用内一键导出，无需另行下载），也可拉起多账号隔离的本地浏览器实例。**Google Cookie 全程留在你自己的浏览器内，绝不上传**。
- **后台防封排队（排队 `0 CU` 消耗）**：自动跳过已持有高配卡的账号、缺卡时在 A100 80GB 大内存与 40GB 标准池间自动交替探测；支持**严格锁卡防静默降级**（Google 偷偷降级成其他卡型时自动退卡重抢）、`≥80GB` 大显存保护（支持一键解锁 `G4/H100 → A100` 互降级），以及取消/超时边界孤儿卡后台自动回收，队列持久化不因重启丢失。
- **好卡保活与 `0ms` 过户**：旗舰卡跑完默认进入 **20 分钟热池保护**（可随时手动续期至 6 小时），搭配静默内核保活防 Google 误回收；释放时自动清干净残留显存与后台 `nohup` 进程，**0 毫秒无缝交接给队列下一位任务**。

### 3. 多 AI Agent 协同网关（MCP）——并发跑实验互不踩脚
- **8 大 AI IDE 一键接入**：自动写入配置并保留 `.bak` 备份，支持 **Claude Code、Codex、Antigravity、Cursor、Gemini CLI、Windsurf、OpenCode、Claude Desktop**（Streamable HTTP / SSE / `stdio`）。
- **原子加锁与全局可见**：每张显卡的实时算力负载（`SM%`）、显存占用、实例寿命倒计时与独占锁持有者实时同步给所有 Agent——彻底告别死循环 `nvidia-smi` 轮询和两个窗口撞在同一张卡双双 OOM。

### 4. 同一个算力池，直接驱动你的本地 AI 工作站
- **一键无审查开源大模型（本地 `/v1` 接口）**：内置社区热门无审查（Heretic / Abliterated）模型——**Qwen4-35B-A3B（`Q4_K_M` 与满血 `Q8_0`）、Qwen3、Gemma 4、DeepSeek、GLM**，也可贴任意 `hf.co/...` GGUF 链接并 0 秒复用已有显卡。在本机 `127.0.0.1:7860` 同时提供 **OpenAI `/v1`（完整支持 `/v1/chat/completions` 与 `/v1/responses` 结构化深度思考）、Anthropic `/v1/messages`、Ollama `/api/chat`**，直接接入 **Cherry Studio、SillyTavern（酒馆）、Cursor 与 Claude Code**。
- **0ms 本地多模态创作台（Powered by WanGP）**：纯本地轻量 React 界面秒开（替代 23 MB 远程卡顿 Gradio），实时流式回传云端去噪预览，完整支持 **文生图（7.2s）、图生图、文生视频、图生视频（17.2s 热显存）和中文 TTS**；出完即释卡省额度，作品永久落盘本地画廊。
- **官方 ComfyUI Desktop 直连、Unsloth 与 JupyterLab**：自研高速私有隧道映射独立本地回环地址，零 ngrok、零本机显存直连官方 **ComfyUI Desktop** 与 **Krita**；同时内置 **Unsloth** 零代码微调、一键免输 Token 的 **JupyterLab**、社区单文件插件以及零隐私脱敏的 **2× 高清省钱账单海报**。

---

## ⚡ 单文件下载与快速上手

ColabHive 已将 **算力控制平面、完整前端界面、原生桌面/托盘外壳、高清应用图标与多账号 Chrome/Edge 浏览器扩展** 全部打包进**单个可执行文件**——下载即用，无需解压，不依赖额外目录。

### Windows —— 下载单个 `.exe`，双击即用
1. 前往 [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest) 下载 **`ColabHive_Windows_amd64.exe`**（ARM64 设备选 **`ColabHive_Windows_arm64.exe`**）。
2. 直接双击启动原生无边框桌面与系统托盘（浏览器扩展可在 **账号与算力池 → Browser Bridge** 一键导出安装）。

*（如果希望同时把 `colabhive` / `colab` 命令行加入 PATH，可用一行 PowerShell 安装：）*
```powershell
irm https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.ps1 | iex
```

### macOS —— 单文件直启或 `.dmg` 拖入应用程序（Apple Silicon & Intel）
- **图形化安装（推荐）**：在 [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest) 下载 **`ColabHive_macOS_arm64.dmg`**（M 系列芯片）或 **`ColabHive_macOS_amd64.dmg`**（Intel），打开拖入 `Applications` 即可。
- **单文件直接运行**：下载 **`ColabHive_macOS_arm64`**（或 **`ColabHive_macOS_amd64`**），赋权后直接启动原生窗口与菜单栏：
```bash
chmod +x ./ColabHive_macOS_arm64 && ./ColabHive_macOS_arm64
```

*（macOS / Linux 一行脚本安装应用与命令行：）*
```bash
curl -fsSL https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.sh | sh
```

### 实验室 / 团队共享服务器部署（Docker + 自动 HTTPS）
```bash
cp .env.cloud.example .env.cloud && chmod 600 .env.cloud
docker compose -f docker-compose.cloud.yml --env-file .env.cloud --profile caddy up -d
```

---

## 🖼️ 界面与核心模块一览

### 1. 8 大 AI 编程助手算力网关 & 多卡科研工作台（`/router` · `/exp`）
一键同步 8 款主流 AI IDE，实时拓扑图直观展示每张卡的负载、显存与锁持有者；工作台支持多卡分片并行、左侧扑克叠牌查看后台抢卡队列、手动续期热池保护、实时终端日志与自动清理僵尸进程。

<p align="center">
  <img src="./docs/assets/zh/router.png" width="100%" alt="AI 编程助手算力网关与拓扑图" />
</p>

<p align="center">
  <img src="./docs/assets/zh/workbench.png" width="100%" alt="多卡并行科研实验工作台" />
</p>

<br />

### 2. 混合算力池、官方 VS Code v2 通道 & Browser Bridge（`/pool`）
同屏管理 Google Colab（AI Ultra / Pro+ / Pro / 免费 T4）与实验室 SSH 显卡机：拖拽排序、独立代理自动容灾、加密 `.chvault` 迁移、SSH 多卡槽位直选，并内置 **VS Code v2 官方新协议面板**（零点击后台自动识别开通 + 免费宿主 1 对 1 免登录解锁纯 OAuth 账号）与 **Browser Bridge**（一键导出多账号扩展或拉起独立浏览器实例，零 Cookie 上传）。

<p align="center">
  <img src="./docs/assets/zh/pool.png" width="100%" alt="混合算力池管理" />
</p>

<br />

### 3. 一键部署无审查开源大模型（`/apps/llm` · 本机 `/v1`）
原生支持 **Qwen4-35B-A3B 无审查旗舰（`Q4_K_M` / `Q8_0`）、Qwen3、Gemma 4、DeepSeek、GLM** 及任意 Hugging Face GGUF，0 秒复用已有显卡会话；在 `127.0.0.1:7860` 完整提供 OpenAI Chat、OpenAI Responses、Anthropic Messages 与 Ollama 流式思考/工具调用接口。

<p align="center">
  <img src="./docs/assets/zh/llm-deploy.png" width="100%" alt="一键部署大模型与本机 /v1 接口" />
</p>

<br />

### 4. AI 应用商店、ComfyUI Desktop 直连 & 后台安全抢卡（`/apps`）
一键拉起 **ComfyUI**（自动配齐 Z-Image Turbo / Qwen-Image FP8 / FLUX.2 Dev FP8 三件套，本地独立回环地址直连官方 ComfyUI Desktop 和 Krita）、**Unsloth 零代码微调**、**JupyterLab 免登**与社区 `colabhive-app.json` 插件，支持 0 秒复用已有会话与 0 消耗后台排队。

<p align="center">
  <img src="./docs/assets/zh/launch-waitlist.png" width="100%" alt="ComfyUI 启动抽屉与后台安全抢卡" />
</p>

<br />

### 5. 0ms 本地多模态创作台（Powered by WanGP）+ 永久本地画廊（`/studio/media`）
本地 React 界面秒开，云端只跑轻量无头引擎并实时流式回传去噪预览，覆盖 **文生图、图生图、文生视频、图生视频与中文 TTS**；作品连同提示词与血缘信息永久保存在本地硬盘，并支持按 [`docs/PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md) 自由扩展社区 UI 插件。

<p align="center">
  <img src="./docs/assets/zh/studio-demo.gif" width="100%" alt="0ms 本地多模态创作台演示" />
</p>

<br />

### 6. 算力省钱账单海报（`/savings` · 零隐私脱敏）
自动汇总累计 GPU 小时数、闲置自动关机省下的额度与折合云厂商账单，一键导出不含任何邮箱与密钥的 2× 高清 PNG 海报。

<p align="center">
  <img src="./docs/assets/zh/savings.png" width="100%" alt="算力省钱账单海报" />
</p>

<details>
<summary><b>📸 展开查看更多界面（算力总览 <code>/</code> · AI 应用商店 · 创作台高清图）</b></summary>

<br />

**算力总览与可用时长折算（`/`）**
<p align="center"><img src="./docs/assets/zh/overview.png" width="100%" alt="算力总览" /></p>

**内置 AI 应用商店（`/apps`）**
<p align="center"><img src="./docs/assets/zh/app-store.png" width="100%" alt="AI 应用商店" /></p>

**本地多模态创作台高清界面（`/studio/media`）**
<p align="center"><img src="./docs/assets/zh/media-studio.png" width="100%" alt="本地多模态创作台" /></p>

</details>

---

## 🐝 原生桌面与系统托盘

<table>
  <tr>
    <td width="58%" valign="middle">
      <h3>常驻托盘，一键即达，关掉窗口也不掉卡</h3>
      <p>
        Windows（Win32 + WebView2）与 macOS（Cocoa + WKWebView）均提供原生无边框主窗口与 4 标签托盘/菜单栏快捷面板。关闭主窗口自动退居托盘，云端显卡隧道、SSH 转发与后台抢卡队列完全不断线。
      </p>
      <ul>
        <li><b><code>Agent · 8 大 IDE</code></b>：一键开关同步配置并自动生成 <code>.bak</code> 备份，本机零密钥即插即用。</li>
        <li><b><code>Quota · 算力池</code></b>：把 Colab 余额和 SSH 显卡汇总成直观的 A100 / G4 / L4 可用小时。</li>
        <li><b><code>VMs · 实时显卡</code></b>：随时看清谁在用卡、显存占了多少，一键跳回对应终端。</li>
        <li><b><code>Router · 实时追踪</code></b>：实时查看各个 Agent 的调用链路，支持开机自启。</li>
      </ul>
      <p>👉 <a href="https://hexwander.github.io/colabhive/"><b>不想安装？点这里直接在浏览器试玩托盘沙盒 →</b></a></p>
    </td>
    <td width="42%" align="center" valign="middle">
      <img src="./docs/assets/zh/tray-demo.gif" width="360" alt="ColabHive 4 标签系统托盘演示" />
    </td>
  </tr>
</table>

---

## 📊 实测数据与系统架构

| 场景 | 实测环境 | 实测结果 | 核心价值 |
| :--- | :---: | :---: | :--- |
| **热池释放 → 下一位排队任务接手** | `A100` / `G4` / `L4` / `T4` | **`0 ms`** | 自动清干净显存与 `nohup` 进程，直接热交接不重排 |
| **本地多模态创作台冷启动** | 本地 React (`40 KB` gzip) | **`0 ms`** | 替代 23.3 MB 远程 Gradio，关了显卡画廊随时看 |
| **文生图 (`Z-Image NitroFusion2`)** | 96GB Blackwell `G4` | **`7.2 秒`** | 实时看去噪过程，出图自动存本地硬盘 |
| **图生视频 (`LTX-2 Distilled 19B`)** | 96GB Blackwell `G4` | **`17.2 秒`** *(热显存)* | 画廊图片一键送去做视频，帧数精准对齐 |
| **中文语音合成 (`Qwen3-TTS`)** | 96GB Blackwell `G4` | **`40.6 秒`** *(推理 4s)* | 自动落盘 WAV，页内直接播 |
| **自研 Comm Tunnel v3** | `A100` / `L4` / `T4` | **提速 5.4× – 9.6×** | `/gradio_api/info` 从 `35.8s` 降到 `3.7s` |
| **ComfyUI Desktop 直连** | 免费 `T4` / `L4` / SSH | **77s 启动 · `255 ms` API** | 自动配齐三件套 + WS 直连本机独立回环地址 |
| **Unsloth / JupyterLab** | 免费 `T4` / SSH | **`2.28s` 首屏 / `41s` 启动** | 零代码微调导 GGUF · JupyterLab 一键免输 Token |

```mermaid
flowchart LR
    subgraph Local["你的电脑 / 实验室网关（本机运行 · 单文件直启）"]
        AGENTS["多个 AI Agent（Claude Code / Codex / Antigravity / Cursor）"]
        APPS["本地客户端（Cherry Studio · ComfyUI Desktop · 酒馆 · 工作台）"]
        GW["ColabHive 控制平面\nVS Code v2 异步抢卡 · Browser Bridge · 独占锁同步 · 0ms 热池交接"]
    end
    subgraph Pool["统一算力池"]
        COLAB["多账号 Google Colab（96G G4 · A100 80GB · H100 · L4 · T4）"]
        SSH["实验室 / 自有 SSH 显卡机（4090 / 5090 / A100 / H100）"]
    end
    AGENTS & APPS --> GW
    GW <==>|"Comm Tunnel v3 / SSH 隧道"| COLAB & SSH
```

---

## 🔌 接入 AI 编程助手（MCP）、命令行与 Python SDK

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
*(Claude Code 一行命令：`claude mcp add --transport http colabhive http://127.0.0.1:7860/mcp`；本机直接用不用配密钥，团队服务器模式支持给每位成员发独立权限的 `ch_sk_live_...` 子密钥。)*

常用多 Agent 协同工具：
- **零消耗后台排队**：`colab_grab_gpu` / `colab_grab_status` / `colab_grab_cancel`（默认锁住旗舰卡型，浏览器通道优先）；
- **干净 `0ms` 过户**：`colab_release_gpu` / `colab_lease_renew`（释放自动清显存，有人在排直接零等待交接）；
- **显式指定算力来源**：通过 `provider`（`colab` / `ssh` / `auto`）控制调度范围，默认不静默切外网付费机。
</details>

<details>
<summary><b>命令行 CLI 与零依赖 Python SDK（多卡分片并行跑实验）</b></summary>

```bash
# 查看手里所有 Colab 账号和 SSH 显卡机还剩多少算力
colabhive usage --gpu-hours

# 跨 4 个账号并行 4× A100 分片跑实验（花同样的额度，4 倍速度出结果）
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

## 📚 文档与致谢

- **详细文档**：[`CHANGELOG.md`](./CHANGELOG.md) · [`docs/PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md) · [`docs/PLUGIN_SDK.md`](./docs/PLUGIN_SDK.md) · [`docs/LAUNCH_PLAYBOOK.md`](./docs/LAUNCH_PLAYBOOK.md) · [`SECURITY.md`](./SECURITY.md)
- **从源码编译**：Windows `.\scripts\build-release.ps1` ｜ macOS / Linux `./scripts/build-release.sh`
- **特别致谢**：[**WanGP (DeepBeepMeep)**](https://github.com/deepbeepmeep/Wan2GP)（*Powered by WanGP*）、[**ComfyUI**](https://github.com/comfyanonymous/ComfyUI)、[**Unsloth**](https://github.com/unslothai/unsloth)、`google-colab-cli`、`sub2api`、`magpie`、`cc-switch`。
- **友情链接与社区**：[**LINUX DO**](https://linux.do/) — 新的理想型技术社区。

<div align="center">
  <a href="https://star-history.com/#hexwander/colabhive&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date&theme=dark" />
      <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date" />
      <img alt="ColabHive Star History" src="https://api.star-history.com/svg?repos=hexwander/colabhive&type=Date" width="760" />
    </picture>
  </a>
</div>

## 开源协议

本项目基于 [Apache License 2.0](./LICENSE) 开源。
