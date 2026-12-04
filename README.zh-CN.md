<div align="center">

<img src="./docs/assets/logo.svg" width="80" height="80" alt="ColabHive Logo" />

# ColabHive

**把 Google Colab 这座全球最强的云端算力平台（`A100 80GB` / `96GB Blackwell G4` / `H100` / `L4` / 免费 `T4`）与你手头的 SSH 显卡服务器直接接入本地主机——告别繁琐难懂的 Colab 网页配置，让本机脚本、多个 AI 编程助手（MCP）、实验室团队和本地 AI 应用一键直调云端大显卡。**

<p>
  <a href="https://hexwander.github.io/colabhive/"><b>🎮 在线沙盒体验（免安装）</b></a>
  &nbsp;·&nbsp;
  <a href="https://github.com/hexwander/colabhive/releases/latest"><b>🖥 下载桌面版 (Win / macOS)</b></a>
  &nbsp;·&nbsp;
  <a href="#colabhive-帮你解决什么问题"><b>✨ 核心场景</b></a>
  &nbsp;·&nbsp;
  <a href="#30-秒安装上手"><b>⚡ 快速安装</b></a>
  &nbsp;·&nbsp;
  <a href="./docs/PLUGIN_PLATFORM_V2.md"><b>🧩 插件平台 v2</b></a>
  &nbsp;·&nbsp;
  <a href="./README.md"><b>English</b></a>
</p>

<p>
  <a href="https://github.com/hexwander/colabhive/releases/latest"><img src="https://img.shields.io/badge/release-v1.3.0-F59E0B?style=flat-square" alt="v1.3.0" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-10B981?style=flat-square" alt="Apache-2.0" /></a>
  <a href="./go.mod"><img src="https://img.shields.io/badge/Go-1.26_单文件运行-0284C7?style=flat-square" alt="Go 1.26" /></a>
  <a href="#原生桌面与系统托盘"><img src="https://img.shields.io/badge/Desktop-Windows_托盘_%2B_macOS_菜单栏-18181B?style=flat-square" alt="Desktop" /></a>
  <a href="#接入-ai-编程助手mcp与命令行"><img src="https://img.shields.io/badge/MCP-HTTP_%2B_SSE_%2B_stdio-2563EB?style=flat-square" alt="MCP" /></a>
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

## ✨ ColabHive 帮你解决什么问题？

Google Colab 是全球最容易拿到顶级显卡（`96GB G4`、`A100 80GB`、`H100`、`L4` 以及大量免费 `T4`）的云端算力平台，但真拿它干活其实很折腾：网页 Notebook 配置繁琐、多账号来回切换麻烦、传大文件费劲、页面一断就丢环境，根本没法顺畅接进本地开发流和 AI Agent。

**ColabHive 就是架在云端显卡与你本机之间的一座统一算力网关**——把多个 Google Colab 账号和实验室/自有 SSH 显卡服务器全部接管进来，变成你本机随手可调的 GPU 算力池：

### 1. 免去折腾 Colab 网页，让本机直接调用谷歌顶级云端显卡
不用再开一堆浏览器标签点来点去，也不用操心账号过期额度、环境断线或抢卡刷 `503`：
- **多号聚合 + 多卡并行分片**：把 AI Ultra、Pro+、Pro 和免费 `T4` 账号合进同一个池子，本地脚本一行命令就能把实验拆到 4 张卡上并行跑（4 张卡跑 1 小时 = 1 张卡跑 4 小时的费用，速度翻 4 倍）；
- **抢到好卡不轻易丢，缺卡自动礼貌排队**：A100 / G4 / H100 默认开启 **20 分钟热池保活**，跑完先热着等你下一轮或直接转给隔壁任务；没卡时后台多账号错峰排队（排队 **0 消耗**、重启也不丢队）；默认锁卡加 **≥80GB 大显存保护（只在 A100 / G4 / H100 间兜底）**，不会偷偷给你换成小显存 T4 跑爆。

