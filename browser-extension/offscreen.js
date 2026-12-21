// Offscreen document that owns per-account Browser Bridge WebSocket connections.
// MV3 service workers can be suspended; an offscreen document keeps all account WebSockets
// alive simultaneously and relays grab commands/results between ColabHive and each Colab tab.
"use strict";

const PROTOCOL_VERSION = 1;
const CONNECTOR_NAME = "extension";

let cmdSeq = 0;
const sessions = new Map(); // accountKey -> session object

function sessionKeyFrom(rawId, fallbackEmail) {
  const id = String(rawId || "").trim();
  if (id) return id;
  const email = String(fallbackEmail || "").trim().toLowerCase();
  return email || "__default__";
}

function getOrCreateSession(accountKey, accountEmail) {
  let s = sessions.get(accountKey);
  if (!s) {
    s = {
      accountId: accountKey,
      accountEmail: String(accountEmail || ""),
      ws: null,
      currentConfig: null,
      connected: false,
      status: "disconnected",
      connectionId: "",
      lastError: "",
      extensionVersion: "1.2.0",
      handshakeTimer: null,
      pendingCommands: new Map(),
      activeJobs: new Set(),
    };
    sessions.set(accountKey, s);
  } else if (accountEmail && !s.accountEmail) {
    s.accountEmail = String(accountEmail);
  }
  return s;
}

function deriveWsUrl(config) {
  if (!config) return "";
  if (config.wsUrl) return String(config.wsUrl).trim();
  const base = String(config.serverUrl || "").trim().replace(/\/+$/, "");
  if (!base) return "";
  let u;
  try {
    u = new URL(base);
  } catch {
    throw new Error("Invalid server URL");
  }
  if (u.protocol === "http:") u.protocol = "ws:";
  else if (u.protocol === "https:") u.protocol = "wss:";
  else if (u.protocol !== "ws:" && u.protocol !== "wss:") {
    throw new Error("Server URL must start with http://, https://, ws://, or wss://");
  }
  u.pathname = "/api/v1/browser-bridge/ws";
  u.search = "";
  u.hash = "";
  return u.toString();
}

function notifyStatus(s, extra) {
  try {
    chrome.runtime
      .sendMessage({
        type: "bridge_status",
        account_id: s.accountId,
        connected: s.connected,
        status: s.connected ? "connected" : s.status || "disconnected",
        account_email: s.accountEmail,
        connection_id: s.connectionId,
        error: s.lastError,
        ...(extra || {}),
      })
      .catch(() => {});
  } catch {}
}

function sendWs(s, obj) {
  if (!s || !s.ws || s.ws.readyState !== WebSocket.OPEN) return false;
  try {
    s.ws.send(JSON.stringify(obj));
    return true;
  } catch {
    return false;
  }
}

function failAllPending(s, code, message) {
  if (!s) return;
  const err = { code: code || "page_error", message: message || "page agent unavailable" };
  for (const [id, entry] of s.pendingCommands) {
    clearTimeout(entry.timer);
    s.pendingCommands.delete(id);
    entry.resolve({ kind: "colabhive_agent_res", id, ok: false, error: err });
  }
}

function sendAgentCommand(s, cmd, timeoutMs) {
  const id = "ext_" + ++cmdSeq;
  const payload = { kind: "colabhive_host_cmd", id, ...cmd };
  const waitMs = Math.max(1000, Number(timeoutMs) || 15000);
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      s.pendingCommands.delete(id);
      resolve({
        kind: "colabhive_agent_res",
        id,
        ok: false,
        error: { code: "page_error", message: "Colab page agent timed out" },
      });
    }, waitMs);
    s.pendingCommands.set(id, { resolve, timer });
    try {
      chrome.runtime
        .sendMessage({ type: "bridge_to_agent", account_id: s.accountId, payload })
        .catch((e) => {
          const entry = s.pendingCommands.get(id);
          if (!entry) return;
          clearTimeout(entry.timer);
          s.pendingCommands.delete(id);
          resolve({
            kind: "colabhive_agent_res",
            id,
            ok: false,
            error: { code: "page_error", message: String((e && e.message) || e) },
          });
        });
    } catch (e) {
      clearTimeout(timer);
      s.pendingCommands.delete(id);
      resolve({
        kind: "colabhive_agent_res",
        id,
        ok: false,
        error: { code: "page_error", message: String((e && e.message) || e) },
      });
    }
  });
}

