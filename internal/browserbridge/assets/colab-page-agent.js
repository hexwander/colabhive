// ColabHive Browser Bridge page agent (MAIN world).
//
// Runs inside https://colab.research.google.com and performs page-authenticated
// runtime allocation through Google's own UI/gRPC flow. It never reads or transmits
// Google cookies: it only returns the allocated runtime endpoint + runtime proxy token
// to the trusted ColabHive host (extension background or desktop CDP host).
//
// DOM automation helpers and failure classification are adapted from
// liraelcelebrate-beep/colab-gpu-grabber (MIT License, v3.1.1), trimmed to the
// minimal, fail-closed allocation flow used by ColabHive.
(() => {
  "use strict";

  const AGENT_KEY = "__colabhivePageAgentV1";
  const VERSION = "1.1.1";
  const prevAgent = window[AGENT_KEY];
  if (prevAgent && prevAgent.version === VERSION) return;
  if (prevAgent) {
    try {
      prevAgent.receive = () => {};
    } catch {}
    if (typeof prevAgent._teardown === "function") {
      try {
        prevAgent._teardown();
      } catch {}
    }
  }

  const WEB_API_KEY = "AIzaSyA2BvntLwNwFthUB4w6_Bhn0cMlVHwyaHc";
  const GRPC_BASE = "https://colab.clients6.google.com/$rpc/google.internal.colab.v1.";
  const HIGH_TIER_RE = /\b(H100|RTX\s*PRO\s*6000|G4|A100)\b|gpu-(?:h100|g4|a100)-/i;
  const KNOWN_GPU_RE = /\b(H100|RTX\s*PRO\s*6000|G4|A100|L4|T4|V100|P100|v6e-\d+|v5e-\d+)\b/i;

  const state = {
    net: {
      userInfo: null,
      assignments: null,
      lastAssignFail: null,
      lastAssignOk: null,
      lastHighTierAssign: null,
      lastResources: null,
      lastBlocked: null,
    },
    guard: { mode: "off", allowedModel: "", allowedModels: [], allowedShape: 0, minVram: 0, at: 0 },
    currentJob: null,
    currentJobStartedAt: 0,
    cancelRequested: false,
    createdByAgent: new Set(),
    baselineAssignmentIds: new Set(),
  };

  // ---------------------------------------------------------------------------
  // Transport (host-injected CDP binding or extension window.postMessage bridge)
  // ---------------------------------------------------------------------------
  function send(msg) {
    try {
      if (typeof window.__colabhiveSend === "function") {
        window.__colabhiveSend(JSON.stringify(msg));
        return true;
      }
    } catch {}
    try {
      window.postMessage({ source: "colabhive-page-agent", payload: msg }, "*");
    } catch {}
    return false;
  }

  function emitProgress(jobId, phase, message, target) {
    send({
      kind: "colabhive_agent_event",
      event: "progress",
      job_id: jobId,
      phase: phase || "",
      message: message || "",
      target: target || "",
    });
  }

  function respond(id, ok, data, error) {
    const msg = { kind: "colabhive_agent_res", id, ok: Boolean(ok) };
    if (ok) msg.data = data;
    else msg.error = error || { code: "page_error", message: "agent command failed" };
    send(msg);
  }

  // ---------------------------------------------------------------------------
  // Small utilities
  // ---------------------------------------------------------------------------
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  function firstNonEmpty(...vals) {
    for (const v of vals) {
      if (v !== undefined && v !== null && String(v).trim() !== "") return String(v).trim();
    }
    return "";
  }

  function normalizeModel(raw) {
    if (!raw) return "";
    const s = String(raw).trim();
    if (/H100/i.test(s)) return "H100";
    if (/\bG4\b|RTX\s*PRO\s*6000/i.test(s)) return "G4";
    if (/A100/i.test(s)) return "A100";
    if (/\bL4\b/i.test(s)) return "L4";
    if (/\bT4\b/i.test(s)) return "T4";
    if (/V100/i.test(s)) return "V100";
    if (/P100/i.test(s)) return "P100";
    if (/v6e/i.test(s)) return "v6e TPU";
    if (/v5e/i.test(s)) return "v5e TPU";
    if (/^CPU$|^cpu-/i.test(s)) return "CPU";
    const idM = s.match(/^(?:gpu|tpu)-([a-z0-9]+)-/i);
    if (idM) return normalizeModel(idM[1]);
    return s;
  }

  function isHighTierModel(raw) {
    return /^(H100|G4|A100)$/i.test(normalizeModel(raw));
  }

  function firstStringIn(val) {
    if (typeof val === "string") return val;
    if (Array.isArray(val)) {
      for (const item of val) {
        const s = firstStringIn(item);
        if (s) return s;
      }
    } else if (val && typeof val === "object") {
      for (const item of Object.values(val)) {
        const s = firstStringIn(item);
        if (s) return s;
      }
    }
    return "";
  }

  function firstNumberIn(val) {
    if (typeof val === "number" && Number.isFinite(val)) return val;
    if (typeof val === "string" && /^\d+(?:\.\d+)?$/.test(val.trim())) return Number(val.trim());
    if (Array.isArray(val)) {
      for (const item of val) {
        const n = firstNumberIn(item);
        if (n > 0) return n;
      }
    } else if (val && typeof val === "object") {
      for (const item of Object.values(val)) {
        const n = firstNumberIn(item);
        if (n > 0) return n;
      }
    }
    return 0;
  }

  function safeParseColabJson(text) {
    if (!text) return null;
    const cleaned = String(text).replace(/^\)\]\}'\s*\n?/, "").trim();
    if (!cleaned.startsWith("[") && !cleaned.startsWith("{")) return null;
    try {
      return JSON.parse(cleaned);
    } catch {
      return null;
    }
  }

  function parseNumericMemoryGiB(val) {
    const n = Number(val);
    if (!Number.isFinite(n) || n <= 0) return 0;
    if (n >= 1e9) return Math.round((n / 1073741824) * 10) / 10;
    if (n >= 1024) return Math.round((n / 1024) * 10) / 10;
    if (n >= 4 && n <= 256) return Math.round(n * 10) / 10;
    return 0;
  }

  function extractGpuVramGiB(gpuObj) {
    if (!gpuObj || typeof gpuObj !== "object") return 0;
    const fields = [
      gpuObj.memoryTotalBytes,
      gpuObj.totalMemoryBytes,
      gpuObj.memory_total_bytes,
      gpuObj.memoryLimitBytes,
      gpuObj.memoryLimit,
      gpuObj.memoryTotal,
      gpuObj.vramBytes,
      gpuObj.vram,
    ];
    for (const f of fields) {
      const gib = parseNumericMemoryGiB(f);
      if (gib >= 8) return gib;
    }
    const name = String(gpuObj.name || "");
    const m = name.match(/\b(96|80|48|40|24|22\.5|16|15)\s*GB\b/i);
    if (m) return parseFloat(m[1]);
    return 0;
  }

  function extractVramFromDomText() {
    try {
      const candidates = [
        document.querySelector("colab-usage-display")?.innerText || "",
        document.querySelector("colab-usage-display")?.shadowRoot?.textContent || "",
        document.querySelector("colab-connect-button")?.innerText || "",
        document.querySelector("colab-connect-button")?.shadowRoot?.textContent || "",
        document.querySelector("colab-status-bar")?.innerText || "",
      ];
      for (const raw of candidates) {
        if (!raw) continue;
        const mRam = raw.match(/GPU\s*(?:RAM|内存|显存)[^/\n]{0,30}\/\s*(\d+(?:\.\d+)?)\s*(?:GB|GiB)/i);
        if (mRam) {
          const val = parseFloat(mRam[1]);
          if (val >= 8 && val <= 256) return val;
        }
        const mModel = raw.match(/A100[^0-9]{0,16}(40|80)\s*GB/i);
        if (mModel) return parseFloat(mModel[1]);
      }
    } catch {}
    return 0;
  }

  function inferVram(accelerator, shape, jobStartedAt) {
    const minAt = Number(jobStartedAt || state.currentJobStartedAt || 0) || 0;
    const res = state.net.lastResources;
    const freshObserved =
      res && Number(res.maxVramGiB || 0) > 0 && (!minAt || Number(res.at || 0) >= minAt)
        ? Math.round(Number(res.maxVramGiB))
        : 0;
    if (freshObserved > 0) return freshObserved;
    if (!minAt) {
      const domObserved = extractVramFromDomText();
      if (domObserved > 0) return Math.round(domObserved);
    }
    const acc = String(accelerator || "").toUpperCase();
    if (acc === "A100") return shape === "high_ram" ? 80 : 40;
    if (acc === "G4") return 96;
    if (acc === "H100") return 80;
    if (acc === "L4") return 24;
    if (acc === "T4") return 16;
    return 0;
  }

  // ---------------------------------------------------------------------------
  // Network interception + strict CreateAssignment guard
  // ---------------------------------------------------------------------------
  function inspectAssignmentBody(body) {
    if (typeof body !== "string" || !body.trim().startsWith("[")) return null;
    try {
      const d = JSON.parse(body);
      if (!Array.isArray(d) || d.length < 7) return null;
      return {
        variant: Number(d[5] || 0),
        model: String(d[6] || "").toUpperCase(),
        shape: Number(d[7] || 0),
      };
    } catch {
      return null;
    }
  }

  function guardReason(url, body) {
    if (!url || !/RuntimeService\/(?:CreateAssignment|GetAssignment)/.test(url)) return null;
    const g = state.guard;
    if (!g || (g.mode !== "grab" && g.mode !== "cooldown") || Date.now() - g.at > 15 * 60 * 1000) return null;
    const info = inspectAssignmentBody(body);
    if (!info) return null;
    if (g.mode === "cooldown") return "cooldown: assignment request blocked by ColabHive";
    const allowedModels =
      Array.isArray(g.allowedModels) && g.allowedModels.length > 0
        ? g.allowedModels.map((m) => String(m || "").toUpperCase()).filter(Boolean)
        : g.allowedModel
          ? [String(g.allowedModel).toUpperCase()]
          : [];
    if (allowedModels.length > 0 && (info.variant !== 1 || !allowedModels.includes(info.model))) {
      return `model_mismatch: requested ${info.model || "variant:" + info.variant}, allowed ${allowedModels.join("/")}`;
    }
    const primaryModel = String(g.allowedModel || "").toUpperCase();
    if (!primaryModel || info.model === primaryModel) {
      if (g.allowedShape && info.shape && info.shape !== g.allowedShape) {
        return `shape_mismatch: requested shape=${info.shape}, allowed shape=${g.allowedShape}`;
      }
    } else if (info.model === "A100" && Number(g.minVram || 0) > 40 && info.shape && info.shape !== 2) {
      return `shape_mismatch: fallback A100 requested shape=${info.shape} (40GB), requires high_ram for min_vram_gb=${g.minVram}`;
    }
    return null;
  }

  function isColabProxyUrl(val) {
    if (typeof val !== "string") return false;
    const s = val.trim();
    return /^https:\/\/[a-z0-9.-]+\.(?:colab\.dev|colab\.googleusercontent\.com)(?:\/|$)/i.test(s);
  }

  function findProxyUrlIn(val) {
    if (typeof val === "string") {
      const s = val.trim();
      if (isColabProxyUrl(s)) return s;
      return "";
    }
    if (Array.isArray(val)) {
      for (const item of val) {
        const hit = findProxyUrlIn(item);
        if (hit) return hit;
      }
    } else if (val && typeof val === "object") {
      for (const item of Object.values(val)) {
        const hit = findProxyUrlIn(item);
        if (hit) return hit;
      }
    }
    return "";
  }

  function isLikelyProxyToken(val, managedId, proxyUrl, strictLen) {
    if (typeof val !== "string") return false;
    const s = val.trim();
    if (!s || s === managedId || s === proxyUrl) return false;
    if (/^https?:\/\//i.test(s) || isColabProxyUrl(s)) return false;
    if (/^\d+(?:\.\d+)?$/.test(s)) return false;
    if (/^(?:gpu|tpu|cpu)-[a-z0-9-]+$/i.test(s)) return false;
    if (/^(?:H100|G4|A100|L4|T4|V100|P100|CPU|GPU|TPU)$/i.test(s)) return false;
    if (/\.{4,}$/.test(s)) return false; // notebook hash suffix
    if (strictLen) {
      return /^eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+/.test(s) || s.length >= 24;
    }
    return s.length >= 3;
  }

  function findProxyTokenIn(val, managedId, proxyUrl, strictLen) {
    if (typeof val === "string") {
      return isLikelyProxyToken(val, managedId, proxyUrl, strictLen) ? val.trim() : "";
    }
    if (Array.isArray(val)) {
      for (const item of val) {
        const hit = findProxyTokenIn(item, managedId, proxyUrl, strictLen);
        if (hit) return hit;
      }
    } else if (val && typeof val === "object") {
      for (const item of Object.values(val)) {
        const hit = findProxyTokenIn(item, managedId, proxyUrl, strictLen);
        if (hit) return hit;
      }
    }
    return "";
  }

  function findTokenExpiryIn(val) {
    if (typeof val === "number" && Number.isFinite(val)) {
      return val >= 60 && val <= 86400 ? Math.floor(val) : 0;
    }
    if (typeof val === "string" && /^\d+$/.test(val.trim())) {
      const n = Number(val.trim());
      return n >= 60 && n <= 86400 ? n : 0;
    }
    if (Array.isArray(val)) {
      for (const item of val) {
        const hit = findTokenExpiryIn(item);
        if (hit > 0) return hit;
      }
    } else if (val && typeof val === "object") {
      for (const item of Object.values(val)) {
        const hit = findTokenExpiryIn(item);
        if (hit > 0) return hit;
      }
    }
    return 0;
  }

  function summarizeRowShape(row) {
    if (!Array.isArray(row)) return typeof row;
    return (
      "len=" +
      row.length +
      ",[" +
      row
        .slice(0, 12)
        .map((v) => {
          if (v === null) return "null";
          if (v === undefined) return "undef";
          if (Array.isArray(v)) return `arr(${v.length})`;
          if (typeof v === "string") {
            if (isColabProxyUrl(v)) return "colab_url";
            if (/^https?:\/\//i.test(v)) return "url";
            return `str(${v.length})`;
          }
          return typeof v;
        })
        .join(",") +
      "]"
    );
  }

  function parseAssignmentRow(row) {
    if (!Array.isArray(row) || typeof row[0] !== "string") return null;
    const managedId = String(row[0]);
    const shapeCode = Number(row[2] || 0);
    const rawModel = String(row[3] || "");
    const model = normalizeModel(rawModel) || normalizeModel(managedId);

    // Search known positions first, then scan the full protobuf array so shifting field
    // indices (e.g. nested RuntimeProxyInfo inside row[4]) never drop a valid GPU.
    let proxyUrl = findProxyUrlIn(row[6]) || findProxyUrlIn(row[4]) || findProxyUrlIn(row);
    if (!proxyUrl) {
      const fallbackUrl = typeof row[6] === "string" ? row[6].trim() : firstStringIn(row[6]).trim();
      if (/^https?:\/\//i.test(fallbackUrl)) proxyUrl = fallbackUrl;
    }

    let proxyToken =
      findProxyTokenIn(row[4], managedId, proxyUrl, false) ||
      findProxyTokenIn(row, managedId, proxyUrl, true) ||
      "";

    const tokenExpiresInSec =
      findTokenExpiryIn(row[5]) ||
      findTokenExpiryIn(row[4]) ||
      findTokenExpiryIn(row[7]) ||
      firstNumberIn(row[5]) ||
      firstNumberIn(row[7]) ||
      3600;
    const shape = shapeCode === 2 || /-hm-/i.test(managedId) ? "high_ram" : "standard";
    return {
      managedId,
      rawModel,
      model,
      shapeCode,
      shape,
      proxyToken,
      proxyUrl,
      tokenExpiresInSec,
      rawShapeDebug: summarizeRowShape(row),
    };
  }

  function parseTunAssignmentsPayload(data) {
    const rawList = Array.isArray(data)
      ? data
      : Array.isArray(data?.assignments)
        ? data.assignments
        : [];
    const out = [];
    for (const item of rawList) {
      if (!item || typeof item !== "object") continue;
      const managedId = String(item.endpoint || item.managedId || "").trim();
      if (!managedId) continue;
      const rawModel = String(item.accelerator || "").trim();
      const model = normalizeModel(rawModel) || normalizeModel(managedId);
      const rawShape = item.machineShape;
      let shapeCode = 1;
      if (
        rawShape === 1 ||
        rawShape === "1" ||
        /high|hm/i.test(String(rawShape || "")) ||
        /-hm-/i.test(managedId)
      ) {
        shapeCode = 2;
      }
      const rpi = item.runtimeProxyInfo && typeof item.runtimeProxyInfo === "object" ? item.runtimeProxyInfo : {};
      const proxyUrl = String(rpi.url || "").trim();
      const proxyToken = String(rpi.token || "").trim();
      const tokenExpiresInSec =
        findTokenExpiryIn(rpi.tokenExpiresInSeconds) || firstNumberIn(rpi.tokenExpiresInSeconds) || 3600;
      const shape = shapeCode === 2 || /-hm-/i.test(managedId) ? "high_ram" : "standard";
      out.push({
        managedId,
        rawModel,
        model,
        shapeCode,
        shape,
        proxyToken,
        proxyUrl,
        tokenExpiresInSec,
        rawShapeDebug: "tun_json",
      });
    }
    return out;
  }

  function observeRpc(url, status, bodyText) {
    if (!url || typeof url !== "string") return;
    try {
      if (url.includes("UserInfoService/GetUserInfo") && status === 200) {
        const d = safeParseColabJson(bodyText);
        if (Array.isArray(d)) {
          const gpuGroup = Array.isArray(d[2])
            ? d[2].find((g) => Array.isArray(g) && g[0] === 1 && Array.isArray(g[1]))
            : null;
          state.net.userInfo = {
            cu: typeof d[1] === "number" ? d[1] : null,
            unlockedGpus: gpuGroup ? gpuGroup[1].map(String) : [],
            burnRate: typeof d[4] === "number" ? d[4] : 0,
            activeCount: typeof d[5] === "number" ? d[5] : 0,
            at: Date.now(),
          };
        }
      } else if (url.includes("RuntimeService/ListAssignments") && status === 200) {
        const d = safeParseColabJson(bodyText);
        const list = Array.isArray(d) && Array.isArray(d[0]) ? d[0] : [];
        state.net.assignments = list.map(parseAssignmentRow).filter(Boolean);
      } else if (/RuntimeService\/(?:CreateAssignment|GetAssignment)/.test(url)) {
        if (url.includes("CreateAssignment") && status >= 400) {
          const codeMatch = bodyText && bodyText.match(/AssignFailure[^\d]*(\d+)/i);
          const snippet = String(bodyText || "").slice(0, 240);
          state.net.lastAssignFail = {
            status,
            code: codeMatch ? Number(codeMatch[1]) : null,
            isRateLimit:
              status === 429 ||
              /rate.?limit|too.?many.?request|resource_exhausted|quota/i.test(snippet),
            isBadRequest: status === 400 && !codeMatch,
            isServerErr: status >= 500,
            snippet,
            at: Date.now(),
          };
        } else if (status === 200) {
          const d = safeParseColabJson(bodyText);
          let entry = null;
          const row = Array.isArray(d) ? (Array.isArray(d[0]) ? d[0] : d) : null;
          if (row && typeof row[0] === "string") {
            entry = parseAssignmentRow(row);
          } else if (bodyText) {
            const m = bodyText.match(/(?:gpu|tpu|cpu)-[a-z0-9-]+/i);
            if (m) {
              entry = {
                managedId: m[0],
                rawModel: "",
                model: normalizeModel(m[0]),
                shapeCode: /-hm-/i.test(m[0]) ? 2 : 1,
                shape: /-hm-/i.test(m[0]) ? "high_ram" : "standard",
                proxyToken: "",
                proxyUrl: "",
                tokenExpiresInSec: 3600,
              };
            }
          }
          if (entry) {
            state.net.lastAssignOk = { ...entry, at: Date.now() };
            if (isHighTierModel(entry.model) || isHighTierModel(entry.managedId)) {
              state.net.lastHighTierAssign = { ...entry, at: Date.now() };
            }
          }
        }
      } else if (url.includes("/api/colab/resources") && status === 200) {
        const d = safeParseColabJson(bodyText);
        if (d && Array.isArray(d.gpus)) {
          const gpus = d.gpus.map((g) => ({
            name: String(g?.name || ""),
            vramGiB: extractGpuVramGiB(g),
            memoryTotalBytes: Number(g?.memoryTotalBytes || g?.totalMemoryBytes || 0) || 0,
            memoryUsedBytes: Number(g?.memoryUsedBytes || g?.usedMemoryBytes || 0) || 0,
          }));
          const maxVramGiB = gpus.reduce((mx, g) => Math.max(mx, g.vramGiB || 0), 0);
          state.net.lastResources = {
            gpuNames: gpus.map((g) => g.name).filter(Boolean),
            gpus,
            maxVramGiB,
            at: Date.now(),
          };
        }
      }
    } catch {}
  }

  const OBSERVE_RE =
    /UserInfoService\/GetUserInfo|RuntimeService\/(?:ListAssignments|CreateAssignment|GetAssignment)|\/api\/colab\/resources/;

  if (!window.__colabhiveOrigFetch && typeof window.fetch === "function") {
    window.__colabhiveOrigFetch = window.fetch;
  }
  if (!window.__colabhiveOrigXhrOpen) {
    window.__colabhiveOrigXhrOpen = XMLHttpRequest.prototype.open;
    window.__colabhiveOrigXhrSend = XMLHttpRequest.prototype.send;
  }

  if (typeof window.__colabhiveOrigFetch === "function") {
    const origFetch = window.__colabhiveOrigFetch;
    window.fetch = function (...args) {
      const req = args[0];
      const url = typeof req === "string" ? req : req?.url || "";
      const init = args[1] || {};
      const blocked = guardReason(url, init.body);
      if (blocked) {
        state.net.lastBlocked = { reason: blocked, at: Date.now() };
        return Promise.reject(new DOMException(blocked, "AbortError"));
      }
      const p = origFetch.apply(this, args);
      if (url && OBSERVE_RE.test(url)) {
        p.then((res) => {
          try {
            res.clone().text().then((txt) => observeRpc(url, res.status, txt)).catch(() => {});
          } catch {}
        }).catch(() => {});
      }
      return p;
    };
  }

  const origOpen = window.__colabhiveOrigXhrOpen;
  const origSend = window.__colabhiveOrigXhrSend;
  XMLHttpRequest.prototype.open = function (method, url, ...rest) {
    this.__colabhiveUrl = typeof url === "string" ? url : "";
    return origOpen.call(this, method, url, ...rest);
  };
  XMLHttpRequest.prototype.send = function (body, ...rest) {
    const blocked = guardReason(this.__colabhiveUrl, body);
    if (blocked) {
      state.net.lastBlocked = { reason: blocked, at: Date.now() };
      try {
        Object.defineProperty(this, "readyState", { configurable: true, get: () => 4 });
        Object.defineProperty(this, "status", { configurable: true, get: () => 0 });
        Object.defineProperty(this, "responseText", { configurable: true, get: () => "" });
        Object.defineProperty(this, "response", { configurable: true, get: () => "" });
      } catch {}
      setTimeout(() => {
        try { this.dispatchEvent(new Event("readystatechange")); } catch {}
        try { this.dispatchEvent(new ProgressEvent("error")); } catch {}
        try { this.dispatchEvent(new ProgressEvent("loadend")); } catch {}
      }, 0);
      return;
    }
    if (this.__colabhiveUrl && OBSERVE_RE.test(this.__colabhiveUrl)) {
      this.addEventListener("load", () => {
        try {
          observeRpc(this.__colabhiveUrl, this.status, typeof this.responseText === "string" ? this.responseText : "");
        } catch {}
      });
    }
    return origSend.call(this, body, ...rest);
  };

  // ---------------------------------------------------------------------------
  // Google page-context gRPC helper (SAPISIDHASH, same cookies, no cookie export)
  // ---------------------------------------------------------------------------
  function getCookie(name) {
    try {
      const prefix = name + "=";
      for (const part of document.cookie.split(";")) {
        const s = part.trim();
        if (s.startsWith(prefix)) return decodeURIComponent(s.slice(prefix.length));
      }
    } catch {}
    return "";
  }

  async function sha1Hex(str) {
    if (!window.crypto?.subtle) throw new Error("crypto.subtle unavailable");
    const buf = await crypto.subtle.digest("SHA-1", new TextEncoder().encode(str));
    return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("");
  }

  function authUser() {
    try {
      const u = new URL(location.href);
      const v = u.searchParams.get("authuser");
      if (v !== null && /^\d+$/.test(v)) return v;
    } catch {}
    return "0";
  }

  async function buildGoogleAuthHeader() {
    const origin = location.origin;
    const ts = Math.floor(Date.now() / 1000);
    const sapisid = getCookie("SAPISID");
    const p1 = getCookie("__Secure-1PAPISID");
    const p3 = getCookie("__Secure-3PAPISID");
    const parts = [];
    if (sapisid) parts.push(`SAPISIDHASH ${ts}_${await sha1Hex(`${ts} ${sapisid} ${origin}`)}`);
    if (p1) parts.push(`SAPISID1PHASH ${ts}_${await sha1Hex(`${ts} ${p1} ${origin}`)}`);
    if (p3) parts.push(`SAPISID3PHASH ${ts}_${await sha1Hex(`${ts} ${p3} ${origin}`)}`);
    if (!parts.length) throw new Error("SAPISID cookie not available");
    return parts.join(" ");
  }

  async function grpcCall(serviceMethod, body) {
    const auth = await buildGoogleAuthHeader();
    const res = await window.__colabhiveOrigFetch(GRPC_BASE + serviceMethod, {
      method: "POST",
      credentials: "include",
      headers: {
        Authorization: auth,
        "Content-Type": "application/json+protobuf",
        "X-User-Agent": "grpc-web-javascript/0.1",
        "X-Goog-Api-Key": WEB_API_KEY,
        "X-Goog-AuthUser": authUser(),
        Origin: location.origin,
        Referer: location.origin + "/",
      },
      body: JSON.stringify(body),
    });
    const text = await res.text();
    const parsed = safeParseColabJson(text);
    return { status: res.status, ok: res.ok, data: parsed, text };
  }

  async function fetchUserInfo() {
    const r = await grpcCall("UserInfoService/GetUserInfo", [null, 1]);
    if (r.status === 401 || r.status === 403) {
      throw { code: "not_logged_in", message: "Colab page is not signed in" };
    }
    if (!r.ok || !Array.isArray(r.data)) {
      throw { code: "page_error", message: `GetUserInfo failed (HTTP ${r.status})` };
    }
    const d = r.data;
    const gpuGroup = Array.isArray(d[2])
      ? d[2].find((g) => Array.isArray(g) && g[0] === 1 && Array.isArray(g[1]))
      : null;
    state.net.userInfo = {
      cu: typeof d[1] === "number" ? d[1] : null,
      unlockedGpus: gpuGroup ? gpuGroup[1].map(String) : [],
      burnRate: typeof d[4] === "number" ? d[4] : 0,
      activeCount: typeof d[5] === "number" ? d[5] : 0,
      at: Date.now(),
    };
    return state.net.userInfo;
  }

  async function fetchAssignments() {
    const r = await grpcCall("RuntimeService/ListAssignments", []);
    if (r.status === 401 || r.status === 403) {
      throw { code: "not_logged_in", message: "Colab page is not signed in" };
    }
    if (!r.ok || !Array.isArray(r.data)) {
      throw { code: "page_error", message: `ListAssignments failed (HTTP ${r.status})` };
    }
    const list = Array.isArray(r.data[0]) ? r.data[0] : [];
    const parsed = list.map(parseAssignmentRow).filter(Boolean);
    state.net.assignments = parsed;
    return parsed;
  }

  async function fetchTunAssignments() {
    if (typeof window.__colabhiveOrigFetch !== "function") return [];
    try {
      const url = `${location.origin}/tun/m/assignments?authuser=${encodeURIComponent(authUser())}`;
      const res = await window.__colabhiveOrigFetch(url, {
        method: "GET",
        credentials: "include",
        headers: {
          Accept: "application/json",
          "X-Colab-Client-Agent": "colab-cli",
        },
      });
      if (res.status === 401 || res.status === 403) {
        throw { code: "not_logged_in", message: "Colab page is not signed in" };
      }
      if (!res.ok) return [];
      const text = await res.text();
      const parsed = parseTunAssignmentsPayload(safeParseColabJson(text));
      if (parsed.length > 0) state.net.assignments = parsed;
      return parsed;
    } catch (e) {
      if (e && e.code === "not_logged_in") throw e;
      return [];
    }
  }

  async function deleteAssignment(endpoint) {
    if (!endpoint || typeof endpoint !== "string") return { ok: false, error: "empty endpoint" };
    try {
      const r = await grpcCall("RuntimeService/DeleteAssignment", [endpoint]);
      if (r.ok) return { ok: true };
      return { ok: false, error: `DeleteAssignment HTTP ${r.status}` };
    } catch (e) {
      return { ok: false, error: e?.message || String(e) };
    }
  }

  // ---------------------------------------------------------------------------
  // Deep shadow-DOM aware DOM helpers (adapted from MIT extension)
  // ---------------------------------------------------------------------------
  function deepAll(sel, root = document, out = []) {
    if (!root) return out;
    if (root.nodeType === 1 && root.shadowRoot) deepAll(sel, root.shadowRoot, out);
    if (root.querySelectorAll) root.querySelectorAll(sel).forEach((e) => out.push(e));
    if (root.querySelectorAll) root.querySelectorAll("*").forEach((e) => e.shadowRoot && deepAll(sel, e.shadowRoot, out));
    return out;
  }

  const parentOf = (el) => el.parentElement || (el.getRootNode && el.getRootNode().host) || null;

  function onScreen(el, minW = 4, minH = 4) {
    if (!el || !el.getBoundingClientRect) return false;
    const r = el.getBoundingClientRect();
    if (r.width < minW || r.height < minH) return false;
    if (r.bottom <= 0 || r.right <= 0 || r.top >= innerHeight || r.left >= innerWidth) return false;
    for (let p = el; p && p.nodeType === 1; p = parentOf(p)) {
      const cs = getComputedStyle(p);
      if (cs.display === "none" || cs.visibility === "hidden" || Number(cs.opacity) < 0.05) return false;
    }
    return true;
  }

  function ownText(el) {
    let t = "";
    for (const n of el.childNodes) if (n.nodeType === 3) t += n.textContent;
    return t.replace(/\s+/g, " ").trim();
  }

  function isHiddenNode(el) {
    if (!el || el.nodeType !== 1) return false;
    if (el.hidden === true || el.hasAttribute?.("hidden") || el.getAttribute?.("aria-hidden") === "true") {
      return true;
    }
    try {
      if (typeof getComputedStyle === "function") {
        const cs = getComputedStyle(el);
        if (cs && (cs.display === "none" || cs.visibility === "hidden" || Number(cs.opacity) < 0.05)) {
          return true;
        }
      }
    } catch {}
    return false;
  }

  function deepVisibleText(root, maxLen = 4000) {
    if (!root) return "";
    let out = "";
    const walk = (n) => {
      if (!n || out.length >= maxLen) return;
      if (n.nodeType === 3) {
        const s = n.textContent.replace(/\s+/g, " ").trim();
        if (s) out += (out ? " " : "") + s;
        return;
      }
      if (n.nodeType !== 1 && n.nodeType !== 11) return;
      if (n.tagName === "STYLE" || n.tagName === "SCRIPT") return;
      if (n.nodeType === 1 && isHiddenNode(n)) return;
      if (n.shadowRoot) walk(n.shadowRoot);
      for (const c of n.childNodes) walk(c);
    };
    walk(root);
    return out;
  }

  function deepText(root, maxLen = 4000) {
    if (!root) return "";
    let out = "";
    const walk = (n) => {
      if (!n || out.length >= maxLen) return;
      if (n.nodeType === 3) {
        const s = n.textContent.replace(/\s+/g, " ").trim();
        if (s) out += (out ? " " : "") + s;
        return;
      }
      if (n.nodeType !== 1 && n.nodeType !== 11) return;
      if (n.tagName === "STYLE" || n.tagName === "SCRIPT") return;
      if (n.shadowRoot) walk(n.shadowRoot);
      for (const c of n.childNodes) walk(c);
    };
    walk(root);
    return out;
  }

  const textOf = (el) => deepText(el);
  const BTN_SEL =
    "button, md-text-button, md-filled-button, md-outlined-button, md-icon-button, mwc-button, [role=button], [role=menuitem]";

  function matchControlText(el, re) {
    if (re.test(ownText(el))) return true;
    if (el.matches?.(BTN_SEL)) {
      const t = textOf(el);
      if (t && t.length <= 40 && re.test(t)) return true;
    }
    return false;
  }

  function findIn(root, re) {
    const hits = deepAll("*", root).filter((e) => matchControlText(e, re) && onScreen(e));
    return hits.length ? hits[hits.length - 1] : null;
  }

  function findFirstIn(root, re) {
    const hits = deepAll("*", root).filter((e) => matchControlText(e, re) && onScreen(e));
    return hits.length ? hits[0] : null;
  }

  const find = (re) => findIn(document, re);

  async function waitFind(re, ms = 5000, root = document) {
    for (const end = Date.now() + ms; Date.now() < end; await sleep(220)) {
      const el = findIn(root, re);
      if (el) return el;
    }
    return null;
  }

  function fire(el) {
    if (!el) return;
    const r = el.getBoundingClientRect();
    const o = {
      bubbles: true,
      composed: true,
      cancelable: true,
      view: window,
      clientX: r.left + r.width / 2,
      clientY: r.top + r.height / 2,
    };
    for (const t of ["pointerdown", "mousedown", "pointerup", "mouseup", "click"]) {
      el.dispatchEvent(new (t.startsWith("pointer") ? PointerEvent : MouseEvent)(t, o));
    }
  }

  const clickable = (el) => (el?.closest && el.closest(BTN_SEL)) || el;
  const pressEscape = () =>
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, composed: true }));

  function dialogOf(el) {
    for (let p = el, i = 0; p && i < 40; i++, p = parentOf(p)) {
      if (
        p.matches &&
        p.matches("md-dialog, mwc-dialog, paper-dialog, colab-dialog, colab-sessions-dialog, dialog, [role=dialog], [role=alertdialog]")
      ) {
        return p;
      }
    }
    return null;
  }

  function closeMdDialog(dlg, action = "cancel") {
    if (!dlg) return;
    try {
      if (typeof dlg.close === "function") dlg.close(action);
    } catch {}
  }

  function activeDialogs() {
    const candidates = deepAll("mwc-dialog, md-dialog, paper-dialog, colab-dialog, dialog, [role=dialog], [role=alertdialog]");
    const uniq = [];
    for (const el of candidates) {
      const isOpen =
        el.open === true ||
        el.hasAttribute?.("open") ||
        el.getAttribute?.("aria-hidden") === "false" ||
        el.getAttribute?.("role") === "alertdialog" ||
        el.getAttribute?.("role") === "dialog";
      if (!isOpen || !onScreen(el, 80, 40)) continue;
      if (!uniq.some((u) => u.contains(el) || el.contains(u))) uniq.push(el);
    }
    return uniq;
  }

  function dismissSafe(dlg) {
    if (!dlg) return false;
    const cancelBtn =
      findFirstIn(dlg, /^(取消|关闭|不|否|Cancel|Close|Dismiss|No)$/i) ||
      findIn(dlg, /^(取消|关闭|Cancel|Close|Dismiss)$/i);
    if (cancelBtn) {
      const target = clickable(cancelBtn);
      fire(target);
      setTimeout(() => {
        if (dlg.open !== false) closeMdDialog(dlg, "cancel");
      }, 180);
      return true;
    }
    const dlgText = textOf(dlg);
    if (/没有\s*GPU|不带\s*GPU|不使用\s*GPU|without\s+(a\s+)?gpu/i.test(dlgText)) {
      closeMdDialog(dlg, "cancel");
      pressEscape();
      return true;
    }
    const okBtn = findIn(dlg, /^(知道了|确定|好|OK|Got it)$/i);
    if (okBtn) {
      const target = clickable(okBtn);
      fire(target);
      setTimeout(() => {
        if (dlg.open !== false) closeMdDialog(dlg, "ok");
      }, 180);
      return true;
    }
    closeMdDialog(dlg, "cancel");
    pressEscape();
    return false;
  }

  function confirmWarningDialog(dlg) {
    if (!dlg) return false;
    const okBtn =
      dlg.querySelector?.('md-filled-button[value="ok"], [dialogaction="ok"], [value="ok"]') ||
      findIn(dlg, /^(确定|是|好|OK|Yes)$/i);
    if (okBtn) {
      const target = clickable(okBtn);
      fire(target);
      setTimeout(() => {
        if (dlg.open !== false) closeMdDialog(dlg, "ok");
      }, 180);
      return true;
    }
    return false;
  }

  function blocker() {
    if (
      deepAll('iframe[src*="recaptcha"][src*="bframe"], iframe[title*="challenge" i], iframe[title*="验证"]').some(
        (f) => onScreen(f, 140, 140)
      )
    ) {
      return { kind: "captcha", text: "detected reCAPTCHA challenge" };
    }
    const d = activeDialogs()[0];
    if (!d) return null;
    const text = textOf(d).slice(0, 300);
    if (!text) return null;
    if (/^(更改运行时类型|Change runtime type|正在进行的会话|Active sessions)/i.test(text)) return null;
    if (/captcha|机器人|robot|人机验证|verify you are human/i.test(text)) {
      return { kind: "captcha", text: text.slice(0, 160), el: d };
    }
    if (/启用浏览器通知|browser notifications|在“设置”中启用/i.test(text)) {
      return { kind: "benign_notice", text: text.slice(0, 160), el: d };
    }
    if (
      d.classList?.contains("dismiss-runtime-warning") ||
      /更改运行时属性可能会终止当前会话|Changing runtime attributes may terminate/i.test(text)
    ) {
      return { kind: "runtime_warning", text: text.slice(0, 160), el: d };
    }
    if (/太多有效会话|有效会话过多|too many active sessions|terminate other sessions|管理有效会话/i.test(text)) {
      return { kind: "too_many_sessions", text: text.slice(0, 160), el: d };
    }
    if (/计算单元不足|没有计算单元|out of compute units|insufficient compute units|购买更多计算单元/i.test(text)) {
      return { kind: "quota", text: text.slice(0, 160), el: d };
    }
    if (
      /无法连接到\s*GPU|无法连接.*后端|无法分配后端|cannot connect to gpu|can't connect to gpu|不可用|unavailable|not available|没有可用的|out of capacity|暂缺/i.test(
        text
      )
    ) {
      return { kind: "unavailable", text: text.slice(0, 160), el: d };
    }
    if (/最大时长|最长.*时[长间]|maximum\s+(?:lifetime|duration|session)|reached\s+its\s+maximum|24\s*(?:小时|hours)/i.test(text)) {
      return { kind: "max_lifetime", text: text.slice(0, 160), el: d };
    }
    if (/使用限制|用量限制|usage limit|配额|quota exceeded/i.test(text)) {
      return { kind: "quota", text: text.slice(0, 160), el: d };
    }
    if (/没有活动|inactivity|已断开连接|disconnected/i.test(text)) {
      return { kind: "idle_disconnect", text: text.slice(0, 160), el: d };
    }
    return { kind: "unknown", text: text.slice(0, 160), el: d };
  }

  // ---------------------------------------------------------------------------
  // Colab state helpers
  // ---------------------------------------------------------------------------
  function getConnectButton() {
    return document.querySelector("colab-connect-button");
  }

  function getKernel() {
    const btn = getConnectButton();
    try {
      return btn?.notebook?.getKernel?.() || null;
    } catch {
      return null;
    }
  }

  function connText() {
    const b = getConnectButton();
    if (!b) return "";
    const aria = deepAll("[aria-label], [title], [tooltiptext], [message]", b)
      .map(
        (e) =>
          (e.getAttribute("aria-label") || "") +
          " " +
          (e.getAttribute("title") || "") +
          " " +
          (e.getAttribute("tooltiptext") || "") +
          " " +
          (e.getAttribute("message") || "")
      )
      .join(" ");
    return (deepText(b) + " " + aria).replace(/\s+/g, " ").trim();
  }

  function connBtnVisibleText() {
    const b = getConnectButton();
    return b ? deepVisibleText(b) : "";
  }

  function connState() {
    let st = "unknown";
    const btn = getConnectButton();
    const vis = connBtnVisibleText();
    const full = connText();
    const hasVisibleReconnect =
      /重新连接|Reconnect|点击即可连接|Click to connect|连接到新的运行时|Connect to a new runtime/i.test(vis) &&
      !/磁盘|Disk|RAM.*磁盘|RAM.*Disk/i.test(vis);
    const hasVisibleConnecting = /正在|连接中|Connecting|Allocating|分配|初始化|Initializing/i.test(vis);
    if (hasVisibleReconnect) {
      return "disconnected";
    }
    const raw = btn?.connectState ? String(btn.connectState) : "";
    if (raw === "connected") st = "connected";
    else if (raw === "connecting" || raw === "restarting") st = "connecting";
    else if (raw === "disconnected") st = "disconnected";
    if (st === "unknown") {
      if (!vis && !full) st = "unknown";
      else if (
        /重新连接|Reconnect|点击即可连接|Click to connect|连接到新的运行时|Connect to a new runtime/i.test(full) &&
        !/磁盘|Disk|RAM.*磁盘|RAM.*Disk/i.test(vis)
      ) {
        st = "disconnected";
      } else if (hasVisibleConnecting) st = "connecting";
      else if (
        /磁盘|Disk|已连接到|Connected to/i.test(vis || full) &&
        !/^(重新连接|连接|Reconnect|Connect)\b/i.test(vis) &&
        !/重新连接|Reconnect/i.test(vis)
      ) {
        st = "connected";
      } else if (/连接|Connect/i.test(vis)) st = "disconnected";
    }
    return st;
  }

  function extractModelFromObj(root, maxDepth = 4, seen = new WeakSet()) {
    if (!root || typeof root !== "object" || seen.has(root) || maxDepth < 0) return null;
    seen.add(root);
    const tun = root.tunnelEndpoint && typeof root.tunnelEndpoint === "object" ? root.tunnelEndpoint : root;
    if (
      tun &&
      typeof tun === "object" &&
      (tun.acceleratorModel || tun.managedId || (typeof tun.accelerator === "string" && /^(CPU|GPU|TPU)$/i.test(tun.accelerator)))
    ) {
      return {
        model: String(tun.acceleratorModel || ""),
        accel: String(tun.accelerator || ""),
        shape: String(tun.shape || ""),
        managedId: String(tun.managedId || ""),
      };
    }
    for (const key of ["endpoint", "session", "currentSession", "kernel", "assignment", "runtime", "notebookSettings"]) {
      try {
        if (root[key] && typeof root[key] === "object") {
          const hit = extractModelFromObj(root[key], maxDepth - 1, seen);
          if (hit) return hit;
        }
      } catch {}
    }
    return null;
  }

  function getCurrentEndpointInfo() {
    const btn = getConnectButton();
    const k = getKernel();
    try {
      const ep = k?.getEndpoint?.();
      if (ep) return extractModelFromObj(ep, 1);
      const curSess = k?.getCurrentSession?.();
      if (curSess) return extractModelFromObj(curSess, 2);
      if (k?.runtime) return extractModelFromObj(k.runtime, 2);
      if (btn?.runtime) return extractModelFromObj(btn.runtime, 2);
    } catch {}
    return null;
  }

  function getCurrentModel() {
    const cur = getCurrentEndpointInfo();
    if (cur) {
      if (cur.model) return normalizeModel(cur.model);
      if (cur.managedId) return normalizeModel(cur.managedId);
    }
    const bar = document.querySelector("colab-status-bar")?.innerText || "";
    const m = bar.match(KNOWN_GPU_RE);
    if (m) return normalizeModel(m[1]);
    const ct = connText();
    const m2 = ct.match(KNOWN_GPU_RE);
    if (m2) return normalizeModel(m2[1]);
    return "";
  }

  function detectAccountEmail() {
    try {
      const candidates = [];
      const direct =
        window.colab?.global?.config?.user?.email ||
        window.colab?.global?.user?.email ||
        window.colab?.config?.email ||
        "";
      if (direct) candidates.push(String(direct));
      for (const el of deepAll("[aria-label], [title], [data-email], [email]")) {
        try {
          candidates.push(
            el.getAttribute("aria-label") || "",
            el.getAttribute("title") || "",
            el.getAttribute("data-email") || "",
            el.getAttribute("email") || ""
          );
        } catch {}
      }
      for (const text of candidates) {
        const m = String(text).match(/[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}/i);
        if (m) return m[0];
      }
    } catch {}
    return "";
  }

  function kernelSessionList() {
    const k = getKernel();
    if (!k || typeof k.listNotebookSessions !== "function") return Promise.resolve(null);
    return Promise.resolve()
      .then(() => k.listNotebookSessions())
      .then((list) => (Array.isArray(list) ? list : null))
      .catch(() => null);
  }

  function mapKernelSession(s, curSession, curEndpoint) {
    const tun = s?.tunnelEndpoint || {};
    const accelObj = s?.accelerator && typeof s.accelerator === "object" ? s.accelerator : {};
    const epId = curEndpoint?.managedId || curSession?.tunnelEndpoint?.managedId || "";
    const isCur = Boolean(
      (epId && tun.managedId && epId === tun.managedId) ||
        (curSession && ((s.equals && s.equals(curSession)) || (s.sessionId && curSession.sessionId === s.sessionId)))
    );
    return {
      title: String(s?.title || ""),
      model: normalizeModel(tun.acceleratorModel || accelObj.model || ""),
      accel: String(tun.accelerator || accelObj.display_name || accelObj.name || ""),
      shape: String(tun.shape || ""),
      managedId: String(tun.managedId || ""),
      isCurrent: isCur,
    };
  }

  async function collectActiveHighTierSessions() {
    const out = { known: false, sessions: [], highTier: [] };
    try {
      const list = await fetchAssignments();
      out.known = true;
      out.sessions = list.map((a) => ({
        title: "",
        model: a.model,
        accel: a.rawModel || a.model,
        shape: a.shape,
        managedId: a.managedId,
        isCurrent: false,
      }));
      out.highTier = list.filter((a) => isHighTierModel(a.model) || isHighTierModel(a.managedId));
      return out;
    } catch (e) {
      if (e && e.code === "not_logged_in") throw e;
    }
    const k = getKernel();
    const list = await kernelSessionList();
    if (list) {
      out.known = true;
      const curSess = typeof k?.getCurrentSession === "function" ? k.getCurrentSession() : null;
      const curEp = getCurrentEndpointInfo();
      out.sessions = list.map((s) => mapKernelSession(s, curSess, curEp));
      out.highTier = out.sessions.filter((s) => isHighTierModel(s.model) || isHighTierModel(s.managedId));
      return out;
    }
    return out;
  }

  // ---------------------------------------------------------------------------
  // Runtime type selection + connect click
  // ---------------------------------------------------------------------------
  const TYPE_OPT_RE = {
    H100: /^H100(\s*GPU)?$/i,
    G4: /^(G4(\s*GPU)?|RTX\s*PRO\s*6000.*)$/i,
    A100: /^A100(\s*GPU)?$/i,
    L4: /^L4(\s*GPU)?$/i,
    T4: /^T4(\s*GPU)?$/i,
  };

  async function openRuntimeMenuItem(re) {
    const menu = find(/^(代码执行程序|Runtime|运行时)$/);
    if (!menu) return "runtime menu not found";
    fire(menu);
    const item = await waitFind(re, 3200);
    if (!item) {
      pressEscape();
      return "runtime menu item not found";
    }
    const target = clickable(item);
    if (target.disabled || target.getAttribute?.("aria-disabled") === "true") {
      pressEscape();
      return "runtime menu item disabled";
    }
    fire(target);
    return "ok";
  }

  function abortConnecting() {
    const k = getKernel();
    try {
      k?.disconnect?.(true);
    } catch {}
    try {
      k?.setState?.("connect");
    } catch {}
  }

  function clickConnect() {
    const b = getConnectButton();
    if (!b) return false;
    const inner = b.shadowRoot && b.shadowRoot.querySelector("#connect, colab-toolbar-button, button, [role=button]");
    fire(inner || b);
    return true;
  }

  async function setRuntimeType(type, desiredShape = "hm") {
    if (connState() === "disconnected") {
      const btnVis = connBtnVisibleText();
      const hasHighRam = /高\s*RAM\b|High[\s-]*RAM/i.test(btnVis);
      if (
        (type === "H100" && /\bH100\b/i.test(btnVis)) ||
        (type === "G4" && /\bG4\b/i.test(btnVis)) ||
        (type === "A100" && /\bA100\b/i.test(btnVis) && hasHighRam === (desiredShape === "hm"))
      ) {
        return { status: "ok", skippedDialog: true };
      }
    }

    const r = await openRuntimeMenuItem(/^(更改运行时类型|Change runtime type)$/i);
    if (r !== "ok") return { status: "error", msg: r };

    const opt = await waitFind(TYPE_OPT_RE[type], 5500);
    if (!opt) {
      pressEscape();
      await sleep(300);
      return { status: "locked", msg: `accelerator ${type} is not offered to this account` };
    }

    const dlg = dialogOf(opt) || document;
    let radio = null;
    for (let p = opt, i = 0; p && i < 6; i++, p = parentOf(p)) {
      const cand = p.matches?.("md-radio, mwc-radio, [role=radio], input[type=radio]")
        ? p
        : p.querySelector?.("md-radio, mwc-radio, [role=radio], input[type=radio]");
      if (cand) {
        radio = cand;
        break;
      }
    }
    if (radio && (radio.disabled || radio.getAttribute("aria-disabled") === "true")) {
      dismissSafe(dlg);
      await sleep(300);
      return { status: "locked", msg: `accelerator ${type} is disabled for this account` };
    }

    fire(opt);
    if (radio && !radio.checked && radio.getAttribute("aria-checked") !== "true") {
      fire(radio);
    }
    await sleep(220);

    if (type === "A100") {
      const sw =
        deepAll("md-switch, [role=switch]", dlg)[0] ||
        (() => {
          const hrLabel = findIn(dlg, /^(高\s*RAM|High-RAM)$/i);
          return hrLabel ? parentOf(hrLabel)?.querySelector?.("md-switch, [role=switch], input[type=checkbox]") : null;
        })();
      const wantOn = desiredShape === "hm";
      if (sw) {
        const disabled = Boolean(sw.disabled || sw.getAttribute?.("aria-disabled") === "true");
        if (disabled && wantOn) {
          dismissSafe(dlg);
          await sleep(300);
          return { status: "locked", msg: "A100 High-RAM is disabled for this account" };
        }
        if (!disabled) {
          const isOn = Boolean(
            sw.selected === true ||
              sw.checked === true ||
              sw.hasAttribute?.("selected") ||
              sw.getAttribute?.("aria-checked") === "true"
          );
          if (isOn !== wantOn) {
            fire(sw);
            await sleep(180);
          }
        }
      }
    }

    await sleep(250);
    const saveBtn =
      dlg.querySelector?.('md-filled-button[value="ok"], [dialogaction="ok"]') || findIn(dlg, /^(保存|Save)$/i);
    if (!saveBtn) {
      dismissSafe(dlg);
      return { status: "error", msg: "Save button not found in runtime dialog" };
    }
    fire(clickable(saveBtn));
    await sleep(700);

    for (let k = 0; k < 3; k++) {
      const warn = activeDialogs().find(
        (d) =>
          d.classList?.contains("dismiss-runtime-warning") ||
          /更改运行时属性可能会终止当前会话|Changing runtime attributes/i.test(textOf(d))
      );
      if (!warn) break;
      if (connState() === "disconnected" && !getCurrentEndpointInfo()?.managedId) {
        confirmWarningDialog(warn);
        await sleep(500);
      } else {
        break;
      }
    }
    await sleep(400);
    return { status: "ok" };
  }

  // ---------------------------------------------------------------------------
  // Result helpers
  // ---------------------------------------------------------------------------
  function makeFailed(code, message, retryAfterSec = 0) {
    return {
      status: "failed",
      error_code: code || "page_error",
      error_message: String(message || code || "page error").slice(0, 500),
      retry_after_sec: retryAfterSec > 0 ? Math.floor(retryAfterSec) : 0,
    };
  }

  function makeCancelled(message = "cancelled") {
    return {
      status: "cancelled",
      error_code: "cancelled",
      error_message: String(message).slice(0, 500),
    };
  }

  async function releaseCreatedEndpoint(endpoint) {
    const ep = String(endpoint || "").trim();
    if (!ep || !state.createdByAgent.has(ep)) {
      return { ok: false, error: "endpoint was not created by this browser session" };
    }
    const res = await deleteAssignment(ep);
    if (res.ok) state.createdByAgent.delete(ep);
    return res;
  }

  async function findAssignmentForEndpoint(endpoint, deadline) {
    const ep = String(endpoint || "").trim();
    for (const end = deadline || Date.now() + 5000; Date.now() < end; await sleep(300)) {
      try {
        const list = await fetchAssignments();
        if (ep) {
          const hit = list.find((a) => a.managedId === ep);
          if (hit) return hit;
        }
        const fresh = list.filter((a) => !state.baselineAssignmentIds.has(a.managedId));
        if (!ep && fresh.length === 1) return fresh[0];
      } catch (e) {
        if (e && e.code === "not_logged_in") throw e;
      }
    }
    return null;
  }

  function normalizeAllowedModels(targetAcc, rawAllowed) {
    const out = [];
    const seen = new Set();
    const add = (val) => {
      const m = normalizeModel(val) || String(val || "").toUpperCase().trim();
      if (m && !seen.has(m)) {
        seen.add(m);
        out.push(m);
      }
    };
    add(targetAcc);
    if (Array.isArray(rawAllowed)) {
      for (const item of rawAllowed) add(item);
    }
    return out;
  }

  function mergeAssignmentMeta(primary, fallback) {
    if (!primary) return fallback || null;
    if (!fallback) return primary;
    if (primary.managedId && fallback.managedId && primary.managedId !== fallback.managedId) {
      return primary;
    }
    return {
      ...primary,
      rawModel: primary.rawModel || fallback.rawModel || "",
      model: primary.model || fallback.model || "",
      shape: primary.shape || fallback.shape || "standard",
      proxyUrl: primary.proxyUrl || fallback.proxyUrl || "",
      proxyToken: primary.proxyToken || fallback.proxyToken || "",
      tokenExpiresInSec: primary.tokenExpiresInSec || fallback.tokenExpiresInSec || 3600,
      rawShapeDebug:
        primary.proxyUrl && primary.proxyToken
          ? primary.rawShapeDebug
          : fallback.rawShapeDebug || primary.rawShapeDebug || "",
    };
  }

  function validateAssignment(assignment, targetAcc, targetShape, minVram, allowedModels, jobStartedAt) {
    if (!assignment) return { ok: false, retryable: true, reason: "assignment metadata not found" };
    const allowedList = normalizeAllowedModels(targetAcc, allowedModels);
    const allowedSet = new Set(allowedList);
    const actualAcc = assignment.model ? normalizeModel(assignment.model) : targetAcc;
    if (assignment.model && !allowedSet.has(actualAcc)) {
      return { ok: false, mismatch: true, reason: `allocated ${assignment.model}, expected ${allowedList.join("/")}` };
    }
    if (actualAcc === targetAcc) {
      if (actualAcc === "A100" && assignment.shape !== targetShape) {
        return {
          ok: false,
          mismatch: true,
          reason: `allocated A100 ${assignment.shape}, expected ${targetShape}`,
        };
      }
    } else if (actualAcc === "A100" && minVram > 40 && assignment.shape !== "high_ram") {
      return {
        ok: false,
        mismatch: true,
        reason: `allocated fallback A100 ${assignment.shape} (40GB), but min_vram_gb=${minVram} requested`,
      };
    }
    // G4/H100/L4/T4 use a single fixed machine shape; their endpoint suffix may be "-s-"
    // even though the API-level shape is High-RAM, so do not reject based on row shape code.
    const actualShape = actualAcc === "A100" ? assignment.shape : "high_ram";
    const vram = inferVram(actualAcc, actualShape, jobStartedAt);
    if (minVram > 0 && vram > 0 && vram < minVram - 4) {
      return {
        ok: false,
        mismatch: true,
        reason: `allocated ${vram}GB VRAM but min_vram_gb=${minVram} requested`,
      };
    }
    if (!assignment.proxyUrl || !assignment.proxyToken) {
      return { ok: false, retryable: true, reason: "runtime proxy url/token missing from assignment" };
    }
    return { ok: true, vram, accelerator: actualAcc, shape: actualShape };
  }

  // ---------------------------------------------------------------------------
  // Grab job state machine (one target tier/shape per job; backend controls retries)
  // ---------------------------------------------------------------------------
  async function runGrabJob(cmd) {
    const jobId = String(cmd.job_id || "");
    const targetAcc = String(cmd.accelerator || "").toUpperCase();
    const targetShape = targetAcc === "A100" ? (cmd.machine_shape === "high_ram" ? "high_ram" : "standard") : "high_ram";
    const allowedModels = normalizeAllowedModels(targetAcc, cmd.allowed_accelerators);
    const allowedSet = new Set(allowedModels);
    // Only A100 has selectable standard vs high_ram shapes in CreateAssignment; G4/H100/L4/T4
    // have fixed hardware shapes and must not be rejected if Google's frontend sends shape=1 or 2.
    const rpcShape = targetAcc === "A100" ? (targetShape === "high_ram" ? 2 : 1) : 0;
    const minVram = Math.max(0, Number(cmd.min_vram_gb || 0) || 0);
    const timeoutMs = Math.max(10000, Math.min(300000, (Number(cmd.timeout_sec || 120) || 120) * 1000));
    const jobStartedAt = Date.now();
    const deadline = jobStartedAt + timeoutMs;
    const label = `${targetAcc}${targetAcc === "A100" ? "(" + (targetShape === "high_ram" ? "高RAM" : "标准RAM") + ")" : ""}`;

    state.currentJob = jobId;
    state.currentJobStartedAt = jobStartedAt;
    state.cancelRequested = false;
    state.net.lastAssignFail = null;
    state.net.lastAssignOk = null;
    state.net.lastHighTierAssign = null;
    state.net.lastResources = null;
    state.net.lastBlocked = null;
    state.guard = { mode: "off", allowedModel: "", allowedModels: [], allowedShape: 0, minVram: 0, at: jobStartedAt };

    try {
      if (!targetAcc || !TYPE_OPT_RE[targetAcc]) {
        return makeFailed("unsupported", `unsupported accelerator ${cmd.accelerator || ""}`);
      }
      if (targetAcc === "A100" && targetShape === "high_ram" && minVram > 0 && minVram > 80) {
        return makeFailed("bad_request", `min_vram_gb=${minVram} exceeds A100 capacity`);
      }

      // 1. Wait for the Colab application shell.
      emitProgress(jobId, "checking_page", "waiting for Colab page", label);
      let btn = null;
      for (const end = Math.min(deadline, Date.now() + 25000); Date.now() < end; await sleep(300)) {
        btn = getConnectButton();
        if (btn) break;
      }
      if (!btn) return makeFailed("page_error", "Colab connect button not found (page not ready or not a notebook)");

      // 2. Verify signed-in account + capture baseline assignments (fail closed so pre-existing
      //    user runtimes can never be mistaken for newly created ones and deleted).
      emitProgress(jobId, "checking_account", "checking account and active sessions", label);
      const ui = await fetchUserInfo();
      let baseline = [];
      let baselineKnown = false;
      try {
        baseline = await fetchAssignments();
        baselineKnown = true;
      } catch (e) {
        if (e && e.code === "not_logged_in") throw e;
        return makeFailed(
          "page_error",
          `failed to inspect baseline Colab assignments before grabbing: ${e?.message || String(e)}`
        );
      }
      state.baselineAssignmentIds = new Set(baseline.map((a) => a.managedId));

      // 3. Pre-check active high-tier sessions (Google caps high-tier GPUs at 1/account).
      const active = await collectActiveHighTierSessions();
      if (active.highTier.length > 0) {
        const names = active.highTier.map((s) => s.model || s.managedId).join(",");
        return makeFailed("account_busy", `account already holds an active high-tier GPU session (${names}); refusing to probe`, 0);
      }
      if (!active.known && ui.activeCount > 0) {
        // Best-effort: page has active runtime(s) but we could not classify them; let Google's
        // own concurrency check decide, while keeping the strict CreateAssignment guard active.
      }

      // 4. The page must be disconnected so we never terminate a user's existing runtime.
      //    If authoritative ListAssignments confirmed 0 live VMs on Google, any lingering
      //    "connected" DOM state (e.g. "重新连接 G4 高 RAM") is stale UI and safe to clear.
      let cs = connState();
      if (cs === "connected") {
        if (baselineKnown && baseline.length === 0) {
          abortConnecting();
          for (let i = 0; i < 8 && connState() === "connected"; i++) await sleep(200);
          cs = connState();
        } else {
          const curModel = getCurrentModel();
          if (isHighTierModel(curModel)) {
            return makeFailed("account_busy", `page is already connected to ${curModel}`, 0);
          }
          return makeFailed("page_error", "page is already connected to a runtime; disconnect it before grabbing");
        }
      }
      if (cs === "connecting") {
        abortConnecting();
        for (let i = 0; i < 12 && connState() === "connecting"; i++) await sleep(200);
        if (connState() === "connecting") {
          return makeFailed("page_error", "page is stuck in connecting state");
        }
      }

      if (state.cancelRequested) return makeCancelled();

      // 5. Select the exact runtime type/shape and install the strict request guard.
      emitProgress(jobId, "selecting_runtime", `selecting ${label}`, label);
      const sw = await setRuntimeType(targetAcc, targetShape === "high_ram" ? "hm" : "s");
      if (sw.status === "locked") return makeFailed("not_eligible", sw.msg || `${targetAcc} unavailable`);
      if (sw.status !== "ok") return makeFailed("page_error", sw.msg || "failed to change runtime type");

      if (state.cancelRequested) return makeCancelled();
      state.guard = {
        mode: "grab",
        allowedModel: targetAcc,
        allowedModels,
        allowedShape: rpcShape,
        minVram,
        at: Date.now(),
      };
      const start = Date.now();

      // 6. Trigger the real page Connect button (page generates cookies + recaptcha/botguard tokens).
      if (!clickConnect()) return makeFailed("page_error", "failed to click Colab Connect button");
      emitProgress(jobId, "connecting", `requesting ${label} from Colab`, label);

      let sawConnecting = connState() === "connecting";
      let lastPopupAt = 0;
      let cancelSeenAt = 0;
      let lastReconcileAt = 0;
      let lastPendingProxy = null;

      const tryBuildReady = async (endpointHint) => {
        if (!baselineKnown) {
          return { failed: makeFailed("page_error", "baseline assignments unknown; refusing to claim or delete runtime") };
        }
        let endpoint = String(endpointHint || "").trim();
        if (!endpoint) {
          const cur = getCurrentEndpointInfo();
          endpoint = String(cur?.managedId || "").trim();
        }
        if (!endpoint && state.net.lastAssignOk?.managedId && state.net.lastAssignOk.at >= start) {
          endpoint = String(state.net.lastAssignOk.managedId).trim();
        }
        let assignment = null;
        if (endpoint) {
          assignment = await findAssignmentForEndpoint(endpoint, Date.now() + 2500);
        }
        if (!assignment) {
          assignment = await findAssignmentForEndpoint("", Date.now() + 1500);
          if (assignment) endpoint = assignment.managedId;
        }
        // Merge intercepted CreateAssignment / GetAssignment payload if it belongs to this job.
        if (state.net.lastAssignOk && state.net.lastAssignOk.at >= start) {
          const okEntry = state.net.lastAssignOk;
          if (!assignment && (!endpoint || okEntry.managedId === endpoint) && !state.baselineAssignmentIds.has(okEntry.managedId)) {
            assignment = okEntry;
            endpoint = okEntry.managedId;
          } else if (assignment && okEntry.managedId === assignment.managedId) {
            assignment = mergeAssignmentMeta(assignment, okEntry);
          }
        }
        // Same-origin named-JSON fallback (/tun/m/assignments) — immune to protobuf field shifts!
        if (!assignment || !assignment.proxyUrl || !assignment.proxyToken) {
          const tunList = await fetchTunAssignments();
          let tunHit = null;
          if (endpoint) {
            tunHit = tunList.find((a) => a.managedId === endpoint) || null;
          }
          if (!tunHit) {
            const freshTun = tunList.filter((a) => !state.baselineAssignmentIds.has(a.managedId));
            if (freshTun.length === 1) tunHit = freshTun[0];
          }
          if (tunHit) {
            assignment = assignment ? mergeAssignmentMeta(assignment, tunHit) : tunHit;
            endpoint = assignment.managedId;
          }
        }
        if (!assignment) {
          return null;
        }
        if (state.baselineAssignmentIds.has(assignment.managedId)) {
          return {
            failed: makeFailed(
              "page_error",
              `detected pre-existing runtime ${assignment.managedId}; refusing to claim or delete it`
            ),
          };
        }
        const check = validateAssignment(assignment, targetAcc, targetShape, minVram, allowedModels, jobStartedAt);
        if (!check.ok) {
          if (check.retryable) {
            // Hardware matches target (e.g. valid G4), only proxy metadata not populated yet.
            // NEVER delete a valid GPU on transient metadata delay; keep polling until deadline!
            lastPendingProxy = {
              managedId: assignment.managedId,
              model: assignment.model || targetAcc,
              shape: assignment.shape || targetShape,
              rawShapeDebug: assignment.rawShapeDebug || "",
            };
            return null;
          }
          state.createdByAgent.add(assignment.managedId);
          await releaseCreatedEndpoint(assignment.managedId);
          return {
            failed: makeFailed(
              "no_backends",
              `Google substituted disallowed runtime (${check.reason}); released unwanted VM`,
              0
            ),
          };
        }
        lastPendingProxy = null;
        state.createdByAgent.add(assignment.managedId);
        return {
          ready: {
            status: "ready",
            endpoint: assignment.managedId,
            managed_id: assignment.managedId,
            accelerator: check.accelerator || targetAcc,
            shape: check.shape || targetShape,
            vram_gb: check.vram || 0,
            runtime_proxy: {
              url: assignment.proxyUrl,
              token: assignment.proxyToken,
              token_expires_in_sec: assignment.tokenExpiresInSec || 3600,
            },
          },
        };
      };

      while (Date.now() < deadline) {
        await sleep(650);
        const now = Date.now();
        if (state.cancelRequested && !cancelSeenAt) cancelSeenAt = now;
        const st = connState();
        if (st === "connecting") sawConnecting = true;

        // Handle dialogs conservatively.
        const b = blocker();
        if (b) {
          lastPopupAt = now;
          if (b.kind === "captcha") {
            abortConnecting();
            return makeFailed("captcha_required", b.text || "reCAPTCHA required");
          }
          if (b.kind === "quota") {
            dismissSafe(b.el);
            abortConnecting();
            return makeFailed("rate_limited", b.text || "compute units exhausted", 60);
          }
          if (b.kind === "too_many_sessions") {
            dismissSafe(b.el);
            abortConnecting();
            return makeFailed("too_many_sessions", b.text || "too many active sessions", 0);
          }
          if (b.kind === "unavailable") {
            dismissSafe(b.el);
            abortConnecting();
            return makeFailed("no_backends", b.text || "accelerator unavailable", 0);
          }
          if (b.kind === "runtime_warning") {
            if (connState() === "disconnected" && !getCurrentEndpointInfo()?.managedId) {
              confirmWarningDialog(b.el);
              await sleep(300);
            } else {
              abortConnecting();
              return makeFailed("page_error", "runtime switch warning appeared while a runtime is active");
            }
          } else if (b.kind === "benign_notice" || b.kind === "max_lifetime" || b.kind === "idle_disconnect") {
            dismissSafe(b.el);
            await sleep(250);
          } else if (b.kind === "unknown") {
            abortConnecting();
            return makeFailed("page_error", `unrecognized Colab dialog: ${b.text || ""}`);
          }
        }

        // Prefer a real assignment over failure signals (late success at boundary).
        if (st === "connected" || state.net.lastAssignOk?.at >= start) {
          const ready = await tryBuildReady(state.net.lastAssignOk?.managedId);
          if (ready?.ready) {
            if (state.cancelRequested) {
              const rel = await releaseCreatedEndpoint(ready.ready.endpoint);
              if (rel.ok) return makeCancelled("cancelled after assignment; endpoint released");
              // Could not verify release: report the endpoint so ColabHive can manage/clean it.
              return ready.ready;
            }
            return ready.ready;
          }
          if (ready?.failed) {
            if (state.cancelRequested) return makeCancelled();
            return ready.failed;
          }
          if (st === "connected" && now - lastReconcileAt > 2500) {
            lastReconcileAt = now;
            // Wait a bit more for ListAssignments to expose proxy metadata; retry until timeout.
          }
        }

        const fail = state.net.lastAssignFail;
        if (fail && fail.at >= start) {
          const isCapacityFail = fail.code === 4 || /no.?backends|capacity|unavailable/i.test(fail.snippet || "");
          // When fallback tiers (e.g. G4 -> A100 80GB) are allowed and Colab is still actively
          // connecting, give Colab's built-in fallback up to 60s to allocate an allowed tier before aborting.
          if (isCapacityFail && allowedModels.length > 1 && st === "connecting" && now - fail.at < 60000 && !state.cancelRequested) {
            continue;
          }
          const uiNow = state.net.userInfo || {};
          abortConnecting();
          if (fail.isRateLimit || fail.status === 429) {
            return makeFailed("rate_limited", `AssignFailure rate limited (HTTP ${fail.status})`, 60);
          }
          if (fail.code === 4 || /no.?backends|capacity|unavailable/i.test(fail.snippet || "")) {
            if (uiNow.activeCount > 0 || uiNow.burnRate >= 8) {
              try {
                const activeNow = await collectActiveHighTierSessions();
                if (activeNow.highTier.length > 0) {
                  return makeFailed("account_busy", "AssignFailure[4] with an active high-tier session on this account", 0);
                }
              } catch (e) {
                if (e && e.code === "not_logged_in") throw e;
              }
            }
            return makeFailed("no_backends", "AssignFailure[4]: no backend capacity", 0);
          }
          if (fail.isServerErr || fail.status >= 500) {
            // Treat upstream 5xx as capacity/backend failure (not page_error) so ColabHive never
            // immediately falls back to OAuth /tun/m/assign on the same account after a 5xx.
            return makeFailed("no_backends", `CreateAssignment server error (HTTP ${fail.status})`, 30);
          }
          if (fail.isBadRequest || fail.status === 400) {
            return makeFailed("page_error", `CreateAssignment rejected (HTTP ${fail.status}, code=${fail.code ?? "?"})`);
          }
          return makeFailed("page_error", `CreateAssignment failed (HTTP ${fail.status}, code=${fail.code ?? "?"})`);
        }

        const blk = state.net.lastBlocked;
        if (blk && blk.at >= start) {
          abortConnecting();
          return makeFailed("page_error", `blocked non-target assignment: ${blk.reason}`);
        }

        if (state.cancelRequested && cancelSeenAt && now - cancelSeenAt > 15000) {
          abortConnecting();
          return makeCancelled("cancelled while waiting for Colab");
        }

        // If the page silently returned to disconnected without any recorded failure, let the loop
        // continue until deadline; a late CreateAssignment commit is still detected via lastAssignOk.
        if (sawConnecting && st === "disconnected" && now - start > 8000 && !state.net.lastAssignFail) {
          const ready = await tryBuildReady("");
          if (ready?.ready) return ready.ready;
        }
      }

      // Deadline reached: one last reconcile for a boundary-committed assignment.
      const late = await tryBuildReady(state.net.lastAssignOk?.managedId);
      if (late?.ready) {
        if (state.cancelRequested) {
          const rel = await releaseCreatedEndpoint(late.ready.endpoint);
          if (rel.ok) return makeCancelled("cancelled after late assignment; endpoint released");
          return late.ready;
        }
        return late.ready;
      }
      if (lastPendingProxy) {
        // A valid target GPU was allocated in the browser; do NOT disconnect/delete it so
        // ColabHive cloud sync can adopt it safely.
        return makeFailed(
          "page_error",
          `valid ${lastPendingProxy.model} (${lastPendingProxy.managedId}) allocated but proxy metadata unavailable (${lastPendingProxy.rawShapeDebug}); VM preserved for sync`
        );
      }
      abortConnecting();
      if (state.cancelRequested) return makeCancelled();
      return makeFailed("timeout", `timed out waiting for ${label} after ${Math.round(timeoutMs / 1000)}s`);
    } catch (e) {
      if (e && e.code) return makeFailed(e.code, e.message || e.code);
      return makeFailed("page_error", e?.message || String(e));
    } finally {
      state.guard = { mode: "off", allowedModel: "", allowedModels: [], allowedShape: 0, minVram: 0, at: Date.now() };
      if (state.currentJob === jobId) {
        state.currentJob = null;
        state.currentJobStartedAt = 0;
      }
      state.cancelRequested = false;
    }
  }

  // ---------------------------------------------------------------------------
  // Status + command dispatch
  // ---------------------------------------------------------------------------
  const authCache = { at: 0, loggedIn: null, userInfo: null };

  async function buildStatus() {
    let loggedIn = null;
    let userInfo = state.net.userInfo;
    const now = Date.now();
    if (authCache.at > 0 && now - authCache.at < 4000) {
      loggedIn = authCache.loggedIn;
      userInfo = authCache.userInfo || userInfo;
    } else {
      try {
        userInfo = await fetchUserInfo();
        loggedIn = true;
      } catch (e) {
        if (e && e.code === "not_logged_in") {
          loggedIn = false;
        } else if (authCache.loggedIn === true) {
          loggedIn = true;
        }
      }
      authCache.at = Date.now();
      authCache.loggedIn = loggedIn;
      authCache.userInfo = userInfo;
    }
    const cachedAssignments = Array.isArray(state.net.assignments) ? state.net.assignments : [];
    const activeSessions = cachedAssignments.map((a) => ({
      title: "",
      model: a.model,
      accel: a.rawModel || a.model,
      shape: a.shape,
      managedId: a.managedId,
      isCurrent: false,
    }));
    const activeHighTierCount = cachedAssignments.filter(
      (a) => isHighTierModel(a.model) || isHighTierModel(a.managedId)
    ).length;
    const cur = getCurrentEndpointInfo();
    return {
      url: location.href,
      ready: Boolean(getConnectButton()),
      loggedIn,
      email: detectAccountEmail(),
      connectState: connState(),
      currentModel: getCurrentModel(),
      currentManagedId: cur?.managedId || "",
      activeSessions,
      activeHighTierCount,
      userInfo,
      version: VERSION,
      at: Date.now(),
    };
  }

  async function handleCommand(msg) {
    const id = msg.id;
    const cmd = String(msg.cmd || "");
    if (cmd === "identity") {
      // Fast DOM-only identity probe (no network calls) used to pick the right
      // Google `authuser` index in multi-account browser profiles.
      respond(id, true, {
        url: location.href,
        email: detectAccountEmail(),
        ready: Boolean(getConnectButton()),
        loggedIn: authCache.loggedIn === true,
        at: Date.now(),
      });
      return;
    }
    if (cmd === "status") {
      respond(id, true, await buildStatus());
      return;
    }
    if (cmd === "grab") {
      if (state.currentJob) {
        respond(id, true, makeFailed("connector_busy", "page agent already running a grab job"));
        return;
      }
      const result = await runGrabJob(msg);
      respond(id, true, result);
      return;
    }
    if (cmd === "cancel") {
      if (state.currentJob && (!msg.job_id || String(msg.job_id) === state.currentJob)) {
        state.cancelRequested = true;
        respond(id, true, { cancelled: true, job_id: state.currentJob });
      } else {
        respond(id, true, { cancelled: false });
      }
      return;
    }
    if (cmd === "release") {
      const endpoint = String(msg.endpoint || "").trim();
      if (!endpoint) {
        respond(id, false, null, { code: "bad_request", message: "endpoint is required" });
        return;
      }
      const res = await releaseCreatedEndpoint(endpoint);
      if (res.ok) respond(id, true, { released: endpoint });
      else respond(id, false, null, { code: "release_failed", message: res.error || "release failed" });
      return;
    }
    if (cmd === "ping") {
      respond(id, true, { pong: true, version: VERSION, at: Date.now() });
      return;
    }
    respond(id, false, null, { code: "bad_request", message: `unknown command ${cmd}` });
  }

  const onHostMessage = (ev) => {
    if (ev.source !== window) return;
    const d = ev.data;
    if (!d || d.source !== "colabhive-host" || !d.payload) return;
    agent.receive(d.payload);
  };

  const agent = {
    version: VERSION,
    receive(msg) {
      if (!msg || typeof msg !== "object") return;
      if (msg.kind && msg.kind !== "colabhive_host_cmd") return;
      handleCommand(msg).catch((e) => {
        respond(msg.id, false, null, { code: "page_error", message: e?.message || String(e) });
      });
    },
    _teardown() {
      try {
        window.removeEventListener("message", onHostMessage);
      } catch {}
    },
    status: buildStatus,
    _state: state,
    _test: {
      normalizeModel,
      parseAssignmentRow,
      parseTunAssignmentsPayload,
      guardReason,
      validateAssignment,
      inferVram,
      firstStringIn,
      firstNumberIn,
      safeParseColabJson,
      inspectAssignmentBody,
      connState,
      deepVisibleText,
    },
  };

  window[AGENT_KEY] = agent;
  window.__colabhiveAgent = agent;

  window.addEventListener("message", onHostMessage);

  // Notify the host when the page is ready. Hosts also poll status, so a missed
  // event during navigation is harmless.
  const announceReady = () => {
    send({ kind: "colabhive_agent_event", event: "ready", data: { url: location.href, version: VERSION } });
  };
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", () => setTimeout(announceReady, 300), { once: true });
  } else {
    setTimeout(announceReady, 300);
  }
})();