### 2. 高校实验室 / 小团队共用几台显卡机，告别“微信群吼排卡”
很多高校实验室一共就几台 4090 / A100 服务器，外加大家各自充了额度的 Colab 账号。以前轮流排卡全靠群里喊“3 号卡谁在用？啥时候空？”——有人跑完忘了停、有人占着卡改代码实际 GPU 负载 0%、凌晨两点卡空出来也没人接上，大量闲置算力白白浪费。

接入 ColabHive 后，把实验室的 **SSH 显卡机**（支持密码、上传/粘贴私钥、直接读本机 `~/.ssh`）和大家的 **Colab 账号**统一放进一个池子调度：看板直接展示每张卡的**真实计算负载、显存占用和当前持有者**；只要前一个人一释放或解锁，系统自动把残留显存和后台 `nohup` 进程清干净，**0 毫秒直接交接给队列里下一位**，把闲置算力用到极致。

### 3. 本机同时开好几个 AI Agent，告别死循环轮询和人肉传话
现在很多人一台电脑同时开着 Claude Code、Codex、Antigravity、Cursor 并行跑多组实验。以前每个 Agent 各干各的，要么写脚本每隔几分钟去 `nvidia-smi` 轮询目标服务器有没有空卡，要么靠你在几个对话框之间人肉传话“别动 2 号卡，隔壁正在训”，一不留神两个 Agent 撞到同一张卡双双 OOM。

现在把所有 Agent 统一接入本机这一个 ColabHive 算力网关（MCP）：**哪张卡被谁锁着、在跑什么任务、还剩多少时长，实时同步给每一个 Agent**，互不踩脚；暂时没卡时 Agent 丢一张后台抢卡单即可继续干别的，卡一腾出来系统自动清完显存秒级派发。

### 4. 同一个算力池，顺手把本地 AI 创作与大模型也打通
跑实验之外，同一个池子里的云端显卡也能直接服务日常 AI 工具：
- **0ms 本地多模态创作台**：纯本地 React 界面秒开，告别 23 MB 远程卡顿 Gradio，支持文生图（7.2s）、图生图、文生视频、图生视频（17.2s 热启）和中文 TTS，出图后立刻释卡，作品永久存在本地硬盘；
- **直连官方 ComfyUI Desktop & 一键无审查大模型 `/v1`**：通过自研高速隧道映射本机独立地址，零 ngrok、零本机显存直连 ComfyUI Desktop / Krita，或一键起无审查开源大模型提供 OpenAI / Anthropic / Ollama 接口接酒馆和 IDE；内置 Unsloth 零代码微调与免输 Token 的 JupyterLab。

---

## 🖼️ 界面与核心功能一览

### 1. 8 大 AI 编程助手算力网关 & 多卡科研工作台（`/router` · `/exp`）

一键同步 **Claude Code、Codex、Antigravity、Cursor、Gemini CLI、Windsurf、OpenCode、Claude Desktop**。拓扑图里一眼看清每张显卡的实时负载、显存与锁持有者；工作台支持多卡分片并行、左侧扑克叠牌查看后台抢卡队列、实时终端日志与每 8 秒自动清理僵尸进程。

<p align="center">
  <img src="./docs/assets/zh/router.png" width="100%" alt="AI 编程助手算力网关与拓扑图" />
</p>

<p align="center">
  <img src="./docs/assets/zh/workbench.png" width="100%" alt="多卡并行科研实验工作台" />
</p>

<br />

### 2. 混合算力池：Colab 多账号 + 实验室 SSH 显卡机（`/pool`）

把手里不同余额的 **Google Colab（AI Ultra / Pro+ / Pro / 免费 T4）** 和 **自有或实验室的 SSH 显卡服务器** 放进同一个页面管理：支持拖拽自定义顺序、停用账号自动沉底并可一键隐藏、每号独立绑定 SOCKS5/HTTP 代理、加密 `.chvault` 一键迁移，也支持直接在界面里挑 SSH 多卡服务器上的具体 GPU 槽位。

<p align="center">
  <img src="./docs/assets/zh/pool.png" width="100%" alt="混合算力池管理" />
</p>

<br />

### 3. 一键部署无审查开源大模型（`/apps/llm` · 本机 `/v1`）