function findSessionForPayload(accountId, payload) {
  const key = String(accountId || "").trim();
  if (key && sessions.has(key)) return sessions.get(key);
  if (payload && payload.kind === "colabhive_agent_res" && payload.id) {
    for (const s of sessions.values()) {
      if (s.pendingCommands.has(payload.id)) return s;
    }
  }
  if (payload && payload.kind === "colabhive_agent_event" && payload.job_id) {
    for (const s of sessions.values()) {
      if (s.activeJobs.has(payload.job_id)) return s;
    }
  }
  if (sessions.size === 1) return sessions.values().next().value;
  return null;
}

function handleAgentMessage(accountId, payload) {
  if (!payload || typeof payload !== "object") return;
  const s = findSessionForPayload(accountId, payload);
  if (!s) return;
  if (payload.kind === "colabhive_agent_res") {
    const entry = s.pendingCommands.get(payload.id);
    if (!entry) return;
    clearTimeout(entry.timer);
    s.pendingCommands.delete(payload.id);
    entry.resolve(payload);
    return;
  }
  if (payload.kind === "colabhive_agent_event") {
    if (payload.event === "progress" && payload.job_id) {
      sendWs(s, {
        type: "grab_progress",
        job_id: payload.job_id,
        phase: payload.phase || "",
        message: payload.message || "",
        target: payload.target || "",
      });
    }
  }
}

async function queryPageStatus(s, timeoutMs) {
  const resp = await sendAgentCommand(s, { cmd: "status" }, timeoutMs || 3000);
  if (resp && resp.ok && resp.data && typeof resp.data === "object") return resp.data;
  return null;
}

function mapGrabResult(jobId, resp) {
  if (resp && resp.ok && resp.data && typeof resp.data === "object") {
    const d = resp.data;
    const out = {
      type: "grab_result",
      job_id: jobId,
      status: String(d.status || "failed"),
    };
    if (d.endpoint) out.endpoint = String(d.endpoint);
    if (d.managed_id) out.managed_id = String(d.managed_id);
    if (d.accelerator) out.accelerator = String(d.accelerator);
    if (d.shape) out.shape = String(d.shape);
    if (Number.isFinite(Number(d.vram_gb))) out.vram_gb = Number(d.vram_gb);
    if (d.runtime_proxy && typeof d.runtime_proxy === "object") {
      out.runtime_proxy = {
        url: String(d.runtime_proxy.url || ""),
        token: String(d.runtime_proxy.token || ""),
        token_expires_in_sec: Number(d.runtime_proxy.token_expires_in_sec || 0),
      };
    }
    if (d.error_code) out.error_code = String(d.error_code);
    if (d.error_message) out.error_message = String(d.error_message);
    if (Number.isFinite(Number(d.retry_after_sec))) out.retry_after_sec = Number(d.retry_after_sec);
    if (!out.status) out.status = "failed";
    return out;
  }
  let code = "page_error";
  let message = "Colab page agent command failed";
  if (resp && resp.error) {
    if (resp.error.code) code = String(resp.error.code);
    if (resp.error.message) message = String(resp.error.message);
  }
  return {
    type: "grab_result",
    job_id: jobId,
    status: "failed",
    error_code: code,
    error_message: message,
  };
}

function handleGrabRequest(s, req) {
  const jobId = String((req && req.job_id) || "");
  if (!jobId) return;
  s.activeJobs.add(jobId);
  const timeoutSec = Math.max(10, Math.min(300, Number(req.timeout_sec) || 120));
  const waitMs = Math.min(360000, timeoutSec * 1000 + 30000);
  const agentCmd = {
    cmd: "grab",
    job_id: jobId,
    accelerator: req.accelerator,
    machine_shape: req.machine_shape,
    min_vram_gb: req.min_vram_gb || 0,
    timeout_sec: timeoutSec,
  };
  if (Array.isArray(req.allowed_accelerators) && req.allowed_accelerators.length > 0) {
    agentCmd.allowed_accelerators = req.allowed_accelerators;
  }
  sendAgentCommand(s, agentCmd, waitMs).then((resp) => {
    s.activeJobs.delete(jobId);
    sendWs(s, mapGrabResult(jobId, resp));
  });
}

function handleReleaseRequest(s, req) {
  const requestId = String((req && req.request_id) || "");
  const endpoint = String((req && req.endpoint) || "");
  if (!requestId || !endpoint) return;
  sendAgentCommand(s, { cmd: "release", endpoint }, 15000).then((resp) => {
    const ok = Boolean(resp && resp.ok);
    let error = "";
    if (!ok) {
      if (resp && resp.error) error = resp.error.message || resp.error.code || "release failed";
      else error = "release failed";
    }
    sendWs(s, { type: "release_result", request_id: requestId, ok, error });
  });
}