内置热门无审查（Heretic / Abliterated）模型——**Qwen3、Gemma 4、DeepSeek、GLM**，也可以贴任意 `hf.co/...` 的 GGUF 链接，跑在 Colab 或 SSH 显卡机上（支持 0 秒复用已有显卡会话）。启动后在本机 `127.0.0.1:7860` 同时提供 **OpenAI `/v1`、Anthropic `/v1/messages`、Ollama `/api/chat`**，直接接 **SillyTavern（酒馆）、Cherry Studio、Cursor 或 Claude Code**。

<p align="center">
  <img src="./docs/assets/zh/llm-deploy.png" width="100%" alt="一键部署大模型与本机 /v1 接口" />
</p>

<br />

### 4. AI 应用商店、ComfyUI Desktop 直连 & 后台防封抢卡（`/apps`）

一键启动 **ComfyUI（自动拉齐 Z-Image Turbo / Qwen-Image FP8 / FLUX.2 Dev FP8 完整三件套，本地独立回环地址直连官方 ComfyUI Desktop 和 Krita）、Unsloth 零代码微调、JupyterLab 一键免登** 以及单文件 `colabhive-app.json` 社区插件；支持 0 秒复用已有会话、缺卡后台排队（0 消耗）与顺延换卡（`A100 → G4 → H100 → L4 → T4`）。

<p align="center">
  <img src="./docs/assets/zh/launch-waitlist.png" width="100%" alt="ComfyUI 启动抽屉与后台安全抢卡" />
</p>

<br />

### 5. 算力省钱账单海报（`/savings` · 零隐私脱敏）

自动统计累计显卡运行小时、闲置自动关机帮你省下的额度，一键生成不含任何邮箱和密钥的 2× 高清 PNG 账单海报。

<p align="center">
  <img src="./docs/assets/zh/savings.png" width="100%" alt="算力省钱账单海报" />
</p>

<br />

### 6. 0ms 本地多模态创作台（Powered by WanGP）+ 永久本地画廊（`/studio/media`）

前端纯本地运行 0ms 打开，云端只跑轻量无头引擎并实时流式回传去噪预览。96GB G4 实测跑通 **文生图（7.2s）、图生图、文生视频、图生视频（17.2s 热启）和中文 TTS**——出完图立刻关机省额度，作品永久留在你本地硬盘里，还能按 [`PLUGIN_PLATFORM_V2.md`](./docs/PLUGIN_PLATFORM_V2.md) 自由替换社区 UI 插件。

<p align="center">
  <img src="./docs/assets/zh/studio-demo.gif" width="100%" alt="0ms 本地多模态创作台演示" />
</p>

<details>
<summary><b>📸 展开查看更多界面（算力总览 <code>/</code> · AI 应用商店 · 创作台高清图）</b></summary>

<br />

**算力总览与可用时长折算（`/`）**
<p align="center"><img src="./docs/assets/zh/overview.png" width="100%" alt="算力总览" /></p>

**5 大内置 AI 应用商店（`/apps`）**
<p align="center"><img src="./docs/assets/zh/app-store.png" width="100%" alt="AI 应用商店" /></p>

**本地多模态创作台静态高清图（`/studio/media`）**
<p align="center"><img src="./docs/assets/zh/media-studio.png" width="100%" alt="本地多模态创作台" /></p>

</details>

---

## 🐝 原生桌面与系统托盘

<table>
  <tr>
    <td width="58%" valign="middle">
      <h3>常驻托盘，一键即达，关掉窗口也不掉卡</h3>
      <p>
        致敬 <b>Magpie</b> 与 <b>cc-switch</b>，Windows（<code>colabhive-desktop.exe</code>）与 macOS（<code>ColabHive.app</code>）均提供原生无边框窗口与 4 标签系统托盘。关闭主窗口自动退居托盘，云端显卡隧道、SSH 转发与后台抢卡队列完全不断线。
      </p>
      <ul>
        <li><b><code>Agent · 8 大 IDE</code></b>：一键开关自动改配置并保留 <code>.bak</code> 备份，本机零密钥即插即用。</li>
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

## ⚡ 30 秒安装上手

### Windows 原生桌面 + 托盘（一行命令）
```powershell
irm https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.ps1 | iex
```
> 也可以直接去 [**GitHub Releases**](https://github.com/hexwander/colabhive/releases/latest) 下压缩包，解压双击 `colabhive-desktop.exe` 即用。

### macOS (`ColabHive.app` 菜单栏 + CLI) & Linux
```bash
curl -fsSL https://raw.githubusercontent.com/hexwander/colabhive/main/scripts/install.sh | sh
```

### 实验室 / 团队共享服务器部署（Docker + 自动 HTTPS）
```bash
cp .env.cloud.example .env.cloud && chmod 600 .env.cloud
docker compose -f docker-compose.cloud.yml --env-file .env.cloud --profile caddy up -d
```

---

## 📊 实测数据与工作方式

| 场景 | 实测环境 | 实测结果 | 直观体验 |
| :--- | :---: | :---: | :--- |
| **热池释放 → 下一位排队任务接手** | `A100` / `G4` / `L4` / `T4` | **`0 ms`** | 自动清干净显存和 `nohup` 进程，直接热交接不重排 |
| **本地多模态创作台冷启动** | 本地 React (`40 KB` gzip) | **`0 ms`** | 替代 23.3 MB 远程 Gradio，关了显卡画廊随时看 |
| **文生图 (`Z-Image NitroFusion2`)** | 96GB Blackwell `G4` | **`7.2 秒`** | 实时看去噪过程，出图自动存本地硬盘 |
| **图生视频 (`LTX-2 Distilled 19B`)** | 96GB Blackwell `G4` | **`17.2 秒`** *(热显存)* | 画廊图片一键送去做视频，帧数精准对齐 |
| **中文语音合成 (`Qwen3-TTS`)** | 96GB Blackwell `G4` | **`40.6 秒`** *(推理 4s)* | 自动落盘 WAV，页内直接播 |
| **自研 Comm Tunnel v3** | `A100` / `L4` / `T4` | **提速 5.4× – 9.6×** | `/gradio_api/info` 从 `35.8s` 降到 `3.7s` |
| **ComfyUI Desktop 直连** | 免费 `T4` / `L4` / SSH | **77s 启动 · `255 ms` API** | 自动配齐三件套 + WS 直连本机独立回环地址 |
| **Unsloth / JupyterLab** | 免费 `T4` / SSH | **`2.28s` 首屏 / `41s` 启动** | 零代码微调导 GGUF · JupyterLab 一键免输 Token |

```mermaid
flowchart LR
    subgraph Local["你的电脑 / 实验室网关（本机运行，不暴露公网）"]
        AGENTS["多个 AI Agent（Claude Code / Codex / Antigravity / Cursor）"]
        APPS["本地客户端（ComfyUI Desktop · 酒馆 · 浏览器工作台）"]
        GW["ColabHive 算力网关\n统一看卡 · 独占加锁 · 排队抢卡 · 20 分钟热池交接"]
    end
    subgraph Pool["统一算力池"]
        COLAB["多账号 Google Colab（A100 80GB · 96G G4 · H100 · L4 · T4）"]
        SSH["实验室 / 自有 SSH 显卡机（4090 / 5090 / A100 / H100）"]
    end
    AGENTS & APPS --> GW
    GW <==>|"Comm Tunnel v3 / SSH 隧道"| COLAB & SSH
```

---

## 🔌 接入 AI 编程助手（MCP）与命令行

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

常用协同工具：
- 没卡时后台排队：`colab_grab_gpu` / `colab_grab_status` / `colab_grab_cancel`（排队 0 消耗，默认锁住旗舰卡型号）；
- 用完把卡干净交出去：`colab_release_gpu` / `colab_lease_renew`（释放自动清显存，有人在排直接 0ms 过户）；
- 自由指定算力来源：在 `create_runtime` / `colab_session_create` 中传 `provider`（`colab` / `ssh` / `auto`），默认不静默切外网付费机。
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

## 📚 文档、更新日志与致谢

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