function closeSocket(s) {
  if (!s) return;
  const old = s.ws;
  s.ws = null;
  s.connected = false;
  if (s.handshakeTimer) {
    clearTimeout(s.handshakeTimer);
    s.handshakeTimer = null;
  }
  if (old) {
    old.onopen = null;
    old.onmessage = null;
    old.onerror = null;
    old.onclose = null;
    try {
      old.close();
    } catch {}
  }
}

function handleWsMessage(s, msg) {
  if (!msg || typeof msg !== "object") return;
  switch (msg.type) {
    case "hello_ack": {
      if (s.handshakeTimer) {
        clearTimeout(s.handshakeTimer);
        s.handshakeTimer = null;
      }
      if (msg.protocol !== PROTOCOL_VERSION) {
        s.lastError = "Unsupported bridge protocol version " + String(msg.protocol);
        s.status = "error";
        closeSocket(s);
        notifyStatus(s, { status: "error", clear_config: true });
        return;
      }
      s.connected = true;
      s.status = "connected";
      if (msg.account_email) s.accountEmail = String(msg.account_email);
      s.connectionId = String(msg.connection_id || "");
      s.lastError = "";
      notifyStatus(s, { status: "connected" });
      return;
    }
    case "ping":
      sendWs(s, { type: "pong" });
      return;
    case "error": {
      s.lastError = String(msg.message || msg.error || "ColabHive bridge error");
      s.status = "error";
      closeSocket(s);
      notifyStatus(s, { status: "error", clear_config: true });
      return;
    }
    case "grab_request":
      handleGrabRequest(s, msg);
      return;
    case "cancel_grab":
      if (msg.job_id) {
        sendAgentCommand(s, { cmd: "cancel", job_id: String(msg.job_id) }, 5000);
      }
      return;
    case "release_request":
      handleReleaseRequest(s, msg);
      return;
    default:
      return;
  }
}

async function connect(config, version) {
  const key = sessionKeyFrom(config && config.accountId, config && config.accountEmail);
  const s = getOrCreateSession(key, config && config.accountEmail);
  if (!config || !config.code) {
    s.lastError = "连接凭证缺失，请在扩展弹窗重新点「一键连接」。 / Connection credentials missing — click one-click Connect again.";
    s.status = "error";
    notifyStatus(s, { status: "error" });
    return;
  }
  s.extensionVersion = String(version || config.version || "1.2.0");
  if (!/^bbp_[A-Za-z0-9_-]{16,}$/.test(String(config.code).trim())) {
    s.lastError = "连接凭证无效，请在扩展弹窗重新点「一键连接」。 / Connection credentials are invalid — click one-click Connect again.";
    s.status = "error";
    notifyStatus(s, { status: "error", clear_config: true });
    return;
  }
  let wsUrl;
  try {
    wsUrl = deriveWsUrl(config);
  } catch (e) {
    s.lastError = String((e && e.message) || e);
    s.status = "error";
    notifyStatus(s, { status: "error" });
    return;
  }
  if (!wsUrl) {
    s.lastError = "Server URL is required";
    s.status = "error";
    notifyStatus(s, { status: "error" });
    return;
  }
  const fullUrl = new URL(wsUrl);
  fullUrl.searchParams.set("token", String(config.code));

  // Reuse an already connecting/open socket for the same pairing attempt on this account.
  if (s.ws && (s.ws.readyState === WebSocket.CONNECTING || s.ws.readyState === WebSocket.OPEN)) {
    if (
      s.currentConfig &&
      s.currentConfig.code === config.code &&
      s.currentConfig.serverUrl === config.serverUrl &&
      s.currentConfig.wsUrl === config.wsUrl
    ) {
      return;
    }
  }
  closeSocket(s);
  failAllPending(s, "page_error", "Bridge reconnecting");
  s.currentConfig = { ...config };
  s.connected = false;
  s.status = "connecting";
  s.accountEmail = String(config.accountEmail || s.accountEmail || "");
  s.connectionId = "";
  s.lastError = "";
  notifyStatus(s, { status: "connecting" });

  const socket = new WebSocket(fullUrl.toString());
  s.ws = socket;
  s.handshakeTimer = setTimeout(() => {
    if (s.ws !== socket || s.connected) return;
    s.lastError = "连接 ColabHive 超时。请确认 ColabHive 正在运行，然后在扩展弹窗重新点「一键连接」。 / Timed out connecting to ColabHive — make sure it is running and click one-click Connect again.";
    s.status = "error";
    closeSocket(s);
    notifyStatus(s, { status: "error", clear_config: true });
  }, 20000);

  socket.onopen = async () => {
    if (s.ws !== socket) return;
    let pageStatus = null;
    try {
      pageStatus = await queryPageStatus(s, 6000);
    } catch {}
    if (s.ws !== socket) return;
    const hello = {
      type: "hello",
      protocol: PROTOCOL_VERSION,
      connector: CONNECTOR_NAME,
      version: s.extensionVersion,
      email: String((pageStatus && pageStatus.email) || ""),
      page_url: String((pageStatus && pageStatus.url) || ""),
      capabilities: {
        accelerators: ["G4", "H100", "A100"],
        a100_shapes: ["standard", "high_ram"],
      },
    };
    if (!sendWs(s, hello)) {
      s.lastError = "Failed to send hello frame";
      s.status = "error";
      notifyStatus(s, { status: "error", clear_config: true });
      closeSocket(s);
    }
  };
  socket.onmessage = (ev) => {
    if (s.ws !== socket) return;
    let msg;
    try {
      msg = JSON.parse(ev.data);
    } catch {
      return;
    }
    handleWsMessage(s, msg);
  };
  socket.onerror = () => {
    if (s.ws !== socket) return;
    s.lastError =
      "无法连接 ColabHive WebSocket。请确认 ColabHive 正在运行且 Server URL 正确，然后在扩展弹窗重新点「一键连接」。 / WebSocket connection failed: make sure ColabHive is running with the correct Server URL, then click one-click Connect again.";
  };
  socket.onclose = () => {
    if (s.ws !== socket) return;
    s.ws = null;
    s.connected = false;
    s.status = "error";
    if (s.handshakeTimer) {
      clearTimeout(s.handshakeTimer);
      s.handshakeTimer = null;
    }
    if (!s.lastError) {
      s.lastError =
        "ColabHive 连接已断开。请确认桌面端仍在运行，然后在扩展弹窗重新点「一键连接」。 / Disconnected from ColabHive — make sure the desktop app is running and click one-click Connect again.";
    }
    for (const jobId of s.activeJobs) {
      sendAgentCommand(s, { cmd: "cancel", job_id: jobId }, 4000);
    }
    s.activeJobs.clear();
    failAllPending(s, "disconnected", "Browser bridge disconnected");
    notifyStatus(s, { status: "error", clear_config: true });
  };
}

function disconnectSession(s) {
  if (!s) return;
  const oldJobs = [...s.activeJobs];
  s.activeJobs.clear();
  for (const jobId of oldJobs) {
    sendAgentCommand(s, { cmd: "cancel", job_id: jobId }, 3000);
  }
  failAllPending(s, "disconnected", "Browser bridge disconnected");
  closeSocket(s);
  s.currentConfig = null;
  s.status = "disconnected";
  s.connectionId = "";
  s.lastError = "";
  notifyStatus(s, { status: "disconnected", removed: true });
  sessions.delete(s.accountId);
}

function disconnect(accountId) {
  const key = String(accountId || "").trim();
  if (key) {
    const s = sessions.get(key);
    if (s) disconnectSession(s);
    return;
  }
  for (const s of [...sessions.values()]) {
    disconnectSession(s);
  }
}

chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  if (!msg || typeof msg !== "object" || msg.target !== "offscreen") return false;
  switch (msg.type) {
    case "agent_message":
      handleAgentMessage(msg.account_id, msg.payload);
      try { sendResponse({ ok: true }); } catch {}
      break;
    case "active_tab_closed": {
      const key = String(msg.account_id || "").trim();
      if (key && sessions.has(key)) {
        const s = sessions.get(key);
        failAllPending(s, "page_error", "Colab tab for this account was closed");
        s.activeJobs.clear();
      } else if (!key) {
        for (const s of sessions.values()) {
          failAllPending(s, "page_error", "Active Colab tab was closed");
          s.activeJobs.clear();
        }
      }
      try { sendResponse({ ok: true }); } catch {}
      break;
    }
    case "bridge_connect":
      connect(msg.config || {}, msg.version || "1.2.0");
      try { sendResponse({ ok: true }); } catch {}
      break;
    case "bridge_disconnect":
      disconnect(msg.account_id || "");
      try { sendResponse({ ok: true }); } catch {}
      break;
    default:
      try { sendResponse({ ok: false }); } catch {}
      break;
  }
  return false;
});

// Offscreen documents only expose a restricted subset of chrome.runtime APIs
// (storage and getManifest are unavailable there). Ask the service worker for the
// active bridge configs once our listener is ready.
try {
  chrome.runtime.sendMessage({ type: "offscreen_ready" }).catch(() => {});
} catch {}
